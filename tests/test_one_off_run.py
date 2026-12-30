"""One-off runs: manifest constraints, one at a time, rate limit, status/log reads, redaction, authz."""
import datetime as dt

import pytest

from app import config, crypto, models
from app.dependencies import get_kube, get_registry
from app.main import app as fastapi_app
from app.providers.fake import FakeKubeProvider, FakeMySQLAdmin, FakeObjectStore, FakeRegistry
from app.reconciler import reconcile_all, reconcile_app
from tests.conftest import register_and_login

IMAGE = "ghcr.io/example/demo:latest"
CMD = {"command": ["python", "manage.py", "migrate"]}
SECRET_VALUE = "not-the-app-secret-value"


@pytest.fixture()
def kube():
    k = FakeKubeProvider()
    fastapi_app.dependency_overrides[get_kube] = lambda: k
    fastapi_app.dependency_overrides[get_registry] = lambda: FakeRegistry(default_size_bytes=1024)
    return k


@pytest.fixture()
def owned(make_client, kube, db_session):
    c = make_client()
    register_and_login(c, "owner@example.com")
    r = c.post("/apps", json={"name": "demo", "image": IMAGE, "port": 8080})
    assert r.status_code == 201, r.text
    app_id = r.json()["id"]
    _reconcile(db_session, kube, app_id)
    return c, app_id


def _row(db_session, app_id):
    db_session.expire_all()
    return db_session.get(models.App, app_id)


def _reconcile(db_session, kube, app_id):
    kube.forced_status[f"app-{app_id}"] = "running"
    reconcile_app(db_session, _row(db_session, app_id), kube=kube, mysql_admin_factory=lambda s: FakeMySQLAdmin(),
                  object_store=FakeObjectStore(), settings={"mysql_cidr": "10.1.0.0/16"})
    assert _row(db_session, app_id).status == "running"


def _job(kube, app_id, run_id):
    ms = [m for m in kube.applied[f"app-{app_id}"] if m["kind"] == "Job" and m["metadata"]["name"] == f"pp-run-{run_id}"]
    assert ms
    return ms[-1]


def _finish(kube, app_id, run_id, phase="succeeded", reason=None, exit_code=None):
    now = dt.datetime.now(dt.timezone.utc)
    kube.job_state[(f"app-{app_id}", f"pp-run-{run_id}")] = {"phase": phase, "reason": reason, "started_at": now,
                                                              "finished_at": now, "exit_code": exit_code}


def test_start_run_creates_a_constrained_job_and_audits(owned, kube, db_session):
    c, app_id = owned
    r = c.post(f"/apps/{app_id}/runs", json=CMD)
    assert r.status_code == 201, r.text
    body = r.json()
    assert body["status"] == "running" and body["command"] == CMD["command"]
    assert body["timeout_seconds"] == config.JOB_DEADLINE_SECONDS
    row = db_session.query(models.AppRun).one()
    assert row.app_id == app_id and row.active_slot == 1
    job = _job(kube, app_id, row.id)
    spec = job["spec"]
    assert spec["activeDeadlineSeconds"] == config.JOB_DEADLINE_SECONDS and spec["backoffLimit"] == config.JOB_BACKOFF_LIMIT
    assert spec["ttlSecondsAfterFinished"] == config.JOB_TTL_SECONDS
    dep = next(m for m in kube.applied[f"app-{app_id}"] if m["kind"] == "Deployment")["spec"]["template"]["spec"]
    pod = spec["template"]["spec"]
    assert pod["automountServiceAccountToken"] is False and pod["restartPolicy"] == "Never"
    ct, dct = pod["containers"][0], dep["containers"][0]
    for key in ("image", "envFrom", "securityContext"):
        assert ct[key] == dct[key], key
    assert ct["resources"]["limits"] == dct["resources"]["limits"]
    assert ct["resources"]["requests"]["cpu"] == f"{config.JOB_POD_REQUEST_CPU_M}m"
    assert ct["resources"]["requests"]["memory"] == f"{config.JOB_POD_REQUEST_MEMORY_MI}Mi"
    assert pod["priorityClassName"] == config.JOB_PRIORITY_CLASS
    assert ct["command"] == CMD["command"]
    assert "app" not in spec["template"]["metadata"]["labels"]
    audit = db_session.query(models.AuditLog).filter_by(action="app.run.create", target_id=str(app_id)).one()
    assert "manage.py" in audit.detail


def test_timeout_is_capped_and_validated(owned, kube, db_session):
    c, app_id = owned
    assert c.post(f"/apps/{app_id}/runs", json={**CMD, "timeout_seconds": config.JOB_DEADLINE_MAX_SECONDS + 1}).status_code == 422
    assert c.post(f"/apps/{app_id}/runs", json={**CMD, "timeout_seconds": 1}).status_code == 422
    r = c.post(f"/apps/{app_id}/runs", json={**CMD, "timeout_seconds": 120})
    assert r.status_code == 201 and r.json()["timeout_seconds"] == 120
    assert _job(kube, app_id, r.json()["id"])["spec"]["activeDeadlineSeconds"] == 120


def test_run_validation_errors(owned):
    c, app_id = owned
    for bad in ({"command": []}, {"command": "ls"}, {}, {**CMD, "extra": 1}, {"command": ["x\x00"]}):
        assert c.post(f"/apps/{app_id}/runs", json=bad).status_code == 422, bad


def test_one_run_at_a_time_then_next_after_finish(owned, kube, db_session):
    c, app_id = owned
    first = c.post(f"/apps/{app_id}/runs", json=CMD).json()["id"]
    r = c.post(f"/apps/{app_id}/runs", json=CMD)
    assert r.status_code == 409 and db_session.query(models.AppRun).count() == 1
    _finish(kube, app_id, first)
    r2 = c.post(f"/apps/{app_id}/runs", json=CMD)
    assert r2.status_code == 201
    db_session.expire_all()
    assert db_session.get(models.AppRun, first).active_slot is None


def test_failed_run_reports_reason(owned, kube):
    c, app_id = owned
    rid = c.post(f"/apps/{app_id}/runs", json=CMD).json()["id"]
    _finish(kube, app_id, rid, "failed", "DeadlineExceeded")
    got = c.get(f"/apps/{app_id}/runs/{rid}").json()
    assert got["status"] == "failed" and got["reason"] == "DeadlineExceeded"


def test_daily_rate_limit(owned, kube, db_session, monkeypatch):
    c, app_id = owned
    monkeypatch.setattr(config, "RUN_MAX_PER_DAY", 2)
    for _ in range(2):
        rid = c.post(f"/apps/{app_id}/runs", json=CMD).json()["id"]
        _finish(kube, app_id, rid)
    r = c.post(f"/apps/{app_id}/runs", json=CMD)
    assert r.status_code == 429 and r.headers.get("retry-after")
    assert db_session.query(models.AppRun).count() == 2


def test_history_is_pruned(owned, kube, db_session, monkeypatch):
    c, app_id = owned
    monkeypatch.setattr(config, "RUN_HISTORY_KEEP", 3)
    monkeypatch.setattr(config, "RUN_MAX_PER_DAY", 100)
    for _ in range(6):
        rid = c.post(f"/apps/{app_id}/runs", json=CMD).json()["id"]
        _finish(kube, app_id, rid)
    assert db_session.query(models.AppRun).count() <= 4
    assert len(c.get(f"/apps/{app_id}/runs").json()) <= 3


def test_run_refused_when_not_running_or_suspended(owned, kube, db_session):
    c, app_id = owned
    c.post(f"/apps/{app_id}/sleep")
    assert c.post(f"/apps/{app_id}/runs", json=CMD).status_code == 409
    c.post(f"/apps/{app_id}/wake")
    row = _row(db_session, app_id)
    from app import projects
    projects.suspend_app_row(row, "admin", None, "x")
    db_session.commit()
    assert c.post(f"/apps/{app_id}/runs", json=CMD).status_code == 409
    assert db_session.query(models.AppRun).count() == 0


def test_cluster_failure_frees_the_slot_and_returns_502(owned, kube, db_session, monkeypatch):
    c, app_id = owned
    def boom(manifests):
        raise RuntimeError("down")
    monkeypatch.setattr(kube, "apply", boom)
    assert c.post(f"/apps/{app_id}/runs", json=CMD).status_code == 502
    db_session.expire_all()
    assert db_session.query(models.AppRun).one().active_slot is None


def test_logs_are_tailed_capped_and_redacted(owned, kube, db_session):
    c, app_id = owned
    db_session.add(models.AppEnvVar(app_id=app_id, key="MY_VAR", value_encrypted=crypto.encrypt(SECRET_VALUE)))
    db_session.commit()
    rid = c.post(f"/apps/{app_id}/runs", json=CMD).json()["id"]
    ns = f"app-{app_id}"
    kube.job_lines[(ns, f"pp-run-{rid}")] = [
        "migrating", f"connected with {SECRET_VALUE}", "password=hunter22xyz", "Authorization: Bearer abcdefghijklmnop", "ok"]
    body = c.get(f"/apps/{app_id}/runs/{rid}/logs").json()
    text = "\n".join(body["lines"])
    assert body["lines"][0] == "migrating" and body["lines"][-1] == "ok"
    assert SECRET_VALUE not in text and "hunter22xyz" not in text and "abcdefghijklmnop" not in text
    assert c.get(f"/apps/{app_id}/runs/{rid}/logs?tail=2").json()["lines"][-1] == "ok"
    assert c.get(f"/apps/{app_id}/runs/{rid}/logs?tail=0").status_code == 422
    assert c.get(f"/apps/{app_id}/runs/{rid}/logs?tail={config.RUN_LOG_TAIL_MAX + 1}").status_code == 422


def test_one_unreadable_value_does_not_unmask_the_others(owned, kube, db_session):
    """K256."""
    c, app_id = owned
    for key, value in (("A_BROKEN", "nonsense"), ("MY_VAR", crypto.encrypt(SECRET_VALUE)), ("Z_BROKEN", "nonsense")):
        db_session.add(models.AppEnvVar(app_id=app_id, key=key, value_encrypted=value))
    db_session.commit()
    rid = c.post(f"/apps/{app_id}/runs", json=CMD).json()["id"]
    kube.job_lines[(f"app-{app_id}", f"pp-run-{rid}")] = [f"connected with {SECRET_VALUE}"]
    assert c.get(f"/apps/{app_id}/runs/{rid}/logs").json()["lines"] == ["connected with <redacted>"]


def test_log_size_cap(owned, kube, monkeypatch):
    c, app_id = owned
    monkeypatch.setattr(config, "RUN_LOG_MAX_BYTES", 100)
    rid = c.post(f"/apps/{app_id}/runs", json=CMD).json()["id"]
    kube.job_lines[(f"app-{app_id}", f"pp-run-{rid}")] = [f"line {i:03d} " + "x" * 20 for i in range(50)]
    body = c.get(f"/apps/{app_id}/runs/{rid}/logs").json()
    assert body["truncated"] is True and sum(len(x) + 1 for x in body["lines"]) <= 100
    assert body["lines"][-1].startswith("line 049")


def test_expired_run_has_no_logs_note(owned, kube, db_session):
    c, app_id = owned
    rid = c.post(f"/apps/{app_id}/runs", json=CMD).json()["id"]
    kube.applied[f"app-{app_id}"] = [m for m in kube.applied[f"app-{app_id}"] if m["kind"] != "Job"]
    row = db_session.get(models.AppRun, rid)
    row.created_at = row.created_at - dt.timedelta(hours=2)
    db_session.commit()
    assert c.get(f"/apps/{app_id}/runs/{rid}").json()["status"] == "expired"
    assert c.get(f"/apps/{app_id}/runs/{rid}/logs").json()["note"]


def test_reconciler_frees_the_slot_of_a_finished_unpolled_run(owned, kube, db_session):
    c, app_id = owned
    rid = c.post(f"/apps/{app_id}/runs", json=CMD).json()["id"]
    _finish(kube, app_id, rid)
    reconcile_all(db_session, kube=kube, mysql_admin_factory=lambda s: FakeMySQLAdmin(),
                  object_store=FakeObjectStore(), settings={"mysql_cidr": "10.1.0.0/16"})
    db_session.expire_all()
    assert db_session.get(models.AppRun, rid).active_slot is None


def test_authz_anonymous_and_other_tenant(owned, make_client, db_session):
    c, app_id = owned
    rid = c.post(f"/apps/{app_id}/runs", json=CMD).json()["id"]
    anon, other = make_client(), make_client()
    register_and_login(other, "other@example.com")
    for cl, expect in ((anon, 401), (other, 404)):
        base = f"/apps/{app_id}/runs"
        assert cl.post(base, json=CMD).status_code == expect
        assert cl.get(base).status_code == expect
        assert cl.get(f"{base}/{rid}").status_code == expect
        assert cl.get(f"{base}/{rid}/logs").status_code == expect
    assert db_session.query(models.AppRun).count() == 1


def test_platform_admin_who_is_not_a_member_cannot_run_commands(make_client, kube, db_session):
    admin = make_client()
    register_and_login(admin, "admin@example.com")  # first user = platform admin
    owner = make_client()
    register_and_login(owner, "owner2@example.com")
    app_id = owner.post("/apps", json={"name": "demo", "image": IMAGE, "port": 8080}).json()["id"]
    _reconcile(db_session, kube, app_id)
    assert admin.post(f"/apps/{app_id}/runs", json=CMD).status_code == 404


def test_run_of_another_app_is_not_reachable_through_my_app(owned, make_client, kube, db_session):
    c, app_id = owned
    other = make_client()
    register_and_login(other, "other@example.com")
    oid = other.post("/apps", json={"name": "theirs", "image": IMAGE, "port": 8080}).json()["id"]
    _reconcile(db_session, kube, oid)
    theirs = other.post(f"/apps/{oid}/runs", json=CMD).json()["id"]
    assert c.get(f"/apps/{app_id}/runs/{theirs}").status_code == 404
    assert c.get(f"/apps/{app_id}/runs/{theirs}/logs").status_code == 404


def test_read_scope_key_cannot_start_a_run(owned):
    from fastapi.testclient import TestClient
    c, app_id = owned
    key = c.post("/api/keys", json={"name": "ro", "scope": "read"}).json()["key"]
    k = TestClient(fastapi_app, headers={"Authorization": f"Bearer {key}"})
    assert k.get(f"/apps/{app_id}/runs").status_code == 200
    assert k.post(f"/apps/{app_id}/runs", json=CMD).status_code == 403


# --- CLI (against a mock transport) ---------------------------------------------------------------------------------
def test_failed_run_reports_exit_code_and_keeps_it_after_the_job_is_gone(owned, kube, db_session):
    c, app_id = owned
    rid = c.post(f"/apps/{app_id}/runs", json=CMD).json()["id"]
    _finish(kube, app_id, rid, "failed", "exit code 3", exit_code=3)
    got = c.get(f"/apps/{app_id}/runs/{rid}").json()
    assert got["exit_code"] == 3 and got["reason"] == "exit code 3"
    kube.job_state.clear()
    kube.applied[f"app-{app_id}"] = [m for m in kube.applied[f"app-{app_id}"] if m["kind"] != "Job"]
    again = c.get(f"/apps/{app_id}/runs/{rid}").json()
    assert again["status"] == "failed" and again["exit_code"] == 3 and again["reason"] == "exit code 3"
    db_session.expire_all()
    assert db_session.get(models.AppRun, rid).exit_code == 3


def test_oomkilled_run_reports_reason(owned, kube):
    c, app_id = owned
    rid = c.post(f"/apps/{app_id}/runs", json=CMD).json()["id"]
    _finish(kube, app_id, rid, "failed", "OOMKilled", exit_code=137)
    got = c.get(f"/apps/{app_id}/runs/{rid}").json()
    assert got["reason"] == "OOMKilled" and got["exit_code"] == 137


def test_succeeded_run_has_zero_exit_code(owned, kube):
    c, app_id = owned
    rid = c.post(f"/apps/{app_id}/runs", json=CMD).json()["id"]
    _finish(kube, app_id, rid, exit_code=0)
    got = c.get(f"/apps/{app_id}/runs/{rid}").json()
    assert got["status"] == "succeeded" and got["exit_code"] == 0


def test_unreported_run_past_timeout_is_expired_and_its_job_deleted(owned, kube, db_session):
    c, app_id = owned
    rid = c.post(f"/apps/{app_id}/runs", json={**CMD, "timeout_seconds": 10}).json()["id"]
    assert c.get(f"/apps/{app_id}/runs/{rid}").json()["status"] in ("pending", "running")
    old = dt.datetime.now(dt.timezone.utc) - dt.timedelta(seconds=10 + config.RUN_EXPIRY_GRACE_SECONDS + 5)
    db_session.expire_all()
    db_session.get(models.AppRun, rid).created_at = old
    db_session.commit()
    got = c.get(f"/apps/{app_id}/runs/{rid}").json()
    assert got["status"] == "failed" and got["reason"] == "timed out"
    assert (f"app-{app_id}", f"pp-run-{rid}") in kube.jobs_deleted
    db_session.expire_all()
    assert db_session.get(models.AppRun, rid).active_slot is None
    assert c.post(f"/apps/{app_id}/runs", json=CMD).status_code == 201


def test_run_within_grace_is_not_expired(owned, kube, db_session):
    c, app_id = owned
    rid = c.post(f"/apps/{app_id}/runs", json={**CMD, "timeout_seconds": 10}).json()["id"]
    old = dt.datetime.now(dt.timezone.utc) - dt.timedelta(seconds=10 + 2)
    db_session.expire_all()
    db_session.get(models.AppRun, rid).created_at = old
    db_session.commit()
    assert c.get(f"/apps/{app_id}/runs/{rid}").json()["status"] != "failed"
    assert kube.jobs_deleted == []


def _cli(argv, routes, monkeypatch, capsys):
    import httpx
    from cli import picopaas
    from tests.test_cli_commands import run
    monkeypatch.setattr(picopaas, "_POLL_S", 0)
    return run(argv, {k: (v if callable(v) or isinstance(v, httpx.Response) else httpx.Response(200, json=v)) for k, v in routes.items()},
               monkeypatch, capsys)


def _run_routes(statuses, lines):
    import httpx
    state = iter(statuses)
    started = {"command": None}

    def create(req):
        import json
        started["command"] = json.loads(req.content)
        return httpx.Response(201, json={"id": 7, "status": "pending", "timeout_seconds": 600, "command": started["command"]["command"]})

    def poll(req):
        s = next(state)
        return httpx.Response(200, json={"id": 7, "status": s, "reason": "DeadlineExceeded" if s == "failed" else None})

    return started, {("POST", "/apps/5/runs"): create, ("GET", "/apps/5/runs/7"): poll,
                     ("GET", "/apps/5/runs/7/logs"): httpx.Response(200, json={"lines": lines, "truncated": False})}


def test_cli_run_streams_output_and_exits_zero(monkeypatch, capsys):
    started, routes = _run_routes(["running", "succeeded"], ["migrating", "done"])
    code, out, err, _ = _cli(["run", "demo", "--", "python", "manage.py", "migrate"], routes, monkeypatch, capsys)
    assert code == 0 and out == "migrating\ndone\n" and "Started run 7" in err
    assert started["command"] == {"command": ["python", "manage.py", "migrate"]}


@pytest.mark.parametrize("argv,body", [
    (["--timeout", "30", "demo", "--", "ls"], {"command": ["ls"], "timeout_seconds": 30}),
    (["demo", "--timeout", "30", "--", "ls", "-la"], {"command": ["ls", "-la"], "timeout_seconds": 30}),
    (["demo", "--timeout=30", "ls", "-la"], {"command": ["ls", "-la"], "timeout_seconds": 30}),
    (["demo", "ls", "-la", "--timeout", "30"], {"command": ["ls", "-la", "--timeout", "30"]}),
    (["demo", "--", "--timeout", "30", "--project", "x"], {"command": ["--timeout", "30", "--project", "x"]}),
])
def test_cli_run_options_before_and_after_the_name(argv, body, monkeypatch, capsys):
    started, routes = _run_routes(["succeeded"], [])
    code, _, _, _ = _cli(["run", *argv], routes, monkeypatch, capsys)
    assert code == 0 and started["command"] == body


@pytest.mark.parametrize("argv", [["demo", "--timeout"], ["demo", "--timeout", "--", "ls"], ["demo", "--timeout", "x", "--", "ls"], ["demo", "--timout", "5", "--", "ls"]])
def test_cli_run_bad_options_after_the_name(argv, monkeypatch, capsys):
    with pytest.raises(SystemExit) as e:
        _cli(["run", *argv], {}, monkeypatch, capsys)
    assert e.value.code == 2


def test_cli_run_and_cron_add_take_project_after_the_name(monkeypatch, capsys):
    import httpx
    started, routes = _run_routes(["succeeded"], [])
    routes[("GET", "/projects")] = [{"id": 7, "slug": "team", "name": "Team", "is_personal": False}]
    routes[("POST", "/apps/5/jobs")] = lambda req: started.update(job=req.content) or httpx.Response(201, json={"name": "j", "schedule": "0 3 * * *"})
    for argv in (["run", "demo", "--project", "team", "--", "ls"], ["cron", "add", "demo", "j", "0 3 * * *", "--project", "team", "--", "ls"]):
        code, _, _, seen = _cli(argv, routes, monkeypatch, capsys)
        assert code == 0 and "project_id=7" in str(seen[1].url)
    assert started["command"] == {"command": ["ls"]} and b'"command":["ls"]' in started["job"]


def test_cli_run_failure_exits_nonzero_with_reason(monkeypatch, capsys):
    _, routes = _run_routes(["failed"], ["boom"])
    code, out, err, _ = _cli(["run", "demo", "--timeout", "30", "--", "false"], routes, monkeypatch, capsys)
    assert code == 1 and "boom" in out and "DeadlineExceeded" in err


def test_cli_run_needs_a_command(monkeypatch, capsys):
    code, _, err, seen = _cli(["run", "demo"], {}, monkeypatch, capsys)
    assert code == 1 and "Give a command" in err and not [r for r in seen if r.method == "POST"]


def test_cli_cron_add_ls_rm_logs(monkeypatch, capsys):
    import json
    import httpx
    job = {"id": 3, "name": "nightly", "schedule": "0 3 * * *", "command": ["python", "t.py"], "state": "active",
           "last_run": {"status": "succeeded"}}
    posted = {}

    def add(req):
        posted.update(json.loads(req.content))
        return httpx.Response(201, json=job)

    routes = {("GET", "/apps/5/jobs"): httpx.Response(200, json=[job]), ("POST", "/apps/5/jobs"): add,
              ("DELETE", "/apps/5/jobs/3"): httpx.Response(204),
              ("GET", "/apps/5/jobs/3/logs"): httpx.Response(200, json={"lines": ["hello"]})}
    code, out, _, _ = _cli(["cron", "ls", "demo"], routes, monkeypatch, capsys)
    assert code == 0 and "nightly" in out and "0 3 * * *" in out and "succeeded" in out
    code, out, _, _ = _cli(["cron", "add", "demo", "nightly", "0 3 * * *", "--", "python", "t.py"], routes, monkeypatch, capsys)
    assert code == 0 and posted == {"name": "nightly", "schedule": "0 3 * * *", "command": ["python", "t.py"]}
    code, out, _, _ = _cli(["cron", "logs", "demo", "nightly"], routes, monkeypatch, capsys)
    assert code == 0 and out == "hello\n"
    code, out, _, seen = _cli(["cron", "rm", "demo", "nightly"], routes, monkeypatch, capsys)
    assert code == 0 and ("DELETE", "/apps/5/jobs/3") in [(r.method, r.url.path) for r in seen]
    code, _, err, _ = _cli(["cron", "rm", "demo", "ghost"], routes, monkeypatch, capsys)
    assert code == 1 and "no scheduled job named ghost" in err


def test_cluster_cap_on_active_runs(make_client, owned, kube, db_session, monkeypatch):
    c, app_id = owned
    monkeypatch.setattr(config, "JOBS_MAX_ACTIVE_CLUSTER", 1)
    other = make_client()
    register_and_login(other, "second@example.com")
    oid = other.post("/apps", json={"name": "other", "image": IMAGE, "port": 8080}).json()["id"]
    _reconcile(db_session, kube, oid)
    assert c.post(f"/apps/{app_id}/runs", json=CMD).status_code == 201
    r = other.post(f"/apps/{oid}/runs", json=CMD)
    assert r.status_code == 429 and r.headers.get("retry-after") and "try again" in r.json()["detail"].lower()
    assert db_session.query(models.AppRun).count() == 1
    assert not [m for m in kube.applied.get(f"app-{oid}", []) if m["kind"] == "Job"]


def test_cluster_cap_frees_when_a_run_finishes(make_client, owned, kube, db_session, monkeypatch):
    c, app_id = owned
    monkeypatch.setattr(config, "JOBS_MAX_ACTIVE_CLUSTER", 1)
    other = make_client()
    register_and_login(other, "second@example.com")
    oid = other.post("/apps", json={"name": "other", "image": IMAGE, "port": 8080}).json()["id"]
    _reconcile(db_session, kube, oid)
    rid = c.post(f"/apps/{app_id}/runs", json=CMD).json()["id"]
    assert other.post(f"/apps/{oid}/runs", json=CMD).status_code == 429
    _finish(kube, app_id, rid)
    c.get(f"/apps/{app_id}/runs/{rid}")  # polling settles the slot
    assert other.post(f"/apps/{oid}/runs", json=CMD).status_code == 201


def test_cluster_cap_check_takes_the_platform_lock_first(owned, kube, db_session, monkeypatch):
    """K174: the cap count runs after a lock_first on the platform singleton (the suite guard would fail otherwise)."""
    from app import db_locking
    c, app_id = owned
    seen = []
    real = db_locking.lock_first
    monkeypatch.setattr(db_locking, "lock_first", lambda s, stmt, keys=(): seen.append(tuple(keys)) or real(s, stmt, keys))
    assert c.post(f"/apps/{app_id}/runs", json=CMD).status_code == 201
    assert (("platform", 1),) in seen


def test_run_raises_the_quota_before_the_job_is_applied(owned, kube):
    c, app_id = owned
    base = int([m for m in kube.applied[f"app-{app_id}"] if m["kind"] == "ResourceQuota"][-1]["spec"]["hard"]["pods"])
    order = []
    real = kube.apply
    kube.apply = lambda ms: (order.extend((m["kind"], m["spec"]["hard"]["pods"] if m["kind"] == "ResourceQuota" else None) for m in ms),
                             real(ms))[1]
    assert c.post(f"/apps/{app_id}/runs", json=CMD).status_code == 201
    kinds = [k for k, _ in order]
    assert kinds.index("ResourceQuota") < kinds.index("Job")
    assert int(dict(order)["ResourceQuota"]) == base + 1


def test_quota_headroom_goes_when_the_run_is_over(owned, kube, db_session):
    c, app_id = owned
    base = int([m for m in kube.applied[f"app-{app_id}"] if m["kind"] == "ResourceQuota"][-1]["spec"]["hard"]["pods"])
    rid = c.post(f"/apps/{app_id}/runs", json=CMD).json()["id"]
    _finish(kube, app_id, rid)
    c.get(f"/apps/{app_id}/runs/{rid}")  # settles the run (frees the slot)
    kube.forced_status[f"app-{app_id}"] = "running"
    reconcile_all(db_session, kube=kube, mysql_admin_factory=lambda s: FakeMySQLAdmin(), object_store=FakeObjectStore(),
                  settings={"mysql_cidr": "10.1.0.0/16"})
    q = [m for m in kube.applied[f"app-{app_id}"] if m["kind"] == "ResourceQuota"][-1]
    assert int(q["spec"]["hard"]["pods"]) == base


def test_sleeping_stops_the_in_flight_run(owned, kube, db_session):
    c, app_id = owned
    rid = c.post(f"/apps/{app_id}/runs", json=CMD).json()["id"]
    assert c.post(f"/apps/{app_id}/sleep").status_code == 200
    assert (f"app-{app_id}", f"pp-run-{rid}") in kube.jobs_deleted
    run = db_session.get(models.AppRun, rid)
    assert run.active_slot is None and run.stop_reason == "stopped: app sleeping"
    body = c.get(f"/apps/{app_id}/runs/{rid}").json()
    assert body["status"] == "failed" and body["reason"] == "stopped: app sleeping"


def test_suspending_stops_the_in_flight_run_on_the_next_tick(owned, kube, db_session):
    from app import projects
    c, app_id = owned
    rid = c.post(f"/apps/{app_id}/runs", json=CMD).json()["id"]
    projects.suspend_app_row(_row(db_session, app_id), "admin", None, "x")
    db_session.commit()
    reconcile_all(db_session, kube=kube, mysql_admin_factory=lambda s: FakeMySQLAdmin(), object_store=FakeObjectStore(),
                  settings={"mysql_cidr": "10.1.0.0/16"})
    assert (f"app-{app_id}", f"pp-run-{rid}") in kube.jobs_deleted
    run = db_session.get(models.AppRun, rid)
    assert run.active_slot is None and run.stop_reason == "stopped: app suspended"


def test_cli_run_exits_with_the_runs_exit_code(monkeypatch, capsys):
    import httpx
    _, routes = _run_routes(["failed"], ["boom"])
    routes[("GET", "/apps/5/runs/7")] = httpx.Response(200, json={"id": 7, "status": "failed", "reason": "exit code 3", "exit_code": 3})
    code, _, err, _ = _cli(["run", "demo", "--", "false"], routes, monkeypatch, capsys)
    assert code == 3 and "exit code 3" in err


def test_terminated_state_reads_exit_code_and_oomkilled():
    from app.providers import kube as kube_mod
    pod = {"status": {"containerStatuses": [
        {"name": "sidecar", "state": {"terminated": {"exitCode": 9}}},
        {"name": kube_mod.APP_CONTAINER, "state": {"terminated": {"exitCode": 137, "reason": "OOMKilled"}}}]}}
    assert kube_mod._terminated_state(pod) == (137, "OOMKilled")
    assert kube_mod._terminated_state({"status": {}}) == (None, None)
