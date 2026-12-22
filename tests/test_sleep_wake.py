"""Manual sleep and wake: state, zero-replica manifest, wake limit re-check, suspension, no false alarms, CLI."""
from datetime import datetime, timedelta

import httpx
import pytest

from app import advisor, health, models, projects
from app.advisor import AppFacts
from app.dependencies import get_kube, get_registry
from app.main import app as fastapi_app
from app.providers.fake import FakeKubeProvider, FakeMySQLAdmin, FakeObjectStore, FakeRegistry
from app.reconciler import reconcile_all, reconcile_app
from cli import picopaas
from tests.conftest import register_and_login

IMAGE = "ghcr.io/example/demo:latest"


@pytest.fixture()
def kube():
    k = FakeKubeProvider()
    fastapi_app.dependency_overrides[get_kube] = lambda: k
    fastapi_app.dependency_overrides[get_registry] = lambda: FakeRegistry(default_size_bytes=1024)
    return k


@pytest.fixture()
def owned(make_client, kube):
    c = make_client()
    register_and_login(c, "owner@example.com")
    r = c.post("/apps", json={"name": "demo", "image": IMAGE, "port": 8080})
    assert r.status_code == 201, r.text
    return c, r.json()["id"]


def _row(db_session, app_id):
    db_session.expire_all()
    return db_session.get(models.App, app_id)


def _reconcile(db_session, kube, app_id, **kw):
    reconcile_app(db_session, _row(db_session, app_id), kube=kube, mysql_admin_factory=lambda s: FakeMySQLAdmin(),
                  object_store=FakeObjectStore(), settings={"mysql_cidr": "10.1.0.0/16"}, **kw)


def _deployment(kube, app_id):
    ns = f"app-{app_id}"
    ms = [m for m in kube.applied.get(ns, []) if m["kind"] == "Deployment"]
    assert ms, f"no Deployment applied in {list(kube.applied)}"
    return ms[-1]


def _go_running(db_session, kube, app_id):
    kube.forced_status[f"app-{app_id}"] = "running"
    _reconcile(db_session, kube, app_id)
    assert _row(db_session, app_id).status == "running"


def test_sleep_sets_state_and_reports_sleeping(owned, db_session):
    c, app_id = owned
    r = c.post(f"/apps/{app_id}/sleep")
    assert r.status_code == 200 and r.json()["status"] == "sleeping" and r.json()["sleeping"] is True
    row = _row(db_session, app_id)
    assert row.sleeping and row.slept_at is not None and row.status == "pending"
    assert db_session.query(models.AuditLog).filter_by(action="app.sleep", target_id=str(app_id)).count() == 1
    assert c.get(f"/apps/{app_id}").json()["status"] == "sleeping"
    assert [a["status"] for a in c.get("/apps").json()] == ["sleeping"]


def test_sleep_twice_is_idempotent_and_audited_once(owned, db_session):
    c, app_id = owned
    assert c.post(f"/apps/{app_id}/sleep").status_code == 200
    assert c.post(f"/apps/{app_id}/sleep").status_code == 200
    assert db_session.query(models.AuditLog).filter_by(action="app.sleep").count() == 1


def test_reconciler_renders_zero_replicas_and_settles_on_sleeping(owned, kube, db_session):
    c, app_id = owned
    _go_running(db_session, kube, app_id)
    assert _deployment(kube, app_id)["spec"]["replicas"] == 1
    c.post(f"/apps/{app_id}/sleep")
    _reconcile(db_session, kube, app_id)
    assert _deployment(kube, app_id)["spec"]["replicas"] == 0
    row = _row(db_session, app_id)
    assert row.status == "sleeping" and row.status_detail is None and row.error_count == 0
    # domains stay: the Ingress is still rendered (an asleep app is not a suspended one)
    assert any(m["kind"] == "Ingress" for m in kube.applied[f"app-{app_id}"][-6:])


def test_sleeping_app_is_not_redeployed_by_the_sweep_and_survives_restore_of_drift(owned, kube, db_session):
    c, app_id = owned
    _go_running(db_session, kube, app_id)
    c.post(f"/apps/{app_id}/sleep")
    reconcile_all(db_session, kube=kube, mysql_admin_factory=lambda s: FakeMySQLAdmin(),
                  object_store=FakeObjectStore(), settings={"mysql_cidr": "10.1.0.0/16"})
    assert _row(db_session, app_id).status == "sleeping"
    row = _row(db_session, app_id)
    row.rendered_hash = "stale"  # a platform upgrade changes the render: the drift sweep re-applies, still at zero
    db_session.commit()
    reconcile_all(db_session, kube=kube, mysql_admin_factory=lambda s: FakeMySQLAdmin(),
                  object_store=FakeObjectStore(), settings={"mysql_cidr": "10.1.0.0/16"})
    assert _deployment(kube, app_id)["spec"]["replicas"] == 0 and _row(db_session, app_id).status == "sleeping"


def test_wake_requeues_and_renders_one_replica(owned, kube, db_session):
    c, app_id = owned
    _go_running(db_session, kube, app_id)
    c.post(f"/apps/{app_id}/sleep")
    _reconcile(db_session, kube, app_id)
    r = c.post(f"/apps/{app_id}/wake")
    assert r.status_code == 200 and r.json()["sleeping"] is False and r.json()["status"] == "pending"
    row = _row(db_session, app_id)
    assert row.sleeping is False and row.slept_at is None
    kube.forced_status[f"app-{app_id}"] = "running"
    _reconcile(db_session, kube, app_id)
    assert _deployment(kube, app_id)["spec"]["replicas"] == 1 and _row(db_session, app_id).status == "running"
    assert db_session.query(models.AuditLog).filter_by(action="app.wake", target_id=str(app_id)).count() == 1


def test_wake_on_an_awake_app_is_a_noop(owned, db_session):
    c, app_id = owned
    r = c.post(f"/apps/{app_id}/wake")
    assert r.status_code == 200 and r.json()["sleeping"] is False
    assert db_session.query(models.AuditLog).filter_by(action="app.wake").count() == 0


def test_wake_rechecks_the_app_limit(make_client, kube, db_session):
    register_and_login(make_client(), "admin@example.com")  # the first account is the platform admin
    c = make_client()
    register_and_login(c, "regular@example.com")
    owner = db_session.query(models.User).filter_by(email="regular@example.com").one()
    owner.app_limit = 2
    db_session.commit()
    app_id = c.post("/apps", json={"name": "demo", "image": IMAGE, "port": 8080}).json()["id"]
    owner = db_session.get(models.User, _row(db_session, app_id).owner_id)
    owner.app_limit = 2
    db_session.commit()
    second = c.post("/apps", json={"name": "second", "image": IMAGE, "port": 8080})
    assert second.status_code == 201, second.text
    assert c.post(f"/apps/{app_id}/sleep").status_code == 200
    # the slot is still counted while asleep: a third app can't be created
    assert c.post("/apps", json={"name": "third", "image": IMAGE, "port": 8080}).status_code == 403
    owner.app_limit = 1  # the limit dropped while it slept
    db_session.commit()
    r = c.post(f"/apps/{app_id}/wake")
    assert r.status_code == 409 and "limit of 1 app" in r.json()["detail"]
    assert _row(db_session, app_id).sleeping is True
    assert db_session.query(models.AuditLog).filter_by(action="app.wake").count() == 0


def test_suspended_app_can_neither_sleep_nor_wake(owned, db_session):
    c, app_id = owned
    c.post(f"/apps/{app_id}/sleep")
    row = _row(db_session, app_id)
    projects.suspend_app_row(row, "admin", None, "abuse")
    db_session.commit()
    for verb in ("sleep", "wake"):
        r = c.post(f"/apps/{app_id}/{verb}")
        assert r.status_code == 409 and "suspended" in r.json()["detail"]
    assert _row(db_session, app_id).sleeping is True


def test_restoring_a_suspended_sleeping_app_keeps_it_asleep(owned, kube, db_session):
    c, app_id = owned
    c.post(f"/apps/{app_id}/sleep")
    row = _row(db_session, app_id)
    projects.suspend_app_row(row, "admin", None, "abuse")
    db_session.commit()
    projects.restore_app_row(_row(db_session, app_id))
    db_session.commit()
    _reconcile(db_session, kube, app_id)
    assert _deployment(kube, app_id)["spec"]["replicas"] == 0 and _row(db_session, app_id).status == "sleeping"


def test_suspended_project_refuses_sleep(owned, db_session):
    c, app_id = owned
    project = db_session.get(models.Project, _row(db_session, app_id).project_id)
    project.status = "suspended"
    db_session.commit()
    assert c.post(f"/apps/{app_id}/sleep").status_code == 403


def test_anonymous_gets_401(owned, make_client):
    _, app_id = owned
    anon = make_client()
    for verb in ("sleep", "wake"):
        assert anon.post(f"/apps/{app_id}/{verb}").status_code == 401


def test_other_user_gets_404_and_cannot_change_state(owned, make_client, db_session):
    _, app_id = owned
    other = make_client()
    register_and_login(other, "other@example.com")
    for verb in ("sleep", "wake"):
        assert other.post(f"/apps/{app_id}/{verb}").status_code == 404
    assert _row(db_session, app_id).sleeping is False


def test_unknown_app_404(owned):
    c, _ = owned
    assert c.post("/apps/99999/sleep").status_code == 404


def test_read_only_key_cannot_sleep(owned, make_client):
    c, app_id = owned
    key = c.post("/api/keys", json={"scope": "read"}).json()["key"]
    r = make_client().post(f"/apps/{app_id}/sleep", headers={"Authorization": f"Bearer {key}"})
    assert r.status_code == 403


def test_full_key_can_sleep_and_wake(owned, make_client):
    c, app_id = owned
    key = c.post("/api/keys").json()["key"]
    h = {"Authorization": f"Bearer {key}"}
    k = make_client()
    assert k.post(f"/apps/{app_id}/sleep", headers=h).json()["status"] == "sleeping"
    assert k.post(f"/apps/{app_id}/wake", headers=h).json()["sleeping"] is False


# --- no false alarms ---

def test_advisor_has_no_findings_for_a_sleeping_app():
    now = datetime(2026, 11, 12, 15, 0, 0)
    f = AppFacts(app_id=7, name="demo", now=now, created_at=now - timedelta(days=30), status="sleeping",
                 status_reason="crash_loop")
    assert advisor.evaluate(f) == []


def test_health_snapshot_expects_no_pods_and_counts_sleeping(owned, kube, make_client, db_session):
    c, app_id = owned
    c.post(f"/apps/{app_id}/sleep")
    _reconcile(db_session, kube, app_id)
    snap = health.build(db_session, kube, [])
    entry = next(a for a in snap["apps"] if a["id"] == app_id)
    assert entry["replicas"] == 0 and entry["cpu_capacity_m"] == 0 and entry["status"] == "sleeping"
    assert "sleeping" in health.WORKLOAD_STATUSES


def test_metric_sampler_skips_sleeping_apps(owned, kube, db_session):
    c, app_id = owned
    c.post(f"/apps/{app_id}/sleep")
    row = _row(db_session, app_id)
    row.status = "sleeping"
    db_session.commit()
    kube.snapshot = {"nodes": [], "metrics_available": True, "errors": [], "pods": [
        {"namespace": f"app-{app_id}", "name": "p", "ready": True, "restarts": 0, "cpu_used_m": 5, "mem_used_mi": 5}]}
    assert health.sample_app_metrics(db_session, kube) == 0


# --- CLI ---

def _cli(argv, monkeypatch, capsys, status=200):
    seen = []

    def handler(req):
        seen.append((req.method, req.url.path))
        if req.url.path == "/apps":
            return httpx.Response(200, json=[{"id": 5, "name": "demo", "hostname": "h", "status": "running"}])
        return httpx.Response(status, json={"detail": "This app is suspended, so it can't be woken."} if status != 200 else {})

    monkeypatch.setenv("PICOPAAS_TOKEN", "pp_sk_test")
    monkeypatch.setenv("PICOPAAS_URL", "https://pp.test")
    code = picopaas.main(argv, transport=httpx.MockTransport(handler))
    out = capsys.readouterr()
    return code, out.out, out.err, seen


def test_cli_sleep_and_wake(monkeypatch, capsys):
    code, out, _, seen = _cli(["sleep", "demo"], monkeypatch, capsys)
    assert code == 0 and ("POST", "/apps/5/sleep") in seen and "going to sleep" in out
    code, out, _, seen = _cli(["wake", "demo"], monkeypatch, capsys)
    assert code == 0 and ("POST", "/apps/5/wake") in seen and "Waking demo" in out


def test_cli_wake_error_and_unknown_app(monkeypatch, capsys):
    code, _, err, _ = _cli(["wake", "demo"], monkeypatch, capsys, status=409)
    assert code == 1 and "suspended" in err
    code, _, err, _ = _cli(["sleep", "ghost"], monkeypatch, capsys)
    assert code == 1 and "No app named ghost" in err


def test_sleep_and_wake_are_throttled_per_app(owned, db_session, monkeypatch):
    from app import config
    monkeypatch.setattr(config, "RATE_LIMIT_ENABLED", True)
    c, app_id = owned
    for i in range(config.SLEEP_WAKE_PER_HOUR):
        assert c.post(f"/apps/{app_id}/{'sleep' if i % 2 == 0 else 'wake'}").status_code == 200
    r = c.post(f"/apps/{app_id}/sleep")
    assert r.status_code == 429 and int(r.headers["Retry-After"]) > 0
    assert c.post(f"/apps/{app_id}/wake").status_code == 429


def test_wake_keeps_the_failure_backoff(owned, db_session):
    c, app_id = owned
    assert c.post(f"/apps/{app_id}/sleep").status_code == 200
    row = _row(db_session, app_id)
    row.error_count, row.error_retryable = 3, True
    db_session.commit()
    assert c.post(f"/apps/{app_id}/wake").status_code == 200
    assert _row(db_session, app_id).error_count == 3
