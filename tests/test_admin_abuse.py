"""Admin > Abuse routes (app/routers/admin_abuse.py): admin web session only, grouping, series, acknowledge-all, budget."""
from datetime import datetime, timedelta, timezone

import pytest

from app import config, models
from app.dependencies import get_kube
from app.main import app as fastapi_app
from app.providers.fake import FakeKubeProvider
from tests.conftest import register_and_login
from tests.test_db_scaling import count_statements


@pytest.fixture()
def world(make_client):
    fastapi_app.dependency_overrides[get_kube] = lambda: FakeKubeProvider()
    admin = make_client()
    register_and_login(admin, "admin@example.com")
    user = make_client()
    register_and_login(user, "owner@example.com")
    assert admin.patch(f"/admin/users/{user.get('/auth/me').json()['id']}", json={"app_limit": 3}).status_code == 200
    yield admin, user
    fastapi_app.dependency_overrides.pop(get_kube, None)


def _now():
    return datetime.now(timezone.utc).replace(tzinfo=None)


def _mk(user, name, image="ghcr.io/example/demo:1.0"):
    r = user.post("/apps", json={"name": name, "image": image, "port": 8080})
    assert r.status_code == 201, r.text
    return r.json()["id"]


def _alert(db, app_id, kind="cpu_pinned", sev="medium", ack=False, ev=None, ago=1):
    t = _now() - timedelta(hours=ago)
    a = models.SecurityAlert(kind=kind, severity=sev, subject_type="app", subject_id=str(app_id), message=f"{kind} msg",
                             evidence=ev or {"window_hours": 3}, first_seen=t, last_seen=t, count=1,
                             dedupe_key=f"{kind}:app:{app_id}:{ack}", acknowledged_at=t if ack else None)
    db.add(a)
    db.commit()
    return a


def test_routes_are_admin_web_session_only(world, make_client):
    admin, user = world
    anon = make_client()
    for method, url in (("get", "/admin/abuse/summary"), ("get", "/admin/abuse/apps"), ("get", "/admin/abuse/apps/1"),
                        ("post", "/admin/abuse/apps/1/acknowledge-all")):
        assert getattr(anon, method)(url).status_code == 401, url
        assert getattr(user, method)(url).status_code == 403, url
    key = admin.post("/api/keys", json={"name": "k"}).json()["key"]
    h = {"Authorization": f"Bearer {key}"}
    for method, url in (("get", "/admin/abuse/summary"), ("get", "/admin/abuse/apps"), ("get", "/admin/abuse/apps/1"),
                        ("post", "/admin/abuse/apps/1/acknowledge-all")):
        assert getattr(anon, method)(url, headers=h).status_code == 403, url


def test_summary_and_list_shape(world, db_session):
    admin, user = world
    a1, a2 = _mk(user, "one"), _mk(user, "two")
    _alert(db_session, a1, "outbound_host_scan", "high", ev={"distinct_destinations": 212, "top_ports": [22, 443]})
    _alert(db_session, a1, "cpu_pinned", "medium")
    _alert(db_session, a2, "image_denylist", "medium", ack=True, ago=100)
    s = admin.get("/admin/abuse/summary").json()
    assert s["open"] == 2 and s["by_kind"]["outbound_host_scan"]["high"] == 1 and s["by_severity"]["medium"] == 1
    assert s["apps_flagged_24h"] == 1 and s["apps_flagged_7d"] == 2
    rows = admin.get("/admin/abuse/apps").json()
    assert [r["app_id"] for r in rows] == [a1]
    r = rows[0]
    assert r["owner_email"] == "owner@example.com" and r["status"] and r["max_severity"] == "high"
    assert {k["kind"] for k in r["open_kinds"]} == {"outbound_host_scan", "cpu_pinned"} and r["project"]
    assert {r["app_id"] for r in admin.get("/admin/abuse/apps?status=all").json()} == {a1, a2}


def test_summary_reports_flow_stream_status(world):
    admin, _ = world
    fs = admin.get("/admin/abuse/summary").json()["flow_stream"]
    assert fs["up"] is False and fs["running"] is False and fs["flows_seen"] == 0 and fs["last_flow_at"] is None


def test_detail_series_and_acknowledge_all(world, db_session):
    admin, user = world
    aid = _mk(user, "proxy", image="ghcr.io/example/xray:1.0")
    _alert(db_session, aid, "image_denylist")
    _alert(db_session, aid, "proxy_traffic")
    t0 = _now() - timedelta(hours=1)
    for i, (rx, tx) in enumerate([(0, 0), (100, 900), (50, 10), (150, 1010)]):  # third sample: counter reset, skipped
        db_session.add(models.AppTrafficSample(app_id=aid, ts=t0 + timedelta(minutes=i), rx_bytes=rx, tx_bytes=tx))
    db_session.add(models.AppMetricSample(app_id=aid, ts=t0, cpu_m=240, mem_mi=10, pods=1))
    db_session.commit()
    d = admin.get(f"/admin/abuse/apps/{aid}").json()
    assert d["denylist_match"] == "xray" and d["owner_status"] == "active" and len(d["alerts"]) == 2
    assert [(p["rx_bytes"], p["tx_bytes"]) for p in d["traffic"]] == [(100, 900), (100, 1000)]
    assert d["cpu"][0]["cpu_m"] == 240 and d["cpu"][0]["limit_m"] == d["cpu_limit_m"] > 0
    assert d["traffic_sampling_enabled"] is config.ABUSE_TRAFFIC_ENABLED
    assert admin.get("/admin/abuse/apps/99999").status_code == 404
    assert admin.post("/admin/abuse/apps/99999/acknowledge-all").status_code == 404
    assert admin.post(f"/admin/abuse/apps/{aid}/acknowledge-all").json() == {"acknowledged": 2}
    assert admin.post(f"/admin/abuse/apps/{aid}/acknowledge-all").json() == {"acknowledged": 0}
    assert admin.get("/admin/abuse/apps").json() == []
    assert admin.get("/admin/abuse/summary").json()["open"] == 0
    assert any(e["action"] == "abuse.acknowledge_all" for e in admin.get("/admin/audit").json())


def test_list_query_budget_is_flat(world, db_session):
    admin, user = world
    ids = [_mk(user, f"a{i}") for i in range(3)]

    def queries():
        db_session.expire_all()
        with count_statements(db_session.get_bind()) as stmts:
            assert admin.get("/admin/abuse/apps").status_code == 200
        return len(stmts)

    _alert(db_session, ids[0])
    one = queries()
    for i in ids[1:]:
        _alert(db_session, i, "outbound_port_scan", "high")
    assert queries() == one <= 8


def _delete(db, app_id):
    db.get(models.App, app_id).deleted_at = _now()
    db.commit()


def test_deleted_app_alerts_are_listed_and_match_the_summary(world, db_session):
    admin, user = world
    a1, a2 = _mk(user, "one"), _mk(user, "two")
    _alert(db_session, a1, "cpu_pinned")
    _alert(db_session, a2, "cpu_pinned")
    _delete(db_session, a2)
    assert admin.get("/admin/abuse/summary").json()["open"] == 2
    rows = {r["app_id"]: r for r in admin.get("/admin/abuse/apps").json()}
    assert set(rows) == {a1, a2} and rows[a2]["deleted"] is True and rows[a1]["deleted"] is False
    assert sum(r["open_alerts"] for r in rows.values()) == 2


def test_deleted_app_detail_is_read_only_and_ack_all_works(world, db_session):
    admin, user = world
    a = _mk(user, "gone")
    _alert(db_session, a, "cpu_pinned")
    db_session.add(models.AppMetricSample(app_id=a, ts=_now(), cpu_m=5, mem_mi=5, pods=1))
    db_session.commit()
    _delete(db_session, a)
    d = admin.get(f"/admin/abuse/apps/{a}")
    assert d.status_code == 200
    body = d.json()
    assert body["deleted"] is True and len(body["alerts"]) == 1 and body["cpu"] == [] and body["traffic"] == []
    r = admin.post(f"/admin/abuse/apps/{a}/acknowledge-all")
    assert r.status_code == 200 and r.json() == {"acknowledged": 1}
    assert admin.get("/admin/abuse/summary").json()["open"] == 0
    assert db_session.query(models.AuditLog).filter_by(action="abuse.acknowledge_all", target_id=str(a)).count() == 1


def test_unknown_app_is_still_404(world):
    admin, _ = world
    assert admin.get("/admin/abuse/apps/99999").status_code == 404
    assert admin.post("/admin/abuse/apps/99999/acknowledge-all").status_code == 404
