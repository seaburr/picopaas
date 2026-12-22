"""Scheduled jobs (cron): schedule validation, CronJob manifest constraints, authz, reconciler sync, suspend/sleep."""
import datetime as dt

import pytest

from app import config, cronspec, jobs, k8s_manifests, models
from app.dependencies import get_kube, get_registry
from app.main import app as fastapi_app
from app.providers.fake import FakeKubeProvider, FakeMySQLAdmin, FakeObjectStore, FakeRegistry
from app.reconciler import reconcile_all, reconcile_app
from tests.conftest import register_and_login

IMAGE = "ghcr.io/example/demo:latest"
JOB = {"name": "nightly", "schedule": "*/15 * * * *", "command": ["python", "task.py"]}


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


def _sweep(db_session, kube):
    reconcile_all(db_session, kube=kube, mysql_admin_factory=lambda s: FakeMySQLAdmin(),
                  object_store=FakeObjectStore(), settings={"mysql_cidr": "10.1.0.0/16"})


def _cronjobs(kube, app_id):
    return kube.list_cronjobs(f"app-{app_id}")


def _manifest(kube, app_id):
    ms = [m for m in kube.applied[f"app-{app_id}"] if m["kind"] == "CronJob"]
    assert ms
    return ms[-1]


# --- schedule validation -------------------------------------------------------------------------------------------
@pytest.mark.parametrize("sched", ["*/5 * * * *", "0 3 * * *", "0,30 9-17 * * 1-5", "5/20 * * * *", "0 0 1 1 0"])
def test_valid_schedules_are_accepted(sched):
    assert cronspec.validate(sched) == sched


@pytest.mark.parametrize("sched", ["* * * * *", "*/4 * * * *", "0,3 * * * *", "0 0 * *", "@hourly", "61 * * * *",
                                   "*/0 * * * *", "a b c d e", "0 24 * * *", "5-1 * * * *", "0 0 0 * *", "", "0 0 * * * *"])
def test_bad_or_too_frequent_schedules_are_refused(sched):
    with pytest.raises(cronspec.ScheduleError):
        cronspec.validate(sched)


def test_minimum_interval_comes_from_config(monkeypatch):
    monkeypatch.setattr(config, "JOB_MIN_INTERVAL_MINUTES", 10)
    with pytest.raises(cronspec.ScheduleError):
        cronspec.validate("*/5 * * * *")
    assert cronspec.validate("*/10 * * * *")


@pytest.mark.parametrize("command", [[], "python x", ["a\x00b"], [""], ["x"] * (config.JOB_COMMAND_MAX_ARGS + 1),
                                     ["x" * (config.JOB_ARG_MAX + 1)], [1], ["x" * config.JOB_ARG_MAX] * 5])
def test_bad_commands_fail_validation(command):
    with pytest.raises(jobs.JobInputError):
        jobs.validate_command(command)


# --- API -------------------------------------------------------------------------------------------------------------
def test_create_job_persists_applies_a_cronjob_and_audits(owned, kube, db_session):
    c, app_id = owned
    r = c.post(f"/apps/{app_id}/jobs", json=JOB)
    assert r.status_code == 201, r.text
    body = r.json()
    assert body["name"] == "nightly" and body["state"] == "active" and body["last_run"] is None
    row = db_session.query(models.AppJob).one()
    assert row.app_id == app_id and row.command == ["python", "task.py"] and row.applied_hash
    assert [x["name"] for x in _cronjobs(kube, app_id)] == [f"pp-cron-{row.id}"]
    assert db_session.query(models.AuditLog).filter_by(action="app.job.create", target_id=str(app_id)).count() == 1


def test_create_job_validation_errors(owned):
    c, app_id = owned
    for bad in ({**JOB, "schedule": "* * * * *"}, {**JOB, "name": "Bad Name"}, {**JOB, "command": []},
                {**JOB, "extra": 1}, {**JOB, "schedule": "nope"}):
        assert c.post(f"/apps/{app_id}/jobs", json=bad).status_code == 422, bad


def test_duplicate_name_and_cap(owned, db_session):
    c, app_id = owned
    assert c.post(f"/apps/{app_id}/jobs", json=JOB).status_code == 201
    assert c.post(f"/apps/{app_id}/jobs", json=JOB).status_code == 409
    for i in range(config.JOBS_MAX_PER_APP - 1):
        assert c.post(f"/apps/{app_id}/jobs", json={**JOB, "name": f"j{i}"}).status_code == 201
    r = c.post(f"/apps/{app_id}/jobs", json={**JOB, "name": "one-too-many"})
    assert r.status_code == 409 and db_session.query(models.AppJob).count() == config.JOBS_MAX_PER_APP


def test_list_get_patch_delete(owned, kube, db_session):
    c, app_id = owned
    jid = c.post(f"/apps/{app_id}/jobs", json=JOB).json()["id"]
    assert [j["id"] for j in c.get(f"/apps/{app_id}/jobs").json()] == [jid]
    assert c.get(f"/apps/{app_id}/jobs/{jid}").json()["command"] == ["python", "task.py"]
    h1 = db_session.get(models.AppJob, jid).applied_hash
    r = c.patch(f"/apps/{app_id}/jobs/{jid}", json={"schedule": "0 3 * * *", "command": ["sh", "-c", "echo hi"], "enabled": False})
    assert r.status_code == 200 and r.json()["state"] == "disabled"
    db_session.expire_all()
    row = db_session.get(models.AppJob, jid)
    assert row.schedule == "0 3 * * *" and row.enabled is False and row.applied_hash != h1
    assert _manifest(kube, app_id)["spec"]["suspend"] is True
    assert c.patch(f"/apps/{app_id}/jobs/{jid}", json={"schedule": "* * * * *"}).status_code == 422
    assert c.patch(f"/apps/{app_id}/jobs/{jid}", json={"unknown": 1}).status_code == 422
    assert c.delete(f"/apps/{app_id}/jobs/{jid}").status_code == 204
    db_session.expire_all()
    assert db_session.query(models.AppJob).count() == 0 and _cronjobs(kube, app_id) == []
    assert c.get(f"/apps/{app_id}/jobs/{jid}").status_code == 404
    actions = {a.action for a in db_session.query(models.AuditLog)}
    assert {"app.job.create", "app.job.update", "app.job.delete"} <= actions


def test_authz_anonymous_and_other_tenant(owned, make_client, db_session):
    c, app_id = owned
    jid = c.post(f"/apps/{app_id}/jobs", json=JOB).json()["id"]
    anon = make_client()
    other = make_client()
    register_and_login(other, "other@example.com")
    for cl, expect in ((anon, 401), (other, 404)):
        base = f"/apps/{app_id}/jobs"
        assert cl.get(base).status_code == expect
        assert cl.post(base, json=JOB).status_code == expect
        assert cl.get(f"{base}/{jid}").status_code == expect
        assert cl.patch(f"{base}/{jid}", json={"enabled": False}).status_code == expect
        assert cl.delete(f"{base}/{jid}").status_code == expect
        assert cl.get(f"{base}/{jid}/logs").status_code == expect
    assert db_session.query(models.AppJob).count() == 1


def test_job_of_another_app_is_not_reachable_through_my_app(owned, make_client):
    c, app_id = owned
    other = make_client()
    register_and_login(other, "other@example.com")
    oid = other.post("/apps", json={"name": "theirs", "image": IMAGE, "port": 8080}).json()["id"]
    theirs = other.post(f"/apps/{oid}/jobs", json=JOB).json()["id"]
    assert c.get(f"/apps/{app_id}/jobs/{theirs}").status_code == 404  # my app, their job id
    assert c.delete(f"/apps/{app_id}/jobs/{theirs}").status_code == 404
    assert other.get(f"/apps/{oid}/jobs/{theirs}").status_code == 200


def test_read_scope_key_cannot_create(owned):
    c, app_id = owned
    r = c.post("/api/keys", json={"name": "ro", "scope": "read"})
    assert r.status_code == 201, r.text
    from fastapi.testclient import TestClient
    key = r.json()["key"]
    k = TestClient(fastapi_app, headers={"Authorization": f"Bearer {key}"})
    assert k.get(f"/apps/{app_id}/jobs").status_code == 200
    assert k.post(f"/apps/{app_id}/jobs", json=JOB).status_code == 403


# --- manifest constraints ----------------------------------------------------------------------------------------------
def test_cronjob_manifest_is_as_constrained_as_the_app(owned, kube, db_session):
    c, app_id = owned
    c.post(f"/apps/{app_id}/jobs", json=JOB)
    m = _manifest(kube, app_id)
    spec = m["spec"]
    assert m["metadata"]["namespace"] == f"app-{app_id}"
    assert spec["concurrencyPolicy"] == "Forbid" and spec["timeZone"] == "UTC" and spec["suspend"] is False
    assert spec["startingDeadlineSeconds"] == config.JOB_STARTING_DEADLINE_SECONDS
    assert spec["successfulJobsHistoryLimit"] == config.JOB_HISTORY_SUCCESS
    assert spec["failedJobsHistoryLimit"] == config.JOB_HISTORY_FAILED
    js = spec["jobTemplate"]["spec"]
    assert js["activeDeadlineSeconds"] == config.JOB_DEADLINE_SECONDS and js["backoffLimit"] == config.JOB_BACKOFF_LIMIT
    assert js["ttlSecondsAfterFinished"] == config.JOB_TTL_SECONDS
    dep = next(x for x in kube.applied[f"app-{app_id}"] if x["kind"] == "Deployment")["spec"]["template"]["spec"]
    pod = js["template"]["spec"]
    assert pod["automountServiceAccountToken"] is False and pod["enableServiceLinks"] is False
    assert pod["restartPolicy"] == "Never" and pod["securityContext"] == dep["securityContext"]
    ct, dct = pod["containers"][0], dep["containers"][0]
    for key in ("image", "envFrom", "securityContext"):
        assert ct[key] == dct[key], key
    assert ct["resources"]["limits"] == dct["resources"]["limits"]  # limits are the app's
    assert ct["resources"]["requests"]["cpu"] == f"{config.JOB_POD_REQUEST_CPU_M}m"
    assert ct["resources"]["requests"]["memory"] == f"{config.JOB_POD_REQUEST_MEMORY_MI}Mi"
    assert pod["priorityClassName"] == config.JOB_PRIORITY_CLASS == "picopaas-job"
    assert ct["command"] == ["python", "task.py"] and "ports" not in ct and "readinessProbe" not in ct
    assert "volumes" not in pod
    labels = js["template"]["metadata"]["labels"]
    assert "app" not in labels  # the app's Service must not route to a job pod
    assert labels[k8s_manifests.JOB_POD_LABEL] == "cron"


def test_deployment_pod_spec_is_built_by_the_shared_builder():
    e = {"cpu_limit_m": 100, "cpu_request_m": 50, "mem_limit_mi": 128, "mem_request_mi": 64, "ephemeral_limit_mi": 300}
    d = k8s_manifests.deployment_manifest(5, "img@sha256:ab", 8080, env_checksum="c", resources=e, run_as_uid=1234)
    spec = d["spec"]["template"]["spec"]
    shared = k8s_manifests.app_pod_spec(5, "img@sha256:ab", e, run_as_uid=1234, container_extra=spec["containers"][0] and {
        k: v for k, v in spec["containers"][0].items() if k in ("ports", "env", "readinessProbe", "livenessProbe")})
    assert spec == shared
    assert spec["containers"][0]["securityContext"]["runAsUser"] == 1234


def test_job_pod_label_keeps_it_out_of_the_apps_pod_view():
    from app.providers.kube import _app_pods
    pods = [{"metadata": {"name": "a", "labels": {"app": "app-1"}}},
            {"metadata": {"name": "b", "labels": {k8s_manifests.JOB_POD_LABEL: "cron"}}}]
    assert [p["metadata"]["name"] for p in _app_pods(pods)] == ["a"]


def test_quota_has_headroom_for_one_job_pod():
    base = k8s_manifests.resource_quota_manifest(1)["spec"]["hard"]
    more = k8s_manifests.resource_quota_manifest(1, job_pod=True)["spec"]["hard"]
    assert int(more["pods"]) == int(base["pods"]) + 1
    assert int(more["limits.memory"][:-2]) == int(base["limits.memory"][:-2]) + config.DEFAULT_MEM_LIMIT_MI


def _quota_pods(kube, app_id):
    return int([m for m in kube.applied[f"app-{app_id}"] if m["kind"] == "ResourceQuota"][-1]["spec"]["hard"]["pods"])


def test_app_without_jobs_gets_no_job_pod_headroom(owned, kube):
    _, app_id = owned
    assert _quota_pods(kube, app_id) == int(k8s_manifests.resource_quota_manifest(app_id)["spec"]["hard"]["pods"])


def test_quota_gets_job_headroom_with_a_job_and_loses_it_after_the_last_one(owned, kube, db_session):
    c, app_id = owned
    base = _quota_pods(kube, app_id)
    jid = c.post(f"/apps/{app_id}/jobs", json=JOB).json()["id"]
    assert _quota_pods(kube, app_id) == base + 1  # raised in the request, before the CronJob exists
    _sweep(db_session, kube)
    assert _quota_pods(kube, app_id) == base + 1
    assert c.delete(f"/apps/{app_id}/jobs/{jid}").status_code == 204
    _sweep(db_session, kube)
    assert _quota_pods(kube, app_id) == base


def test_a_disabled_job_needs_no_headroom(owned, kube, db_session):
    c, app_id = owned
    base = _quota_pods(kube, app_id)
    c.post(f"/apps/{app_id}/jobs", json={**JOB, "enabled": False})
    _sweep(db_session, kube)
    assert _quota_pods(kube, app_id) == base


def test_quota_is_raised_before_the_cronjob_is_applied(owned, kube):
    c, app_id = owned
    order = []
    real = kube.apply
    kube.apply = lambda ms: (order.extend(m["kind"] for m in ms), real(ms))[1]
    c.post(f"/apps/{app_id}/jobs", json=JOB)
    assert order.index("ResourceQuota") < order.index("CronJob")


def test_non_ascii_digits_in_a_schedule_are_refused_by_the_api(owned):
    c, app_id = owned
    assert c.post(f"/apps/{app_id}/jobs", json={**JOB, "schedule": "\uff10 \u0663 * * *"}).status_code == 422


def test_a_bad_stored_schedule_does_not_fail_the_apps_job_sync(owned, kube, db_session):
    c, app_id = owned
    c.post(f"/apps/{app_id}/jobs", json=JOB)
    good = c.post(f"/apps/{app_id}/jobs", json={**JOB, "name": "second"}).json()["id"]
    bad = db_session.query(models.AppJob).filter(models.AppJob.id != good).one()
    bad.schedule = "\uff10 \u0663 * * *"
    db_session.commit()
    jobs.sync_app(db_session, _row(db_session, app_id), kube)
    assert [c["name"] for c in _cronjobs(kube, app_id)] == [k8s_manifests.cronjob_name(good)]


# --- reconciler -----------------------------------------------------------------------------------------------------------
def test_reconciler_is_idempotent_and_repairs_a_missing_cronjob(owned, kube, db_session):
    c, app_id = owned
    c.post(f"/apps/{app_id}/jobs", json=JOB)
    n = len(kube.applied[f"app-{app_id}"])
    jobs.sync_app(db_session, _row(db_session, app_id), kube)
    jobs.sync_app(db_session, _row(db_session, app_id), kube)
    assert len(kube.applied[f"app-{app_id}"]) == n  # unchanged hash: nothing re-applied
    kube.applied[f"app-{app_id}"] = [m for m in kube.applied[f"app-{app_id}"] if m["kind"] != "CronJob"]  # cluster lost it
    _sweep(db_session, kube)
    assert len(_cronjobs(kube, app_id)) == 1


def test_reconciler_removes_orphan_cronjobs_and_finishes_a_pending_delete(owned, kube, db_session):
    c, app_id = owned
    jid = c.post(f"/apps/{app_id}/jobs", json=JOB).json()["id"]
    row = db_session.get(models.AppJob, jid)
    row.pending_delete = True
    db_session.commit()
    _sweep(db_session, kube)
    db_session.expire_all()
    assert db_session.query(models.AppJob).count() == 0 and _cronjobs(kube, app_id) == []
    assert (f"app-{app_id}", f"pp-cron-{jid}") in kube.cronjobs_deleted


def test_image_change_rolls_into_the_cronjob(owned, kube, db_session):
    c, app_id = owned
    c.post(f"/apps/{app_id}/jobs", json=JOB)
    first = _manifest(kube, app_id)["spec"]["jobTemplate"]["spec"]["template"]["spec"]["containers"][0]["image"]
    row = _row(db_session, app_id)
    row.image_digest = "sha256:" + "ab" * 32
    db_session.commit()
    _sweep(db_session, kube)
    second = _manifest(kube, app_id)["spec"]["jobTemplate"]["spec"]["template"]["spec"]["containers"][0]["image"]
    assert first != second and second.endswith("sha256:" + "ab" * 32)


def test_sleeping_and_suspended_apps_suspend_their_cronjobs(owned, kube, db_session):
    c, app_id = owned
    c.post(f"/apps/{app_id}/jobs", json=JOB)
    assert c.post(f"/apps/{app_id}/sleep").status_code == 200
    _reconcile_state(db_session, kube, app_id)
    assert _manifest(kube, app_id)["spec"]["suspend"] is True
    assert c.get(f"/apps/{app_id}/jobs").json()[0]["state"] == "paused"
    assert c.post(f"/apps/{app_id}/wake").status_code == 200
    _reconcile_state(db_session, kube, app_id)
    assert _manifest(kube, app_id)["spec"]["suspend"] is False


def _reconcile_state(db_session, kube, app_id):
    kube.forced_status[f"app-{app_id}"] = "running"
    _sweep(db_session, kube)
    reconcile_app(db_session, _row(db_session, app_id), kube=kube, mysql_admin_factory=lambda s: FakeMySQLAdmin(),
                  object_store=FakeObjectStore(), settings={"mysql_cidr": "10.1.0.0/16"})
    _sweep(db_session, kube)


def test_suspended_app_suspends_cronjobs_and_refuses_changes(owned, kube, db_session):
    c, app_id = owned
    jid = c.post(f"/apps/{app_id}/jobs", json=JOB).json()["id"]
    from app import projects
    row = _row(db_session, app_id)
    projects.suspend_app_row(row, "admin", None, "test")
    db_session.commit()
    _sweep(db_session, kube)
    assert _manifest(kube, app_id)["spec"]["suspend"] is True
    assert c.post(f"/apps/{app_id}/jobs", json={**JOB, "name": "x"}).status_code == 409
    assert c.patch(f"/apps/{app_id}/jobs/{jid}", json={"enabled": True}).status_code == 409
    assert c.delete(f"/apps/{app_id}/jobs/{jid}").status_code == 409


def test_deleting_the_app_leaves_nothing_to_sync(owned, kube, db_session):
    c, app_id = owned
    c.post(f"/apps/{app_id}/jobs", json=JOB)
    assert c.delete(f"/apps/{app_id}").status_code in (200, 204)
    _sweep(db_session, kube)
    assert f"app-{app_id}" in kube.deleted


# --- history and logs --------------------------------------------------------------------------------------------------
def test_history_and_logs_come_from_job_status_and_are_redacted(owned, kube, db_session):
    c, app_id = owned
    jid = c.post(f"/apps/{app_id}/jobs", json=JOB).json()["id"]
    ns = f"app-{app_id}"
    now = dt.datetime.now(dt.timezone.utc)
    kube.cron_firings[(ns, f"pp-cron-{jid}-1")] = {"ref_id": jid, "created_at": now - dt.timedelta(minutes=30), "phase": "succeeded",
                                                   "started_at": now - dt.timedelta(minutes=30), "finished_at": now - dt.timedelta(minutes=29)}
    kube.cron_firings[(ns, f"pp-cron-{jid}-2")] = {"ref_id": jid, "created_at": now - dt.timedelta(minutes=15), "phase": "failed",
                                                   "reason": "DeadlineExceeded"}
    kube.job_lines[(ns, f"pp-cron-{jid}-2")] = ["starting", "Authorization: Bearer abcdefghijklmnop", "done"]
    body = c.get(f"/apps/{app_id}/jobs/{jid}").json()
    assert [r["status"] for r in body["runs"]] == ["failed", "succeeded"]
    assert body["last_run"]["reason"] == "DeadlineExceeded"
    logs = c.get(f"/apps/{app_id}/jobs/{jid}/logs").json()
    assert logs["lines"][0] == "starting" and "abcdefghijklmnop" not in " ".join(logs["lines"])
    assert c.get(f"/apps/{app_id}/jobs/{jid}/logs?tail=0").status_code == 422


def test_job_summary_reads_a_job_status():
    from app.providers.kube import _job_summary
    def job(status):
        return {"metadata": {"name": "pp-run-4", "labels": {"picopaas.io/job": "run", "picopaas.io/job-id": "4"},
                             "creationTimestamp": "2026-01-01T00:00:00Z"}, "status": status}
    assert _job_summary(job({"active": 1}))["phase"] == "running"
    assert _job_summary(job({}))["phase"] == "pending"
    assert _job_summary(job({"succeeded": 1, "conditions": [{"type": "Complete", "status": "True"}]}))["phase"] == "succeeded"
    failed = _job_summary(job({"conditions": [{"type": "Failed", "status": "True", "reason": "DeadlineExceeded",
                                                "lastTransitionTime": "2026-01-01T00:10:00Z"}]}))
    assert failed["phase"] == "failed" and failed["reason"] == "DeadlineExceeded" and failed["ref_id"] == 4 and failed["kind"] == "run"


# --- capacity mitigations -------------------------------------------------------------------------------------------------
def test_job_pod_requests_never_exceed_limits():
    e = {"cpu_limit_m": 10, "cpu_request_m": 5, "mem_limit_mi": 32, "mem_request_mi": 16, "ephemeral_limit_mi": 300}
    t = k8s_manifests.job_pod_template(1, "img@sha256:ab", e, ["x"], "cron", 1, port=8080)
    r = t["spec"]["containers"][0]["resources"]["requests"]
    assert r["cpu"] == "10m" and r["memory"] == "32Mi"


def test_job_pod_requests_fit_in_the_quota_headroom():
    e = {"cpu_limit_m": 250, "cpu_request_m": 100, "mem_limit_mi": 384, "mem_request_mi": 128, "ephemeral_limit_mi": 300}
    base = k8s_manifests.resource_quota_manifest(1, e)["spec"]["hard"]
    more = k8s_manifests.resource_quota_manifest(1, e, job_pod=True)["spec"]["hard"]
    # the quota counts requests too: the headroom is a whole app-sized pod, so a 25m/64Mi request pod is well inside it
    assert int(more["requests.cpu"][:-1]) - int(base["requests.cpu"][:-1]) >= config.JOB_POD_REQUEST_CPU_M
    assert int(more["requests.memory"][:-2]) - int(base["requests.memory"][:-2]) >= config.JOB_POD_REQUEST_MEMORY_MI
    assert int(more["limits.memory"][:-2]) - int(base["limits.memory"][:-2]) >= e["mem_limit_mi"]


def test_jitter_shifts_minute_zero_deterministically_and_keeps_others():
    a = cronspec.effective("0 * * * *", 7)
    assert a == cronspec.effective("0 * * * *", 7)  # deterministic
    assert 0 <= int(a.split()[0]) < config.JOBS_JITTER_MINUTES and a.split()[1:] == ["*"] * 4
    daily = cronspec.effective("0 3 * * *", 7)
    assert daily.split()[0] == a.split()[0] and daily.split()[1:] == ["3", "*", "*", "*"]
    assert cronspec.effective("30 3 * * *", 7) == "30 3 * * *"
    assert cronspec.effective("*/15 * * * *", 7) in ("*/15 * * * *", f"{int(a.split()[0]) % 15}-59/15 * * * *")
    offsets = {cronspec.effective("0 * * * *", i).split()[0] for i in range(1, 60)}
    assert len(offsets) > 3  # apps are spread over several minutes
    cronspec.parse(cronspec.effective("*/15 * * * *", 4))  # still valid cron


def test_jitter_can_be_turned_off(monkeypatch):
    monkeypatch.setattr(config, "JOBS_JITTER_MINUTES", 1)
    assert cronspec.effective("0 * * * *", 7) == "0 * * * *"


def test_cronjob_renders_effective_schedule_but_stores_the_original(owned, kube, db_session):
    c, app_id = owned
    r = c.post(f"/apps/{app_id}/jobs", json={**JOB, "schedule": "0 3 * * *"})
    assert r.status_code == 201, r.text
    eff = cronspec.effective("0 3 * * *", app_id)
    assert r.json()["schedule"] == "0 3 * * *" and r.json()["effective_schedule"] == eff
    assert db_session.query(models.AppJob).one().schedule == "0 3 * * *"
    assert _cronjobs(kube, app_id) and _manifest(kube, app_id)["spec"]["schedule"] == eff
    assert _manifest(kube, app_id)["spec"]["startingDeadlineSeconds"] == 600 == config.JOB_STARTING_DEADLINE_SECONDS
    assert c.get(f"/apps/{app_id}/jobs").json()[0]["effective_schedule"] == eff


def test_jitter_leaves_steps_that_do_not_divide_60_alone():
    # K236: shifting */7 would shrink the gap across the hour wrap below the validated interval.
    from app import cronspec
    for app_id in range(40):
        assert cronspec.effective("*/7 * * * *", app_id) == "*/7 * * * *"
        eff = cronspec.effective("*/15 * * * *", app_id).split()[0]
        assert eff == "*/15" or eff.endswith("-59/15")
