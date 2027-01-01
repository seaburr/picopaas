"""Performance budgets (docs/OPERATIONS.md "Performance budgets"): query counts per hot request are flat as data grows
and at most the number below, and GET /apps/{id} reads no pod logs. A failure here means a hot path got slower."""
from datetime import datetime, timedelta, timezone

import pytest

from app import db_placement, models
from app.dependencies import get_kube
from app.main import app as fastapi_app
from app.providers.base import PodInfo
from app.providers.fake import FakeKubeProvider
from tests.conftest import register_and_login
from tests.test_db_scaling import count_statements
from tests.test_reconciler import _make_server

# Hard ceilings (statements per request, SQLite, one project, one app). Measured 2026-12-22 after phase 2:
# /auth/me 3, /projects 4, /apps 7, /apps/{id} 6, /apps/{id}/wiring 7.
BUDGET = {"/auth/me": 3, "/projects": 4, "/apps": 7, "app": 6, "wiring": 7}


@pytest.fixture()
def kube():
    k = FakeKubeProvider()
    fastapi_app.dependency_overrides[get_kube] = lambda: k
    yield k
    fastapi_app.dependency_overrides.pop(get_kube, None)


@pytest.fixture()
def owner(client, kube):
    register_and_login(client, "owner@example.com")
    return client


def _mk_app(c, name="demo"):
    r = c.post("/apps", json={"name": name, "image": "ghcr.io/example/demo:1.0", "port": 8080})
    assert r.status_code == 201, r.text
    return r.json()["id"]


def _queries(c, db_session, url):
    db_session.expire_all()
    with count_statements(db_session.get_bind()) as stmts:
        r = c.get(url)
    assert r.status_code == 200, r.text
    return len(stmts)


def test_hot_request_query_budgets(owner, db_session):
    aid = _mk_app(owner)
    assert _queries(owner, db_session, "/auth/me") <= BUDGET["/auth/me"]
    assert _queries(owner, db_session, "/projects") <= BUDGET["/projects"]
    assert _queries(owner, db_session, "/apps") <= BUDGET["/apps"]
    assert _queries(owner, db_session, f"/apps/{aid}") <= BUDGET["app"]
    assert _queries(owner, db_session, f"/apps/{aid}/wiring") <= BUDGET["wiring"]


def test_projects_query_count_is_flat_with_project_count(owner, db_session):
    _mk_app(owner)
    one = _queries(owner, db_session, "/projects")
    for i in range(5):
        assert owner.post("/projects", json={"name": f"team {i}"}).status_code in (200, 201)
    body = owner.get("/projects").json()
    assert len(body) == 6 and all(p["member_count"] == 1 for p in body)
    assert sum(p["app_count"] for p in body) == 1  # counts still right: one live app, in the personal project
    assert _queries(owner, db_session, "/projects") == one


def test_app_detail_reads_no_pod_logs(owner, kube, db_session):
    aid = _mk_app(owner)
    ns = f"app-{aid}"
    now = datetime.now(timezone.utc)
    kube.pod_lines[ns] = {"web-a": ["a line"]}
    kube.pod_meta[ns] = {"web-a": PodInfo(name="web-a", created_at=now - timedelta(hours=2), started_at=now - timedelta(hours=1),
                                          phase="Running", ready=True, rollout="x")}
    r = owner.get(f"/apps/{aid}")
    assert r.json()["running_since"] is not None  # uptime still comes from the pod's start time
    assert kube.log_calls == [] and kube.pod_info_calls == 1


def test_real_provider_pod_infos_reads_no_logs_and_uses_cached_listing(monkeypatch):
    from app.providers import kube as kube_mod
    from app.providers.kube import KubeClientProvider
    from tests import test_kube_provider as tk
    from tests.test_logs_cache import _real_pod

    monkeypatch.setattr(kube_mod, "_app_pods", lambda items: items)
    dyn = tk._dyn(pods=[_real_pod("web-a")])
    reads = []
    p = KubeClientProvider(dyn)
    p._core = type("C", (), {"read_namespaced_pod_log": staticmethod(lambda **k: reads.append(k) or "line")})()
    for _ in range(3):
        infos = p.pod_infos("app-7")
    assert [i.name for i in infos] == ["web-a"] and infos[0].started_at is not None
    assert reads == [] and dyn.resources.get("v1", "Pod").get.call_count == 1
    with pytest.raises(ValueError):
        p.pod_infos("kube-system")


def test_engines_with_capacity_matches_choose_server(db_session):
    assert db_placement.engines_with_capacity(db_session) == []
    _make_server(db_session)  # one active MySQL server
    assert db_placement.engines_with_capacity(db_session) == ["mysql"]
    db_session.add(models.DbServer(name="pg1", host="pg", port=5432, admin_user="a", admin_password_encrypted="x",
                                   max_databases=1, status="active", engine="pg"))
    db_session.commit()
    assert db_placement.engines_with_capacity(db_session) == ["mysql", "pg"]
    for e in ("mysql", "pg"):
        assert db_placement.choose_server(db_session, e).engine == e


def test_hot_request_cpu_budget(owner):
    """Process CPU per request in a TestClient loop (SQLite, fake kube). Typical 3-8 ms on a laptop; the 40 ms ceiling is
    for slow CI runners and only trips on a real regression (a heavy loop, repeated crypto or serialization). The median,
    because one full garbage collection, late in a long test run, costs more than all 20 requests."""
    import statistics
    import time
    aid = _mk_app(owner)
    for url in ("/auth/me", "/projects", "/apps", f"/apps/{aid}", f"/apps/{aid}/wiring"):
        owner.get(url)  # warm up (imports, settings cache)
        took = []
        for _ in range(20):
            t0 = time.process_time()
            assert owner.get(url).status_code == 200
            took.append((time.process_time() - t0) * 1000)
        per_request_ms = statistics.median(took)
        assert per_request_ms < 40, (url, per_request_ms)


def test_app_detail_etag_stable_then_changes(owner, kube):
    aid = _mk_app(owner)
    ns = f"app-{aid}"
    now = datetime.now(timezone.utc)
    kube.pod_lines[ns] = {"web-a": ["a line"]}
    kube.pod_meta[ns] = {"web-a": PodInfo(name="web-a", created_at=now - timedelta(hours=2), started_at=now - timedelta(hours=1),
                                          phase="Running", ready=True, rollout="x")}
    first = owner.get(f"/apps/{aid}")
    import time
    time.sleep(1.1)
    second = owner.get(f"/apps/{aid}", headers={"If-None-Match": first.headers["etag"]})
    assert second.status_code == 304 and second.headers["etag"] == first.headers["etag"]
    owner.patch(f"/apps/{aid}", json={"name": "renamed-app"})
    assert owner.get(f"/apps/{aid}").headers["etag"] != first.headers["etag"]
