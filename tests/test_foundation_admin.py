import re

import pytest
from sqlalchemy import select

from tests.foundation_support import (ADMIN_NEW, ADMIN_PW, HDR, TEST_PW, USER_PW, admin_client, client, create_user, make_app,
                                      settled_user, sign_in)
from foundation import db as D  # noqa: E402


def rows(fd, table):
    with fd.db.engine.connect() as c:
        return list(c.execute(select(table)))


def link_from(resp, kind):
    m = re.search(rf"/{kind}/([A-Za-z0-9_-]+)", resp.text)
    assert m, resp.text
    return m.group(0)


# first admin ----------------------------------------------------------------------------------------------
def test_first_admin_created_from_env_with_must_change_and_recorded(tmp_path):
    app, fd = make_app(tmp_path)
    users = rows(fd, D.users)
    assert [(u.username, u.role, u.must_change, u.is_test) for u in users] == [("admin", "admin", True, False)]
    assert [m.name for m in rows(fd, D.meta)] == ["first_admin"]
    assert any(a.action == "first_admin_created" for a in fd.audit.page(0))


def test_first_admin_refused_when_password_short(tmp_path):
    with pytest.raises(Exception, match="at least 16"):
        make_app(tmp_path, env={"FOUNDATION_ADMIN_PASSWORD": "not-the-pw"})


def test_foundation_password_env_wins_over_kaisen(tmp_path):
    app, _ = make_app(tmp_path, env={"FOUNDATION_ADMIN_PASSWORD": "not-the-password-5555", "KAISEN_ADMIN_PASSWORD": "not-the-password-6666"})
    c = client(app)
    assert sign_in(c, "admin", "not-the-password-5555").status_code == 303


def test_kaisen_password_env_used_when_foundation_one_unset(tmp_path):
    app, _ = make_app(tmp_path, env={"FOUNDATION_ADMIN_PASSWORD": "", "KAISEN_ADMIN_PASSWORD": "not-the-password-6666"})
    assert sign_in(client(app), "admin", "not-the-password-6666").status_code == 303


def test_no_password_means_no_admin_and_no_crash(tmp_path):
    app, fd = make_app(tmp_path, env={"FOUNDATION_ADMIN_PASSWORD": ""})
    assert rows(fd, D.users) == []


def test_admin_not_resurrected_after_delete_and_restart(tmp_path):
    app, fd = make_app(tmp_path)
    a = admin_client(app)
    create_user(a, "boss", role="admin")
    boss = client(app)
    sign_in(boss, "boss", USER_PW)
    boss.post("/account/password", data={"current_password": USER_PW, "new_password": USER_PW + "x"}, headers=HDR)
    admin_id = [u.id for u in rows(fd, D.users) if u.username == "admin"][0]
    assert boss.post(f"/admin/users/{admin_id}/delete", data={"admin_password": USER_PW + "x"}, headers=HDR).status_code == 303
    with fd.db.engine.begin() as conn:  # the owner removes everything
        conn.execute(D.users.delete())
    app2, fd2 = make_app(tmp_path)  # restart with the same database and the same env password
    assert rows(fd2, D.users) == []
    assert sign_in(client(app2), "admin", ADMIN_PW).status_code == 401


def test_first_admin_not_blocked_by_earlier_signup_or_test_account(tmp_path):
    app, fd = make_app(tmp_path, config={"signup": "open"}, env={"FOUNDATION_ADMIN_PASSWORD": "", "KAISEN_FOUNDATION_TEST_PASSWORD": TEST_PW})
    assert client(app).post("/signup", data={"username": "early", "password": USER_PW}, headers=HDR).status_code == 303
    assert not [u for u in rows(fd, D.users) if u.role == "admin" and not u.is_test]
    app2, fd2 = make_app(tmp_path, config={"signup": "open"}, env={"FOUNDATION_ADMIN_PASSWORD": ADMIN_PW, "KAISEN_FOUNDATION_TEST_PASSWORD": TEST_PW})
    assert sorted(u.username for u in rows(fd2, D.users)) == ["admin", "early", "fd-platform-test"]
    assert sign_in(client(app2), "admin", ADMIN_PW).status_code == 303


def test_admin_reset_env_recovers_once_and_is_audited(tmp_path):
    app, fd = make_app(tmp_path)
    a = admin_client(app)
    create_user(a, "boss", role="admin")
    app2, fd2 = make_app(tmp_path, env={"FOUNDATION_ADMIN_PASSWORD": "not-the-password-5555", "FOUNDATION_ADMIN_RESET": "1"})
    assert a.get("/api/me").status_code == 401  # sessions ended
    c = client(app2)
    assert sign_in(c, "admin", "not-the-password-5555").status_code == 303
    assert c.get("/api/me").status_code == 403  # must change again
    c.post("/account/password", data={"current_password": "not-the-password-5555", "new_password": "not-the-password-6666"}, headers=HDR)
    make_app(tmp_path, env={"FOUNDATION_ADMIN_PASSWORD": "not-the-password-5555", "FOUNDATION_ADMIN_RESET": "1"})  # still set after the redeploy
    assert sign_in(client(app2), "admin", "not-the-password-6666").status_code == 303  # not reset a second time
    assert "admin_reset" in [x.action for x in fd2.audit.page(0)]
    with pytest.raises(Exception, match="at least 16"):
        make_app(tmp_path, env={"FOUNDATION_ADMIN_PASSWORD": "short", "FOUNDATION_ADMIN_RESET": "1"})


def test_admin_not_recreated_when_an_owner_admin_exists(tmp_path):
    app, fd = make_app(tmp_path)
    with fd.db.engine.begin() as conn:
        conn.execute(D.meta.delete())
        conn.execute(D.users.delete())
        fd.auth.create_user(conn, "owner", "x", "admin")
    _app2, fd2 = make_app(tmp_path)
    assert [u.username for u in rows(fd2, D.users)] == ["owner"]


# platform test account --------------------------------------------------------------------------------------
def test_test_account_created_admin_not_must_change_and_lock_exempt(tmp_path):
    app, fd = make_app(tmp_path, env={"KAISEN_FOUNDATION_TEST_PASSWORD": TEST_PW})
    t = [u for u in rows(fd, D.users) if u.is_test][0]
    assert t.username == "fd-platform-test" and t.role == "admin" and not t.must_change
    c = client(app)
    for _ in range(12):
        assert sign_in(c, "fd-platform-test", "not-the-password-9999").status_code == 401
    assert sign_in(c, "fd-platform-test", TEST_PW).status_code == 303  # no account lock
    assert c.get("/api/me").json()["role"] == "admin"


def test_test_account_still_address_throttled(tmp_path):
    app, _ = make_app(tmp_path, env={"KAISEN_FOUNDATION_TEST_PASSWORD": TEST_PW})
    c = client(app)
    for _ in range(30):
        sign_in(c, "fd-platform-test", "not-the-password-9999")
    assert sign_in(c, "fd-platform-test", TEST_PW).status_code == 429


def test_test_account_disabled_when_env_removed_and_follows_password_change(tmp_path):
    app, fd = make_app(tmp_path, env={"KAISEN_FOUNDATION_TEST_PASSWORD": TEST_PW})
    c = client(app)
    sign_in(c, "fd-platform-test", TEST_PW)
    assert c.get("/api/me").status_code == 200
    app2, fd2 = make_app(tmp_path)  # redeploy without the test password (export / web use)
    assert [u.disabled for u in rows(fd2, D.users) if u.is_test] == [True]
    assert sign_in(client(app2), "fd-platform-test", TEST_PW).status_code == 401
    test_id = [u.id for u in rows(fd2, D.users) if u.is_test][0]
    assert [s for s in rows(fd2, D.sessions) if s.user_id == test_id] == []  # its sessions ended
    assert c.get("/api/me").status_code == 401
    app3, _ = make_app(tmp_path, env={"KAISEN_FOUNDATION_TEST_PASSWORD": "not-the-password-7777"})
    assert sign_in(client(app3), "fd-platform-test", "not-the-password-7777").status_code == 303
    assert sign_in(client(app3), "fd-platform-test", TEST_PW).status_code == 401


def test_test_account_name_cannot_be_signed_up_or_created(tmp_path):
    app, _ = make_app(tmp_path, config={"signup": "open"})
    assert client(app).post("/signup", data={"username": "fd-platform-test", "password": USER_PW}, headers=HDR).status_code == 422
    a = admin_client(app)
    assert a.post("/admin/users", data={"username": "fd-platform-test", "password": USER_PW, "role": "user", "admin_password": ADMIN_NEW}, headers=HDR).status_code == 422


# admin portal access and step-up ----------------------------------------------------------------------------
def test_admin_routes_anonymous_and_non_admin(tmp_path):
    app, _ = make_app(tmp_path)
    anon = client(app)
    for path in ("/admin", "/admin/invites", "/admin/audit", "/admin/users/1"):
        assert anon.get(path).status_code == 303, path
        assert anon.get(path, headers={"Accept": "application/json"}).status_code == 401
    assert anon.post("/admin/users", data={}, headers=HDR).status_code == 303
    u, _a, _ = settled_user(app, "alice")
    for path in ("/admin", "/admin/invites", "/admin/audit", "/admin/users/1"):
        assert u.get(path).status_code == 403, path
    assert u.post("/admin/users", data={"username": "mallory", "password": USER_PW, "role": "admin", "admin_password": USER_PW + "x"}, headers=HDR).status_code == 403
    assert u.post("/admin/users/1/delete", data={"admin_password": USER_PW + "x"}, headers=HDR).status_code == 403
    assert u.post("/admin/invites", data={"role": "admin"}, headers=HDR).status_code == 403


def test_admin_user_list_search_and_unknown_user(tmp_path):
    app, _ = make_app(tmp_path)
    a = admin_client(app)
    create_user(a, "alice")
    create_user(a, "bobby")
    r = a.get("/admin?q=ali")
    assert "alice" in r.text and "bobby" not in r.text
    assert "alice" in a.get("/admin").text
    assert a.get("/admin?q=%25").status_code == 200
    assert a.get("/admin/users/9999").status_code == 404
    assert a.get("/admin/users/abc").status_code == 404
    assert a.get("/admin/audit?page=zzz").status_code == 200


def test_step_up_required_and_failures_audited(tmp_path):
    app, fd = make_app(tmp_path)
    a = admin_client(app)
    uid = create_user(a, "alice")
    bad = {"admin_password": "not-the-password-9999"}
    assert a.post(f"/admin/users/{uid}/reset", data=bad, headers=HDR).status_code == 403
    assert a.post(f"/admin/users/{uid}/role", data={"role": "admin", **bad}, headers=HDR).status_code == 403
    assert a.post(f"/admin/users/{uid}/delete", data=bad, headers=HDR).status_code == 403
    assert a.post("/admin/users", data={"username": "root2", "password": USER_PW, "role": "admin", **bad}, headers=HDR).status_code == 403
    assert a.post(f"/admin/users/{uid}/role", data={"role": "admin"}, headers=HDR).status_code == 403  # field missing
    assert [u.role for u in rows(fd, D.users) if u.username == "alice"] == ["user"]
    assert sum(x.n for x in fd.audit.page(0) if x.action == "stepup_failed") == 5


def test_step_up_failures_are_throttled(tmp_path):
    app, _ = make_app(tmp_path)
    a = admin_client(app)
    uid = create_user(a, "alice")
    for _ in range(10):
        a.post(f"/admin/users/{uid}/reset", data={"admin_password": "not-the-password-9999"}, headers=HDR)
    assert a.post(f"/admin/users/{uid}/reset", data={"admin_password": ADMIN_NEW}, headers=HDR).status_code == 403


# users --------------------------------------------------------------------------------------------------------
def test_admin_created_user_must_change_password_and_audit(tmp_path):
    app, fd = make_app(tmp_path)
    a = admin_client(app)
    uid = create_user(a, "alice")
    assert [u.must_change for u in rows(fd, D.users) if u.id == uid] == [True]
    c = client(app)
    sign_in(c, "alice", USER_PW)
    assert c.get("/api/me").status_code == 403
    assert "user_created" in [x.action for x in fd.audit.page(0)]


def test_disable_kills_sessions_and_blocks_signin_then_enable(tmp_path):
    app, fd = make_app(tmp_path)
    c, a, _ = settled_user(app, "alice")
    uid = [u.id for u in rows(fd, D.users) if u.username == "alice"][0]
    assert c.get("/api/me").status_code == 200
    assert a.post(f"/admin/users/{uid}/disable", headers=HDR).status_code == 403  # step-up needed
    assert a.post(f"/admin/users/{uid}/disable", data={"admin_password": ADMIN_NEW}, headers=HDR).status_code == 303
    assert c.get("/api/me").status_code == 401
    assert [s for s in rows(fd, D.sessions) if s.user_id == uid] == []
    assert sign_in(client(app), "alice", USER_PW + "x").status_code == 401
    assert a.post(f"/admin/users/{uid}/enable", data={"admin_password": ADMIN_NEW}, headers=HDR).status_code == 303
    assert sign_in(client(app), "alice", USER_PW + "x").status_code == 303


def test_role_change_kills_sessions_and_changes_access(tmp_path):
    app, fd = make_app(tmp_path, config={"roles": ["editor"]})
    c, a, _ = settled_user(app, "alice")
    uid = [u.id for u in rows(fd, D.users) if u.username == "alice"][0]
    assert c.get("/editors").status_code == 403
    assert a.post(f"/admin/users/{uid}/role", data={"role": "editor", "admin_password": ADMIN_NEW}, headers=HDR).status_code == 303
    assert c.get("/editors").status_code == 303  # session ended
    c2 = client(app)
    sign_in(c2, "alice", USER_PW + "x")
    assert c2.get("/editors").status_code == 200
    assert a.post(f"/admin/users/{uid}/role", data={"role": "ghost", "admin_password": ADMIN_NEW}, headers=HDR).status_code == 422


def test_signout_everywhere(tmp_path):
    app, _ = make_app(tmp_path)
    c, a, _ = settled_user(app, "alice")
    uid = 2
    assert a.post(f"/admin/users/{uid}/signout", headers=HDR).status_code == 303
    assert c.get("/api/me").status_code == 401


def test_admin_cannot_lock_themselves_out(tmp_path):
    app, fd = make_app(tmp_path)
    a = admin_client(app)
    assert a.post("/admin/users/1/disable", data={"admin_password": ADMIN_NEW}, headers=HDR).status_code == 409
    assert a.post("/admin/users/1/delete", data={"admin_password": ADMIN_NEW}, headers=HDR).status_code == 409
    assert a.post("/admin/users/1/role", data={"role": "user", "admin_password": ADMIN_NEW}, headers=HDR).status_code == 409
    assert [u.role for u in rows(fd, D.users)] == ["admin"]


def test_last_enabled_admin_is_protected(tmp_path):
    app, fd = make_app(tmp_path)
    a = admin_client(app)
    create_user(a, "boss", role="admin")
    boss = client(app)
    sign_in(boss, "boss", USER_PW)
    boss.post("/account/password", data={"current_password": USER_PW, "new_password": USER_PW + "x"}, headers=HDR)
    pw = {"admin_password": USER_PW + "x"}
    assert boss.post("/admin/users/1/disable", data=pw, headers=HDR).status_code == 303
    # now boss is the only enabled admin; they cannot touch themselves
    assert boss.post("/admin/users/2/disable", data=pw, headers=HDR).status_code == 409
    # and the old admin (disabled) can't be used to demote the last one either
    assert [u.disabled for u in rows(fd, D.users) if u.username == "boss"] == [False]


def test_delete_user_removes_rows(tmp_path):
    app, fd = make_app(tmp_path)
    c, a, _ = settled_user(app, "alice")
    assert a.post("/admin/users/2/delete", data={"admin_password": ADMIN_NEW}, headers=HDR).status_code == 303
    assert [u.username for u in rows(fd, D.users)] == ["admin"]
    assert c.get("/api/me").status_code == 401
    assert a.post("/admin/users/2/delete", data={"admin_password": ADMIN_NEW}, headers=HDR).status_code == 404


def test_user_cap(tmp_path, monkeypatch):
    from foundation import config as C
    monkeypatch.setattr(C, "MAX_USERS", 2)
    app, _ = make_app(tmp_path)
    a = admin_client(app)
    create_user(a, "alice")
    r = a.post("/admin/users", data={"username": "bobby", "password": USER_PW, "role": "user", "admin_password": ADMIN_NEW}, headers=HDR)
    assert r.status_code == 409


# reset links ----------------------------------------------------------------------------------------------------
def test_reset_link_get_shows_form_post_consumes_once(tmp_path):
    app, fd = make_app(tmp_path)
    c, a, _ = settled_user(app, "alice")
    r = a.post("/admin/users/2/reset", data={"admin_password": ADMIN_NEW}, headers=HDR)
    assert r.status_code == 200 and r.headers["referrer-policy"] == "no-referrer"
    path = link_from(r, "reset")
    assert c.get("/api/me").status_code == 401  # issuing a reset ends their sessions
    anon = client(app)
    for _ in range(3):  # a link scanner can GET as often as it likes
        g = anon.get(path)
        assert g.status_code == 200 and g.headers["referrer-policy"] == "no-referrer" and "password" in g.text
    assert [t.used_at for t in rows(fd, D.tokens) if t.kind == "reset"] == [None]
    assert sha_stored(rows(fd, D.tokens)[0].token_hash, path)
    new = "not-the-password-8888"
    assert anon.post(path, data={"password": new}, headers=HDR).status_code == 303
    assert anon.post(path, data={"password": "not-the-password-9998"}, headers=HDR).status_code == 404  # single use
    assert anon.get(path).status_code == 404
    assert sign_in(client(app), "alice", new).status_code == 303


def sha_stored(stored, path):
    import hashlib
    raw = path.rsplit("/", 1)[1]
    return stored == hashlib.sha256(raw.encode()).hexdigest() and stored != raw


def test_reset_link_expires_after_24h_and_is_replaced_by_newer(tmp_path):
    app, fd = make_app(tmp_path)
    _c, a, _ = settled_user(app, "alice")
    first = link_from(a.post("/admin/users/2/reset", data={"admin_password": ADMIN_NEW}, headers=HDR), "reset")
    second = link_from(a.post("/admin/users/2/reset", data={"admin_password": ADMIN_NEW}, headers=HDR), "reset")
    anon = client(app)
    assert anon.get(first).status_code == 404 and anon.get(second).status_code == 200
    base = fd.now()
    fd.now = lambda: base + 24 * 3600 + 5
    assert anon.get(second).status_code == 404
    assert anon.post(second, data={"password": "not-the-password-8888"}, headers=HDR).status_code == 404


def test_reset_validation_and_unknown_token(tmp_path):
    app, _ = make_app(tmp_path)
    _c, a, _ = settled_user(app, "alice")
    path = link_from(a.post("/admin/users/2/reset", data={"admin_password": ADMIN_NEW}, headers=HDR), "reset")
    anon = client(app)
    assert anon.post(path, data={"password": "short"}, headers=HDR).status_code == 422
    assert anon.get(path).status_code == 200  # a failed attempt doesn't burn the link
    assert anon.get("/reset/not-a-token").status_code == 404
    assert anon.post("/reset/not-a-token", data={"password": "not-the-password-8888"}, headers=HDR).status_code == 404


# invites -----------------------------------------------------------------------------------------------------------
def test_invite_flow_single_use_get_shows_post_consumes(tmp_path):
    app, fd = make_app(tmp_path, config={"signup": "invite", "roles": ["editor"]})
    a = admin_client(app)
    r = a.post("/admin/invites", data={"role": "editor"}, headers=HDR)
    assert r.status_code == 200 and r.headers["referrer-policy"] == "no-referrer"
    path = link_from(r, "invite")
    anon = client(app)
    assert anon.get(path).status_code == 200 and anon.get(path).status_code == 200
    assert [t.used_at for t in rows(fd, D.tokens)] == [None]
    p = anon.post(path, data={"username": "newbie", "password": USER_PW}, headers=HDR)
    assert p.status_code == 303 and p.headers["referrer-policy"] == "no-referrer"
    assert anon.get("/editors").status_code == 200  # role from the invite, signed in
    assert [u.role for u in rows(fd, D.users) if u.username == "newbie"] == ["editor"]
    other = client(app)
    assert other.get(path).status_code == 404
    assert other.post(path, data={"username": "second", "password": USER_PW}, headers=HDR).status_code == 404
    assert "invite_used" in [x.action for x in fd.audit.page(0)]


def test_invite_taken_name_does_not_burn_the_invite(tmp_path):
    app, fd = make_app(tmp_path)
    a = admin_client(app)
    path = link_from(a.post("/admin/invites", data={"role": "user"}, headers=HDR), "invite")
    anon = client(app)
    assert anon.post(path, data={"username": "admin", "password": USER_PW}, headers=HDR).status_code == 422
    assert anon.post(path, data={"username": "fresh", "password": USER_PW}, headers=HDR).status_code == 303


def test_invite_expiry_and_revoke(tmp_path):
    app, fd = make_app(tmp_path)
    a = admin_client(app)
    path = link_from(a.post("/admin/invites", data={"role": "user"}, headers=HDR), "invite")
    path2 = link_from(a.post("/admin/invites", data={"role": "user"}, headers=HDR), "invite")
    inv = rows(fd, D.tokens)
    assert a.post(f"/admin/invites/{inv[0].id}/revoke", headers=HDR).status_code == 303
    assert a.post(f"/admin/invites/{inv[0].id}/revoke", headers=HDR).status_code == 404
    anon = client(app)
    assert anon.get(path).status_code == 404
    assert anon.get(path2).status_code == 200
    base = fd.now()
    fd.now = lambda: base + 7 * 86400 + 5
    assert anon.get(path2).status_code == 404


def test_admin_invite_needs_step_up_and_cap(tmp_path, monkeypatch):
    from foundation import config as C
    app, _ = make_app(tmp_path)
    a = admin_client(app)
    assert a.post("/admin/invites", data={"role": "admin"}, headers=HDR).status_code == 403
    assert a.post("/admin/invites", data={"role": "admin", "admin_password": ADMIN_NEW}, headers=HDR).status_code == 200
    assert a.post("/admin/invites", data={"role": "ghost"}, headers=HDR).status_code == 422
    monkeypatch.setattr(C, "MAX_OUTSTANDING_INVITES", 2)
    assert a.post("/admin/invites", data={"role": "user"}, headers=HDR).status_code == 200
    assert a.post("/admin/invites", data={"role": "user"}, headers=HDR).status_code == 409
    assert "Revoke" in a.get("/admin/invites").text


# sessions caps and DB --------------------------------------------------------------------------------------------
def test_sessions_per_account_capped(tmp_path):
    from foundation import config as C
    app, fd = make_app(tmp_path)
    for _ in range(C.MAX_SESSIONS_PER_USER + 3):
        sign_in(client(app), "admin", ADMIN_PW)
    assert len([s for s in rows(fd, D.sessions) if s.user_id == 1]) == C.MAX_SESSIONS_PER_USER


def test_migrations_recorded_and_idempotent(tmp_path):
    app, fd = make_app(tmp_path)
    assert [r.version for r in rows(fd, D.schema_table)] == [1, 2]
    app2, fd2 = make_app(tmp_path)
    assert [r.version for r in rows(fd2, D.schema_table)] == [1, 2]
    assert all(t.startswith("fd_") for t in D.metadata.tables)


def test_db_table_refuses_reserved_prefix(tmp_path):
    _app, fd = make_app(tmp_path)
    with pytest.raises(ValueError):
        fd.db.table("fd_users")
    with pytest.raises(ValueError):
        fd.db.table("FD_users")


def test_in_memory_sqlite_url(tmp_path):
    app, fd = make_app(tmp_path, config={"database_url": "sqlite://"})
    assert sign_in(client(app), "admin", ADMIN_PW).status_code == 303
    assert fd.db.dialect == "sqlite"


def test_database_url_normalisation_and_missing_db():
    from fastapi import FastAPI
    from foundation import Foundation
    from foundation.db import _normalise_url, _url_from_env
    assert _normalise_url("mysql://u:p@h:3306/n").drivername == "mysql+pymysql"
    assert _normalise_url("postgres://u:p@h:5432/n?sslmode=require").drivername == "postgresql+psycopg"
    with pytest.raises(Exception):
        _normalise_url("oracle://x")
    parts = {"DB_HOST": "h", "DB_PORT": "3306", "DB_USER": "u", "DB_PASSWORD": "p@ss", "DB_NAME": "n"}
    assert _url_from_env(parts, "mysql").startswith("mysql://u:p%40ss@h:3306/n")
    assert _url_from_env({**parts, "DB_PORT": "5432"}, "postgres").startswith("postgresql://")
    with pytest.raises(Exception, match="database_engine"):
        _url_from_env({**parts, "DB_TLS": "required", "DB_PORT": "5432"})  # DB_TLS alone never picks PostgreSQL
    assert _url_from_env({"DATABASE_URL": "mysql://x"}) == "mysql://x"
    with pytest.raises(Exception, match="no database"):
        Foundation(FastAPI(), {}, env={})


def test_postgres_tls_is_verify_full_and_mysql_has_no_off_switch(monkeypatch):
    from foundation import db as dbmod
    from foundation.config import FoundationConfig
    seen = {}
    monkeypatch.setattr(dbmod, "create_engine", lambda url, **kw: seen.update(kw=kw, url=url) or object())
    pem = "-----BEGIN CERTIFICATE-----\nnot-a-real-cert\n-----END CERTIFICATE-----\n"
    dbmod.build_engine(FoundationConfig(), {"DATABASE_URL": "postgres://u:p@h:5432/n", "DB_CA_CERT": pem})
    assert seen["kw"]["connect_args"]["sslmode"] == "verify-full" and seen["kw"]["connect_args"]["sslrootcert"]
    dbmod.build_engine(FoundationConfig(), {"DATABASE_URL": "postgres://u:p@h:5432/n"})
    assert seen["kw"]["connect_args"]["sslmode"] == "require"
    with pytest.raises(Exception):  # an unparsable CA proves MySQL always builds a TLS context even with DB_TLS=off
        dbmod.build_engine(FoundationConfig(), {"DATABASE_URL": "mysql://u:p@h:3306/n", "DB_TLS": "off", "DB_CA_CERT": "junk"})


def test_test_account_portal_protections(tmp_path):
    app, fd = make_app(tmp_path, env={"KAISEN_FOUNDATION_TEST_PASSWORD": TEST_PW})
    a = admin_client(app)
    tid = [u.id for u in rows(fd, D.users) if u.is_test][0]
    pw = {"admin_password": ADMIN_NEW}
    assert a.post(f"/admin/users/{tid}/role", data={"role": "user", **pw}, headers=HDR).status_code == 409
    assert a.post(f"/admin/users/{tid}/delete", data=pw, headers=HDR).status_code == 409
    assert a.post(f"/admin/users/{tid}/reset", data=pw, headers=HDR).status_code == 409
    assert a.post(f"/admin/users/{tid}/disable", headers=HDR).status_code == 403  # step-up first
    assert a.post(f"/admin/users/{tid}/disable", data=pw, headers=HDR).status_code == 303
    assert [u.pw_hash for u in rows(fd, D.users) if u.is_test] == ["!disabled"]
    assert a.post(f"/admin/users/{tid}/enable", data=pw, headers=HDR).status_code == 409
    assert [u.disabled for u in rows(fd, D.users) if u.is_test] == [True]
    assert sign_in(client(app), "fd-platform-test", TEST_PW).status_code == 401


def test_test_account_hash_is_unusable_after_env_removal(tmp_path):
    make_app(tmp_path, env={"KAISEN_FOUNDATION_TEST_PASSWORD": TEST_PW})
    _app, fd = make_app(tmp_path)
    assert [u.pw_hash for u in rows(fd, D.users) if u.is_test] == ["!disabled"]


def test_test_account_does_not_count_as_the_last_admin(tmp_path):
    app, fd = make_app(tmp_path, env={"KAISEN_FOUNDATION_TEST_PASSWORD": TEST_PW})
    a = admin_client(app)
    assert a.post("/admin/users/1/disable", data={"admin_password": ADMIN_NEW}, headers=HDR).status_code == 409
    assert fd.auth.admin_count(fd.db.engine.connect()) == 1


def test_last_admin_guard_uses_a_locking_read_first(tmp_path):
    import inspect
    from foundation import admin as adminmod
    src = inspect.getsource(adminmod)
    assert src.index("lock_enabled_admins(conn)") < src.index("return None")
    from foundation.service import AuthService
    assert "with_for_update()" in inspect.getsource(AuthService.lock_enabled_admins)
