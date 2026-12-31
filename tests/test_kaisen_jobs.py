"""Builds declare scheduled jobs in kaisen.json; a deploy syncs only the Kaisen-owned AppJob rows."""
import json

import pytest

from app import config, jobs as app_jobs, models
from app.kaisen import llm
from app.kaisen.models import KaisenFile
from tests.kaisen_helpers import db
from tests.test_kaisen_api import _deploy, _new_build, fakes, team  # noqa: F401 (fixtures)

CLEAN = {"name": "cleanup", "schedule": "0 3 * * *", "command": ["python", "jobs/cleanup.py"]}
DIGEST = {"name": "digest", "schedule": "*/15 * * * *", "command": ["python", "jobs/digest.py"]}


def _files(jobs):
    return {"kaisen.json": json.dumps({"runtime": "python", "start": "python app.py", "jobs": jobs}),
            "app.py": "print('x')\n"}


def _set_manifest(bid, jobs):
    s = db()
    row = s.query(KaisenFile).filter_by(build_id=bid, path="kaisen.json").one()
    row.content = _files(jobs)["kaisen.json"]
    s.commit()


def _rows(app_id):
    s = db()
    s.expire_all()
    return {j.name: j for j in s.query(models.AppJob).filter_by(app_id=app_id)}


def _deployed(a, bid):
    r = _deploy(a, bid)
    assert r.status_code == 200, r.text
    return r.json()["app"]["id"]


def test_deploy_creates_declared_jobs_owned_by_kaisen(team):
    _, a, _, _, pid = team
    bid = _new_build(a, pid, files=_files([CLEAN, DIGEST]))
    app_id = _deployed(a, bid)
    rows = _rows(app_id)
    assert set(rows) == {"cleanup", "digest"}
    assert all(r.source == "kaisen" and r.enabled and not r.pending_delete for r in rows.values())
    assert rows["cleanup"].schedule == "0 3 * * *" and rows["cleanup"].command == ["python", "jobs/cleanup.py"]


def test_redeploy_updates_and_removes_only_kaisen_jobs_and_keeps_user_jobs(team):
    _, a, _, _, pid = team
    bid = _new_build(a, pid, files=_files([CLEAN]))
    app_id = _deployed(a, bid)
    mine = a.post(f"/apps/{app_id}/jobs", json={"name": "mine", "schedule": "0 5 * * *", "command": ["echo", "hi"]})
    assert mine.status_code == 201, mine.text
    _set_manifest(bid, [{**CLEAN, "schedule": "30 4 * * *"}, DIGEST])
    _deployed(a, bid)
    rows = _rows(app_id)
    assert rows["cleanup"].schedule == "30 4 * * *" and rows["digest"].source == "kaisen"
    assert rows["mine"].source == "user" and rows["mine"].command == ["echo", "hi"] and not rows["mine"].pending_delete
    _set_manifest(bid, [])
    _deployed(a, bid)
    rows = _rows(app_id)
    assert rows["cleanup"].pending_delete and rows["digest"].pending_delete  # the reconciler removes the CronJobs
    assert not rows["mine"].pending_delete


def test_redeclaring_a_job_pending_delete_revives_it(team):
    _, a, _, _, pid = team
    bid = _new_build(a, pid, files=_files([CLEAN]))
    app_id = _deployed(a, bid)
    _set_manifest(bid, [])
    _deployed(a, bid)
    assert _rows(app_id)["cleanup"].pending_delete
    _set_manifest(bid, [CLEAN])
    _deployed(a, bid)
    assert not _rows(app_id)["cleanup"].pending_delete


def test_declared_job_clashing_with_a_user_job_is_refused_and_leaves_it_alone(team):
    _, a, _, _, pid = team
    bid = _new_build(a, pid, files=_files([]))
    app_id = _deployed(a, bid)
    assert a.post(f"/apps/{app_id}/jobs", json={"name": "cleanup", "schedule": "0 5 * * *", "command": ["echo"]}).status_code == 201
    _set_manifest(bid, [CLEAN])
    r = _deploy(a, bid)
    assert r.status_code >= 400 and "that you created" in r.text
    assert _rows(app_id)["cleanup"].source == "user" and _rows(app_id)["cleanup"].command == ["echo"]


def test_user_jobs_count_toward_the_per_app_cap(team):
    _, a, _, _, pid = team
    bid = _new_build(a, pid, files=_files([]))
    app_id = _deployed(a, bid)
    for i in range(config.JOBS_MAX_PER_APP):
        assert a.post(f"/apps/{app_id}/jobs", json={"name": f"u{i}", "schedule": "0 5 * * *", "command": ["echo"]}).status_code == 201
    _set_manifest(bid, [CLEAN])
    r = _deploy(a, bid)
    assert r.status_code >= 400 and str(config.JOBS_MAX_PER_APP) in r.text
    assert "cleanup" not in _rows(app_id)


@pytest.mark.parametrize("jobs, needle", [
    ("nope", "must be a list"),
    ([{**CLEAN, "schedule": "* * * * *"}], "minutes"),  # more often than JOB_MIN_INTERVAL_MINUTES
    ([{**CLEAN, "schedule": "not cron"}], "cleanup"),
    ([{**CLEAN, "command": "python x.py"}], "command"),
    ([{**CLEAN, "command": []}], "command"),
    ([{**CLEAN, "name": "Bad_Name"}], "name"),
    ([CLEAN, CLEAN], "twice"),
    ([{**CLEAN, "extra": 1}], "Each job must look like"),
    ([{**CLEAN, "name": f"j{i}"} for i in range(config.JOBS_MAX_PER_APP + 1)], "at most"),
])
def test_invalid_declarations_refuse_the_deploy_and_create_nothing(team, jobs, needle):
    _, a, _, _, pid = team
    bid = _new_build(a, pid, files=_files(jobs))
    r = _deploy(a, bid)
    assert r.status_code >= 400 and needle in r.text and "kaisen.json" in r.text
    assert db().query(models.AppJob).count() == 0


def test_a_member_cannot_reach_another_projects_jobs_through_deploy(team):
    _, a, _, c, pid = team
    bid = _new_build(a, pid, files=_files([CLEAN]))
    assert _deploy(c, bid).status_code in (403, 404)
    assert db().query(models.AppJob).count() == 0


def test_validate_declared_reuses_the_api_rules():
    assert app_jobs.validate_declared(None) == [] and app_jobs.validate_declared([]) == []
    with pytest.raises(app_jobs.JobInputError):
        app_jobs.validate_declared([{**CLEAN, "command": ["a\x00b"]}])


def test_builder_prompt_explains_jobs_email_cms_search_i18n_and_websockets():
    t = llm.build_system()
    assert '"jobs"' in t and "{{" not in t
    assert str(config.JOBS_MAX_PER_APP) in t and str(config.JOB_MIN_INTERVAL_MINUTES) in t
    for needle in ("EMAIL_API_KEY", "EMAIL_FROM", "Resend", "Postmark", "SMTP", "ask_human"):
        assert needle in t
    for needle in ("fd.admin.register", "LIKE", "Accept-Language", "WebSocket"):
        assert needle in t
    assert "background workers or cron" not in t


def test_jobs_are_a_known_key_of_the_manifest():
    from app.kaisen import checks
    assert checks.check("kaisen.json", _files([{"name": "a", "schedule": "0 3 * * *", "command": ["true"]}])["kaisen.json"]) == ""
