"""K188: stops made with an admin API key raise a security alert, are capped per key per hour, and never reach
projects or apps a platform admin owns or co-owns. Real register/login flow, no auth mocks."""

from app import models
from tests.test_kill_switch import REASON, _app, _audit, _db, _key, _personal, _row, _user, _uid, keyed, w  # noqa: F401

SETTING = "admin_key_stop_actions_per_hour"


def _set(w, value):
    r = w.admin.put("/admin/settings", json={"settings": {SETTING: value}})
    assert r.status_code == 200, r.text


def _alerts():
    return _db().query(models.SecurityAlert).filter_by(kind="admin_key_stop").all()


def test_key_stop_raises_a_security_alert_and_audit_records_the_key(keyed):
    w = keyed
    assert w.anon.post(f"/admin/projects/{w.pid}/suspend", json={"reason": REASON}, headers=w.full).status_code == 200
    rows = _alerts()
    assert len(rows) == 1 and rows[0].severity == "high" and rows[0].subject_type == "api_key"
    assert _audit("project.suspend")[0].detail.startswith(f"via=api_key key={rows[0].subject_id} ")
    assert any(a["kind"] == "admin_key_stop" for a in w.admin.get("/admin/security-alerts").json())


def test_web_stop_raises_no_alert_and_is_not_capped(keyed):
    w = keyed
    _set(w, 0)
    assert w.admin.post(f"/admin/projects/{w.pid}/suspend", json={"reason": REASON}).status_code == 200
    assert _alerts() == []


def test_hourly_cap_returns_429_then_counts_per_key(keyed):
    w = keyed
    _set(w, 1)
    _, other = _key(w.admin, "full")
    assert w.anon.post(f"/admin/apps/{w.personal_app}/suspend", json={}, headers=w.full).status_code == 200
    r = w.anon.post(f"/admin/apps/{w.team_app}/suspend", json={}, headers=w.full)
    assert r.status_code == 429 and "limit is 1" in r.json()["detail"]
    assert _row(models.App, w.team_app).status != "suspended"
    assert w.anon.post(f"/admin/apps/{w.team_app}/suspend", json={}, headers=other).status_code == 200  # its own budget
    assert w.admin.post(f"/admin/apps/{w.personal_app}/unsuspend").status_code == 200  # web restore is unaffected
    assert w.admin.post(f"/admin/apps/{w.personal_app}/suspend", json={}).status_code == 200  # web stop isn't capped


def test_cap_zero_turns_key_stops_off(keyed):
    w = keyed
    _set(w, 0)
    r = w.anon.post(f"/admin/users/{w.bid}/suspend", json={"reason": REASON}, headers=w.full)
    assert r.status_code == 429 and "turned off" in r.json()["detail"]
    assert _row(models.User, w.bid).status == "active"
    assert _alerts()  # the attempt is still reported


def test_setting_validates_and_is_admin_only(keyed):
    w = keyed
    assert w.admin.put("/admin/settings", json={"settings": {SETTING: -1}}).status_code == 422
    assert w.a.put("/admin/settings", json={"settings": {SETTING: 5}}).status_code == 403
    assert w.admin.put("/admin/settings", json={"settings": {SETTING: 5}}).status_code == 200


def _admin_co_owned_project(w):
    """A team project owned by a, with the platform admin as a second owner."""
    pid = w.a.post("/projects", json={"name": "Shared with admin"}).json()["id"]
    inv = w.a.post(f"/projects/{pid}/invites", json={"role": "owner", "email": "admin@example.com"}).json()
    assert w.admin.post(f"/invites/{inv['token']}/accept").status_code == 200
    return pid


def test_key_cannot_suspend_a_project_co_owned_by_an_admin(keyed):
    w = keyed
    pid = _admin_co_owned_project(w)
    r = w.anon.post(f"/admin/projects/{pid}/suspend", json={"reason": REASON}, headers=w.full)
    assert r.status_code == 409 and "platform admin" in r.json()["detail"]
    assert _row(models.Project, pid).status != "suspended"
    assert w.admin.post(f"/admin/projects/{pid}/suspend", json={"reason": REASON}).status_code == 200  # web login can


def test_key_cannot_suspend_an_app_in_a_project_co_owned_by_an_admin(keyed):
    w = keyed
    pid = _admin_co_owned_project(w)
    aid = _app(w.a, pid, "shared")
    r = w.anon.post(f"/admin/apps/{aid}/suspend", json={}, headers=w.full)
    assert r.status_code == 409
    assert _row(models.App, aid).status != "suspended"
    assert w.admin.post(f"/admin/apps/{aid}/suspend", json={}).status_code == 200


def test_suspend_all_with_a_key_skips_admin_co_owned_projects_and_reports_them(keyed):
    w = keyed
    pid = _admin_co_owned_project(w)
    shared_app = _app(w.a, pid, "shared")
    dry = w.anon.post(f"/admin/users/{w.aid}/suspend-all?dry_run=true", headers=w.full)
    assert dry.status_code == 200
    body = dry.json()
    assert [p["id"] for p in body["skipped_projects"]] == [pid]
    assert pid not in [p["id"] for p in body["projects"]] and shared_app not in [a["id"] for a in body["apps"]]
    assert w.pid in [p["id"] for p in body["projects"]]
    real = w.anon.post(f"/admin/users/{w.aid}/suspend-all", json={"reason": REASON}, headers=w.full)
    assert real.status_code == 200 and [p["id"] for p in real.json()["skipped_projects"]] == [pid]
    assert _row(models.Project, pid).status != "suspended" and _row(models.App, shared_app).status != "suspended"
    assert _row(models.Project, w.pid).status == "suspended"


def test_suspend_all_on_the_web_does_not_skip_admin_co_owned_projects(keyed):
    w = keyed
    pid = _admin_co_owned_project(w)
    r = w.admin.post(f"/admin/users/{w.aid}/suspend-all", json={"reason": REASON})
    assert r.status_code == 200 and r.json()["skipped_projects"] == []
    assert _row(models.Project, pid).status == "suspended"


def test_key_stop_routes_stay_401_anonymous_and_403_for_normal_users(keyed):
    w = keyed
    for path in (f"/admin/projects/{w.pid}/suspend", f"/admin/apps/{w.personal_app}/suspend"):
        assert w.anon.post(path, json={"reason": REASON}).status_code == 401
        assert w.b.post(path, json={"reason": REASON}).status_code == 403
