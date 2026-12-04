"""Admin suspension edge cases (legacy apps, user vs project suspension ownership) and large audit exports."""
import csv
import io

import pytest

from app import models
from tests.test_suspensions import _app, _db, _personal, _row, _suspend, _uid, team  # noqa: F401 (team is a fixture)


def test_patching_a_personal_project_limit_is_refused(team):
    pp = _personal(team.b)
    r = team.admin.patch(f"/admin/projects/{pp}", json={"app_limit": 2})
    assert r.status_code == 409 and "personal project follows its owner's app limit" in r.json()["detail"]
    assert _db().get(models.Project, pp).app_limit is None


def test_a_user_suspended_personal_project_cannot_be_unsuspended_on_its_own(team):
    bid = _uid("b@example.com")
    pp = _personal(team.b)
    mine = _app(team.b, pp, "mine")
    team.admin.post(f"/admin/users/{bid}/suspend", json={"reason": "spam"})
    r = team.admin.post(f"/admin/projects/{pp}/unsuspend")
    assert r.status_code == 409 and "Unsuspend the user instead" in r.json()["detail"]
    assert _row(mine).status == "suspended"  # still off


def test_legacy_apps_without_a_project_follow_the_owner_suspension_but_keep_individual_ones(team):
    bid = _uid("b@example.com")
    pp = _personal(team.b)
    db = _db()
    db.get(models.User, bid).app_limit = 5
    db.commit()
    legacy = _app(team.b, pp, "legacy")
    solo = _app(team.b, pp, "solo")
    for aid in (legacy, solo):
        db.get(models.App, aid).project_id = None  # pre-projects rows: owner_id only
    db.commit()
    assert team.admin.post(f"/admin/apps/{solo}/suspend", json={"reason": "runaway CPU"}).status_code == 200
    assert team.admin.post(f"/admin/users/{bid}/suspend", json={"reason": "spam"}).status_code == 200
    assert (_row(legacy).status, _row(legacy).suspended_via) == ("suspended", "user")
    assert _row(solo).suspended_reason == "runaway CPU"  # not re-tagged with the user's reason
    assert team.admin.post(f"/admin/users/{bid}/unsuspend").status_code == 200
    assert _row(legacy).status == "pending"
    assert _row(solo).status == "suspended"  # the admin's own suspension of that app survives the user's round trip


@pytest.mark.parametrize("n", [450])
def test_audit_csv_export_streams_every_row_intact_across_chunk_boundaries(team, n):
    db = _db()
    for i in range(n):
        db.add(models.AuditLog(actor_email="a@example.com", action="qa.bulk", detail=f"=row{i}"))
    db.commit()
    r = team.admin.get("/admin/audit/export")
    rows = list(csv.reader(io.StringIO(r.text)))
    bulk = [x for x in rows[1:] if x[3] == "qa.bulk"]
    assert len(bulk) == n
    assert all(x[6].startswith("'=row") for x in bulk)  # formula injection neutralised on every row, not just the first chunk
    ids = [int(x[0]) for x in rows[1:]]
    assert ids == sorted(ids, reverse=True) and len(set(ids)) == len(ids)  # newest first, no duplicates or gaps in order
