"""GET /apps/{id}/wiring: the aggregate behind the App health wiring diagram."""
from contextlib import contextmanager
from datetime import timedelta

from sqlalchemy import event

from app import config, models
from app.config import APP_DOMAIN
from tests.conftest import utcnow_naive
from tests.test_backups import APP, _ghost_like, admin, on, other, user  # noqa: F401


@contextmanager
def count_statements(bind):
    stmts = []

    def _before(conn, cursor, statement, params, context, executemany):
        stmts.append(statement)

    event.listen(bind, "before_cursor_execute", _before)
    try:
        yield stmts
    finally:
        event.remove(bind, "before_cursor_execute", _before)


def nodes(body):
    return {n["id"]: n for n in body["nodes"]}


def full_app(user, db_session):
    aid = _ghost_like(user, db_session, "devlog")
    app = db_session.get(models.App, aid)
    app.volume_size_gi, app.volume_phase, app.volume_used_bytes = 1, "bound", 1000
    app.database.size_bytes, app.storage.size_bytes = 4096, 2048
    cfg_now = utcnow_naive()
    db_session.add(models.AppMetricSample(app_id=aid, ts=cfg_now - timedelta(minutes=1), cpu_m=10, mem_mi=100, pods=1))
    db_session.add(models.AppMetricSample(app_id=aid, ts=cfg_now, cpu_m=20, mem_mi=120, pods=1))
    db_session.add(models.AppImageHistory(app_id=aid, digest="sha256:" + "a" * 64, image_ref="x", created_at=cfg_now))
    db_session.commit()
    return aid


def test_owner_sees_every_node_kind(on, user, db_session):
    aid = full_app(user, db_session)
    r = user.get(f"/apps/{aid}/wiring")
    assert r.status_code == 200, r.text
    body = r.json()
    n = nodes(body)
    assert {"db", "bucket", "volume", "backups"} <= set(n)
    assert [k for k in n if k.startswith("domain:") and k.endswith(f".{APP_DOMAIN}")]
    assert n["db"]["detail"]["engine"] == "mysql" and n["db"]["detail"]["used_bytes"] == 4096
    assert n["db"]["detail"]["cap_bytes"] > 0 and n["db"]["link"] == {"page": "settings", "anchor": "database", "app_id": aid}
    assert n["bucket"]["detail"]["used_bytes"] == 2048
    assert n["volume"]["detail"]["size_gi"] == 1 and n["volume"]["detail"]["used_bytes"] == 1000
    assert n["backups"]["detail"]["enabled"] is True and set(n["backups"]["detail"]["kinds"]) >= {"db", "bucket"}
    assert n["backups"]["link"]["page"] == "backups"
    kinds = {(e["from"], e["to"], e["kind"]) for e in body["edges"]}
    assert (f"app:{aid}", "db", "uses") in kinds and ("backups", "db", "backs_up") in kinds
    assert any(e["kind"] == "routes" and e["to"] == f"app:{aid}" for e in body["edges"])
    a = body["app"]
    assert a["id"] == aid and a["name"] == "devlog" and a["replicas"] == 1 and a["cpu_m_limit"] > 0 and a["memory_mb_limit"] > 0
    assert a["latest_cpu_m"] == 20 and a["latest_memory_mb"] == 120 and [p["cpu_m"] for p in a["series"]] == [10, 20]
    assert a["last_deploy_at"] is not None and a["restarts"] == 0 and a["url"].startswith("https://")


def test_postgres_engine_label(on, user, db_session):
    aid = _ghost_like(user, db_session, "pg")
    db_session.get(models.App, aid).db_engine = "pg"
    db_session.commit()
    assert nodes(user.get(f"/apps/{aid}/wiring").json())["db"]["detail"]["engine"] == "postgres"


def test_minimal_app_is_only_app_and_domain(on, user, db_session):
    aid = user.post("/apps", json={**APP, "name": "bare"}).json()["id"]
    body = user.get(f"/apps/{aid}/wiring").json()
    assert [n["kind"] for n in body["nodes"]] == ["domain"]
    assert body["nodes"][0]["link"]["page"] == "settings"
    assert [e["kind"] for e in body["edges"]] == ["routes"]
    assert body["app"]["latest_cpu_m"] is None and body["app"]["series"] == []


def test_custom_domain_status_and_series_cap(on, user, db_session, monkeypatch):
    monkeypatch.setattr(config, "WIRING_SERIES_POINTS", 3)
    aid = user.post("/apps", json={**APP, "name": "dom"}).json()["id"]
    app = db_session.get(models.App, aid)
    app.custom_domain, app.custom_domain_status = "www.example.org", "pending"
    now = utcnow_naive()
    for i in range(5):
        db_session.add(models.AppMetricSample(app_id=aid, ts=now + timedelta(seconds=i), cpu_m=i, mem_mi=i))
    db_session.commit()
    body = user.get(f"/apps/{aid}/wiring").json()
    assert nodes(body)["domain:www.example.org"]["status"] == "pending"
    assert [p["cpu_m"] for p in body["app"]["series"]] == [2, 3, 4]


def _env(user, aid, key, value, secret=False):
    cur = user.get(f"/apps/{aid}").json()
    env = [{"key": e["key"], "value": e["value"], "is_secret": False} for e in cur["env"] if not e["is_secret"]]
    return user.patch(f"/apps/{aid}", json={"env": env + [{"key": key, "value": value, "is_secret": secret}]})


def test_references_visible_and_invisible_apps(on, user, other, db_session):
    mine = user.post("/apps", json={**APP, "name": "api"}).json()
    theirs = other.post("/apps", json={**APP, "name": "secretsvc"}).json()
    src = user.post("/apps", json={**APP, "name": "front"}).json()["id"]
    r = _env(user, src, "API_URL", f"https://{mine['hostname']}/v1")
    assert r.status_code == 200, r.text
    r = _env(user, src, "OTHER_URL", f"https://{theirs['hostname']}")
    assert r.status_code == 200, r.text
    body = user.get(f"/apps/{src}/wiring").json()
    n = nodes(body)
    assert f"app:{mine['id']}" in n and n[f"app:{mine['id']}"]["label"] == "api"
    assert n[f"app:{mine['id']}"]["link"] == {"page": "health", "anchor": None, "app_id": mine["id"]}
    assert f"app:{theirs['id']}" not in n and "secretsvc" not in str(body) and theirs["hostname"] not in str(body)
    (ref,) = [e for e in body["edges"] if e["kind"] == "references"]
    assert ref == {"from": f"app:{src}", "to": f"app:{mine['id']}", "kind": "references", "label": "API_URL"}


def test_secret_env_values_are_not_scanned(on, user, db_session):
    mine = user.post("/apps", json={**APP, "name": "api"}).json()
    src = user.post("/apps", json={**APP, "name": "front"}).json()["id"]
    assert _env(user, src, "API_URL", f"https://{mine['hostname']}", secret=True).status_code == 200
    assert not [e for e in user.get(f"/apps/{src}/wiring").json()["edges"] if e["kind"] == "references"]


def test_non_member_404_and_anonymous_401(on, user, other, make_client, db_session):
    aid = user.post("/apps", json={**APP, "name": "mine"}).json()["id"]
    assert other.get(f"/apps/{aid}/wiring").status_code == 404
    assert make_client().get(f"/apps/{aid}/wiring").status_code == 401
    assert user.get("/apps/999999/wiring").status_code == 404


def test_platform_admin_can_read_any_app(on, user, admin, db_session):
    aid = user.post("/apps", json={**APP, "name": "mine"}).json()["id"]
    assert admin.get(f"/apps/{aid}/wiring").status_code == 200


def test_suspended_app_still_readable_suspended_project_too(on, user, db_session):
    aid = user.post("/apps", json={**APP, "name": "mine"}).json()["id"]
    app = db_session.get(models.App, aid)
    app.status = "suspended"
    db_session.commit()
    r = user.get(f"/apps/{aid}/wiring")
    assert r.status_code == 200 and r.json()["app"]["health"] == "suspended"
    db_session.get(models.Project, app.project_id).status = "suspended"
    db_session.commit()
    assert user.get(f"/apps/{aid}/wiring").status_code == 200  # reads stay open, like every other GET


def test_backups_node_absent_when_feature_off(user, db_session):
    aid = _ghost_like(user, db_session, "devlog")
    assert "backups" not in nodes(user.get(f"/apps/{aid}/wiring").json())


def test_query_count_is_small_and_flat(on, user, db_session):
    aid = full_app(user, db_session)
    for i in range(5):
        user.post("/apps", json={**APP, "name": f"extra{i}"})
    db_session.expire_all()
    with count_statements(db_session.get_bind()) as stmts:
        assert user.get(f"/apps/{aid}/wiring").status_code == 200
    assert len(stmts) <= 30, len(stmts)
