"""Kill switch (docs/design/suspensions.md): reversible API key disable, suspend/restore everything a user owns, stop
actions with a full-scope admin API key but restores web-login only. Real register/login flow, no auth mocks."""
import pytest

from app import models
from app.db import get_db
from app.main import app as fastapi_app
from tests.conftest import register_and_login

REASON = "Leaked key found in a public repo"
_APP = {"name": "demo", "image": "nginx:1", "port": 8080}
DISABLED_MSG = "This API key was disabled by a platform admin."


def _db():
    s = next(fastapi_app.dependency_overrides[get_db]())
    s.expire_all()
    return s


def _user(make_client, email):
    c = make_client()
    register_and_login(c, email)
    return c


def _uid(email):
    return _db().query(models.User).filter_by(email=email).one().id


def _audit(action):
    return _db().query(models.AuditLog).filter_by(action=action).all()


def _key(c, scope="full"):
    r = c.post("/api/keys", json={"name": "k", "scope": scope})
    assert r.status_code == 201, r.text
    return r.json()["id"], {"Authorization": f"Bearer {r.json()['key']}"}


def _row(model, pk):
    return _db().get(model, pk)


def _app(c, pid, name):
    r = c.post("/apps", json={**_APP, "name": name, "project_id": pid})
    assert r.status_code == 201, r.text
    return r.json()["id"]


def _personal(c):
    return next(p["id"] for p in c.get("/projects").json() if p["is_personal"])


@pytest.fixture()
def w(make_client):
    """admin (first user), owner a, member b; a has a personal app and a team project 'Team' (b is a member) with an app."""
    class W:
        pass
    x = W()
    x.make = make_client
    x.admin = _user(make_client, "admin@example.com")
    x.a = _user(make_client, "a@example.com")
    x.b = _user(make_client, "b@example.com")
    x.aid, x.bid = _uid("a@example.com"), _uid("b@example.com")
    x.pid = x.a.post("/projects", json={"name": "Team"}).json()["id"]
    inv = x.a.post(f"/projects/{x.pid}/invites", json={"role": "member"}).json()
    assert x.b.post(f"/invites/{inv['token']}/accept").status_code == 200
    x.team_app = _app(x.a, x.pid, "teamapp")
    x.personal_app = _app(x.a, _personal(x.a), "mine")
    return x


# ---- key disable / enable ---------------------------------------------------------------------------

def test_disabled_key_is_401_on_a_normal_route_and_a_kaisen_route_then_enable_restores(w):
    kid, h = _key(w.a)
    anon = w.make()
    assert anon.get("/apps", headers=h).status_code == 200
    r = w.admin.post(f"/admin/users/{w.aid}/api-keys/{kid}/disable", json={"reason": REASON})
    assert r.status_code == 200, r.text
    assert r.json()["disabled_at"] and r.json()["disabled_reason"] == REASON
    assert _row(models.ApiKey, kid).disabled_via == "admin"
    for path in ("/apps", "/kaisen/builds", "/auth/me"):
        got = anon.get(path, headers=h)
        assert got.status_code == 401 and got.json()["detail"] == DISABLED_MSG, path
    assert _row(models.ApiKey, kid).revoked_at is None
    assert w.admin.post(f"/admin/users/{w.aid}/api-keys/{kid}/enable").status_code == 200
    assert _row(models.ApiKey, kid).disabled_at is None
    assert anon.get("/apps", headers=h).status_code == 200
    assert anon.get("/kaisen/builds", headers=h).status_code != 401
    assert [a.detail.split()[0] for a in _audit("apikey.disable")] == ["via=session"]
    assert _audit("apikey.enable")[0].actor_email == "admin@example.com"


def test_owner_key_list_shows_disabled_state_and_reason(w):
    kid, _ = _key(w.a)
    w.admin.post(f"/admin/users/{w.aid}/api-keys/{kid}/disable", json={"reason": REASON})
    row = next(k for k in w.a.get("/api/keys").json() if k["id"] == kid)
    assert row["disabled_at"] and row["disabled_reason"] == REASON
    admin_row = next(k for k in w.admin.get(f"/admin/users/{w.aid}/api-keys").json() if k["id"] == kid)
    assert admin_row["disabled_at"]


def test_disable_key_validation_and_conflicts(w):
    kid, _ = _key(w.a)
    base = f"/admin/users/{w.aid}/api-keys/{kid}"
    assert w.admin.post(f"{base}/disable", json={}).status_code == 422
    assert w.admin.post(f"{base}/disable", json={"reason": ""}).status_code == 422
    assert w.admin.post(f"{base}/enable").status_code == 409  # not disabled
    assert w.admin.post(f"{base}/disable", json={"reason": REASON}).status_code == 200
    assert w.admin.post(f"{base}/disable", json={"reason": REASON}).status_code == 409
    assert w.admin.post(f"/admin/users/{w.aid}/api-keys/99999/disable", json={"reason": REASON}).status_code == 404
    assert w.admin.post(f"/admin/users/99999/api-keys/{kid}/disable", json={"reason": REASON}).status_code == 404


def test_key_routes_anonymous_401_and_non_admin_403(w):
    kid, _ = _key(w.a)
    for path, body in ((f"/admin/users/{w.aid}/api-keys/{kid}/disable", {"reason": REASON}),
                       (f"/admin/users/{w.aid}/api-keys/{kid}/enable", None),
                       (f"/admin/users/{w.aid}/suspend-all", {"reason": REASON}),
                       (f"/admin/users/{w.aid}/restore-all", None)):
        assert w.make().post(path, json=body).status_code == 401, path
        assert w.b.post(path, json=body).status_code == 403, path
        assert w.a.post(path, json=body).status_code == 403, path
    assert _row(models.ApiKey, kid).disabled_at is None


def test_admin_cannot_disable_their_own_key_even_on_web(w):
    kid, _ = _key(w.admin)
    adm = _uid("admin@example.com")
    r = w.admin.post(f"/admin/users/{adm}/api-keys/{kid}/disable", json={"reason": REASON})
    assert r.status_code == 403 and _row(models.ApiKey, kid).disabled_at is None


def test_dry_run_needs_no_reason_but_the_real_call_does(w):
    for body in ({}, None):
        r = w.admin.post(f"/admin/users/{w.aid}/suspend-all?dry_run=true", **({"json": body} if body is not None else {}))
        assert r.status_code == 200 and r.json()["dry_run"] is True, r.text
    assert _row(models.User, w.aid).status == "active"
    for body in ({}, {"reason": "  "}):
        assert w.admin.post(f"/admin/users/{w.aid}/suspend-all", json=body).status_code == 422
    assert w.admin.post(f"/admin/users/{w.aid}/suspend-all").status_code == 422
    assert _row(models.User, w.aid).status == "active"


def test_suspensions_flags_users_stopped_by_suspend_all(w):
    _key(w.a)
    b_uid = _uid("b@example.com")
    assert w.admin.post(f"/admin/users/{b_uid}/suspend", json={"reason": REASON}).status_code == 200
    assert w.admin.post(f"/admin/users/{w.aid}/suspend-all", json={"reason": REASON}).status_code == 200
    users = {r["id"]: r for r in w.admin.get("/admin/suspensions").json() if r["type"] == "user"}
    assert users[w.aid]["suspend_all"] is True and users[b_uid]["suspend_all"] is False
    assert w.admin.post(f"/admin/users/{w.aid}/restore-all").status_code == 200


def test_disabled_key_shows_in_suspensions_list(w):
    kid, _ = _key(w.a)
    w.admin.post(f"/admin/users/{w.aid}/api-keys/{kid}/disable", json={"reason": REASON})
    rows = [r for r in w.admin.get("/admin/suspensions").json() if r["type"] == "api_key"]
    assert len(rows) == 1
    assert rows[0]["id"] == kid and rows[0]["owner_email"] == "a@example.com" and rows[0]["reason"] == REASON
    assert rows[0]["suspended_by_email"] == "admin@example.com" and rows[0]["user_id"] == w.aid and rows[0]["via"] == "admin"
    w.admin.post(f"/admin/users/{w.aid}/api-keys/{kid}/enable")
    assert [r for r in w.admin.get("/admin/suspensions").json() if r["type"] == "api_key"] == []


# ---- suspend-all / restore-all ----------------------------------------------------------------------

def test_dry_run_changes_nothing_and_lists_team_project_with_member_count(w):
    kid, _ = _key(w.a)
    r = w.admin.post(f"/admin/users/{w.aid}/suspend-all?dry_run=true", json={"reason": REASON})
    assert r.status_code == 200, r.text
    body = r.json()
    assert body["dry_run"] is True
    team = next(p for p in body["projects"] if p["id"] == w.pid)
    assert team["member_count"] == 2 and team["app_count"] == 1 and team["is_personal"] is False
    assert {a["id"] for a in body["apps"]} == {w.team_app, w.personal_app}
    assert [k["id"] for k in body["keys"]] == [kid]
    assert body["projects_suspended"] == 2 and body["apps_stopped"] == 2 and body["keys_disabled"] == 1
    assert _row(models.User, w.aid).status == "active"
    assert _row(models.Project, w.pid).status == "active"
    assert _row(models.ApiKey, kid).disabled_at is None
    assert _audit("user.suspend_all") == []


def test_suspend_all_stops_user_projects_apps_and_keys(w):
    kid, h = _key(w.a)
    r = w.admin.post(f"/admin/users/{w.aid}/suspend-all", json={"reason": REASON})
    assert r.status_code == 200, r.text
    body = r.json()
    assert body["dry_run"] is False and body["projects_suspended"] == 2 and body["apps_stopped"] == 2 and body["keys_disabled"] == 1
    assert _row(models.User, w.aid).status == "suspended"
    team = _row(models.Project, w.pid)
    assert team.status == "suspended" and team.suspended_kill_user_id == w.aid and team.suspended_reason == REASON
    assert _row(models.App, w.team_app).status == "suspended" and _row(models.App, w.personal_app).status == "suspended"
    key = _row(models.ApiKey, kid)
    assert key.disabled_via == "user" and key.disabled_reason == REASON
    assert w.make().get("/apps", headers=h).status_code == 401
    assert w.b.patch(f"/apps/{w.team_app}", json={"name": "x"}).status_code == 403  # co-member stopped too
    a = _audit("user.suspend_all")
    assert len(a) == 1 and "via=session" in a[0].detail and "keys=1" in a[0].detail


def test_suspend_all_validation_and_missing_user(w):
    assert w.admin.post(f"/admin/users/{w.aid}/suspend-all", json={}).status_code == 422
    assert w.admin.post("/admin/users/99999/suspend-all", json={"reason": REASON}).status_code == 404
    assert w.admin.post(f"/admin/users/{_uid('admin@example.com')}/suspend-all", json={"reason": REASON}).status_code in (400, 409)


def test_restore_all_lifts_only_what_suspend_all_did(w):
    kid, h = _key(w.a)
    other = _app(w.a, w.pid, "other")
    assert w.admin.post(f"/admin/apps/{other}/suspend", json={"reason": "cpu"}).status_code == 200  # separately suspended app
    lone = w.a.post("/projects", json={"name": "Lone"}).json()["id"]
    assert w.admin.post(f"/admin/projects/{lone}/suspend", json={"reason": "separate"}).status_code == 200
    key2, _ = _key(w.a)
    assert w.admin.post(f"/admin/users/{w.aid}/api-keys/{key2}/disable", json={"reason": "separate"}).status_code == 200
    r = w.admin.post(f"/admin/users/{w.aid}/suspend-all", json={"reason": REASON})
    assert r.status_code == 200 and r.json()["keys_disabled"] == 1 and r.json()["projects_suspended"] == 2
    r = w.admin.post(f"/admin/users/{w.aid}/restore-all")
    assert r.status_code == 200, r.text
    assert r.json()["keys_enabled"] == 1 and r.json()["projects_restored"] == 2
    assert _row(models.User, w.aid).status == "active"
    assert _row(models.Project, w.pid).status == "active" and _row(models.Project, w.pid).suspended_kill_user_id is None
    assert _row(models.App, w.team_app).status == "pending" and _row(models.App, w.personal_app).status == "pending"
    assert _row(models.App, other).status == "suspended" and _row(models.App, other).suspended_via == "admin"
    assert _row(models.Project, lone).status == "suspended"
    assert _row(models.ApiKey, kid).disabled_at is None
    assert _row(models.ApiKey, key2).disabled_at is not None and _row(models.ApiKey, key2).disabled_via == "admin"
    assert w.make().get("/apps", headers=h).status_code == 200
    assert len(_audit("user.restore_all")) == 1
    assert w.admin.post(f"/admin/users/{w.aid}/restore-all").status_code == 409  # nothing left


def test_suspend_all_leaves_an_already_suspended_team_project_alone_after_restore(w):
    assert w.admin.post(f"/admin/projects/{w.pid}/suspend", json={"reason": "separate"}).status_code == 200
    r = w.admin.post(f"/admin/users/{w.aid}/suspend-all", json={"reason": REASON})
    team = next(p for p in r.json()["projects"] if p["id"] == w.pid)
    assert team["already_suspended"] is True and r.json()["projects_suspended"] == 1
    assert _row(models.Project, w.pid).suspended_kill_user_id is None
    assert w.admin.post(f"/admin/users/{w.aid}/restore-all").status_code == 200
    assert _row(models.Project, w.pid).status == "suspended" and _row(models.Project, w.pid).suspended_reason == "separate"


# ---- API key auth split -----------------------------------------------------------------------------

@pytest.fixture()
def keyed(w):
    _, w.full = _key(w.admin, "full")
    _, w.read = _key(w.admin, "read")
    w.anon = w.make()
    return w


def test_full_scope_admin_key_can_stop_everything_and_audit_says_api_key(keyed):
    w = keyed
    kid, _ = _key(w.a)
    assert w.anon.post(f"/admin/users/{w.aid}/api-keys/{kid}/disable", json={"reason": REASON}, headers=w.full).status_code == 200
    assert w.anon.post(f"/admin/projects/{w.pid}/suspend", json={"reason": REASON}, headers=w.full).status_code == 200
    assert w.anon.post(f"/admin/apps/{w.personal_app}/suspend", json={"reason": REASON}, headers=w.full).status_code == 200
    assert w.anon.post(f"/admin/users/{w.bid}/suspend", json={"reason": REASON}, headers=w.full).status_code == 200
    r = w.anon.post(f"/admin/users/{w.aid}/suspend-all", json={"reason": REASON}, headers=w.full)
    assert r.status_code == 200, r.text
    assert _row(models.User, w.aid).status == "suspended" and _row(models.User, w.bid).status == "suspended"
    for action in ("apikey.disable", "project.suspend", "app.suspend", "user.suspend", "user.suspend_all"):
        assert all("via=api_key" in x.detail for x in _audit(action)), action


def test_full_scope_admin_key_gets_403_on_every_restore(keyed):
    w = keyed
    kid, _ = _key(w.a)
    w.admin.post(f"/admin/users/{w.aid}/api-keys/{kid}/disable", json={"reason": REASON})
    w.admin.post(f"/admin/projects/{w.pid}/suspend", json={"reason": REASON})
    w.admin.post(f"/admin/apps/{w.personal_app}/suspend", json={"reason": REASON})
    w.admin.post(f"/admin/users/{w.bid}/suspend", json={"reason": REASON})
    for path in (f"/admin/users/{w.aid}/api-keys/{kid}/enable", f"/admin/projects/{w.pid}/unsuspend",
                 f"/admin/users/{w.bid}/unsuspend", f"/admin/apps/{w.personal_app}/unsuspend",  # K187: no key exception
                 f"/admin/users/{w.bid}/restore-all"):
        r = w.anon.post(path, headers=w.full)
        assert r.status_code == 403, (path, r.status_code, r.text)
    assert _row(models.ApiKey, kid).disabled_at is not None and _row(models.Project, w.pid).status == "suspended"
    assert _row(models.User, w.bid).status == "suspended"
    assert _row(models.App, w.personal_app).status == "suspended"


def test_read_scope_admin_key_is_refused_every_stop(keyed):
    w = keyed
    kid, _ = _key(w.a)
    for path, body in ((f"/admin/users/{w.aid}/api-keys/{kid}/disable", {"reason": REASON}),
                       (f"/admin/projects/{w.pid}/suspend", {"reason": REASON}),
                       (f"/admin/apps/{w.personal_app}/suspend", {"reason": REASON}),
                       (f"/admin/users/{w.aid}/suspend", {"reason": REASON}),
                       (f"/admin/users/{w.aid}/suspend-all", {"reason": REASON})):
        assert w.anon.post(path, json=body, headers=w.read).status_code == 403, path
    assert _row(models.User, w.aid).status == "active" and _row(models.ApiKey, kid).disabled_at is None


def test_api_key_cannot_target_self_or_another_admin_or_their_keys(keyed):
    w = keyed
    me = _uid("admin@example.com")
    w.admin.post(f"/admin/users/{w.bid}/promote")  # b becomes a second admin
    bkey, _ = _key(w.b)
    my_key = _db().query(models.ApiKey).filter_by(user_id=me).first().id
    for path in (f"/admin/users/{me}/suspend", f"/admin/users/{me}/suspend-all", f"/admin/users/{w.bid}/suspend",
                 f"/admin/users/{w.bid}/suspend-all", f"/admin/users/{w.bid}/api-keys/{bkey}/disable",
                 f"/admin/users/{me}/api-keys/{my_key}/disable"):
        r = w.anon.post(path, json={"reason": REASON}, headers=w.full)
        assert r.status_code == 403, (path, r.status_code)
        assert r.json()["detail"], path
    assert _row(models.User, w.bid).status == "active" and _row(models.ApiKey, bkey).disabled_at is None
    admin_personal = _db().query(models.Project).filter_by(created_by=w.bid, is_personal=True).one().id
    assert w.anon.post(f"/admin/projects/{admin_personal}/suspend", json={"reason": REASON}, headers=w.full).status_code == 403
    assert _row(models.Project, admin_personal).status == "active"


def test_nobody_can_suspend_themselves_on_the_web_either(w):
    me = _uid("admin@example.com")
    assert w.admin.post(f"/admin/users/{me}/suspend", json={"reason": REASON}).status_code in (400, 403, 409)
    assert w.admin.post(f"/admin/users/{me}/suspend-all", json={"reason": REASON}).status_code in (400, 409)
    assert _row(models.User, me).status == "active"


def test_full_scope_admin_key_gets_403_on_app_delete_replicas_resources_and_user_patch_and_nothing_changes(keyed):
    """K191: these four admin writes are web-login only; a key refusal leaves the rows and the audit log alone."""
    w = keyed
    before_limit = _row(models.User, w.aid).app_limit
    before_replicas = _row(models.App, w.personal_app).replicas
    n_audit = _db().query(models.AuditLog).count()
    for method, path, body in (
        ("DELETE", f"/admin/apps/{w.personal_app}", None),
        ("PUT", f"/admin/apps/{w.personal_app}/replicas", {"replicas": 2}),
        ("PATCH", f"/admin/apps/{w.personal_app}/resources", {"cpu_limit_m": 100}),
        ("PATCH", f"/admin/users/{w.aid}", {"app_limit": 2}),
    ):
        for hdr in (w.full, w.read):
            r = w.anon.request(method, path, json=body, headers=hdr)
            assert r.status_code == 403, (method, path, r.status_code, r.text)
    assert _row(models.App, w.personal_app) is not None
    assert _row(models.App, w.personal_app).replicas == before_replicas
    assert _row(models.User, w.aid).app_limit == before_limit
    assert _db().query(models.AuditLog).count() == n_audit
