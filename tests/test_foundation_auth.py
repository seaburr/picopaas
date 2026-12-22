import hashlib

import pytest
from sqlalchemy import select

from tests.foundation_support import (ADMIN_NEW, ADMIN_PW, BASE, HDR, USER_PW, admin_client, client, create_user, make_app,
                                      settled_user, sign_in)
from foundation import db as D  # noqa: E402
from foundation import passwords  # noqa: E402


@pytest.fixture
def env(tmp_path):
    app, fd = make_app(tmp_path)
    return app, fd


def rows(fd, table):
    with fd.db.engine.connect() as c:
        return list(c.execute(select(table)))


# hashing ------------------------------------------------------------------------------------------
def test_scrypt_needs_explicit_maxmem_and_hash_verifies():
    with pytest.raises(ValueError):
        hashlib.scrypt(b"x", salt=b"s" * 16, n=2 ** 15, r=8, p=1)  # the stdlib default limit is too small
    h = passwords.hash_password("not-the-password-0000")
    assert h.startswith("scrypt$32768$8$1$")
    assert passwords.verify_password("not-the-password-0000", h)
    assert not passwords.verify_password("not-the-password-0001", h)
    assert not passwords.verify_password("x", "garbage")
    assert not passwords.verify_password("x", "scrypt$1048576$8$1$AAAA$AAAA")  # tampered cost is refused


def test_dummy_hash_uses_real_parameters():
    assert passwords.dummy_hash().split("$")[1:4] == ["32768", "8", "1"]


def test_unknown_account_takes_comparable_time(env):
    import time
    app, _ = env
    c = client(app)
    sign_in(c, "admin", "not-the-password-9999")  # warm up
    t0 = time.perf_counter()
    sign_in(c, "admin", "not-the-password-9999")
    known = time.perf_counter() - t0
    t0 = time.perf_counter()
    r = sign_in(c, "nobody-here", "not-the-password-9999")
    unknown = time.perf_counter() - t0
    assert r.status_code == 401
    assert unknown > known * 0.5


def test_failed_signin_text_is_generic(env):
    app, _ = env
    c = client(app)
    a = sign_in(c, "admin", "not-the-password-9999")
    b = sign_in(c, "nobody-here", "not-the-password-9999")
    assert a.status_code == b.status_code == 401
    assert a.text == b.text


# sessions and cookies -----------------------------------------------------------------------------
def test_session_cookie_flags_and_hashed_at_rest(env):
    app, fd = env
    c = client(app)
    r = sign_in(c, "admin", ADMIN_PW)
    assert r.status_code == 303
    sc = r.headers["set-cookie"]
    assert sc.startswith("__Host-session=")
    low = sc.lower()
    assert "secure" in low and "httponly" in low and "samesite=lax" in low and "path=/" in low and "domain" not in low
    raw = c.cookies.get("__Host-session")
    stored = rows(fd, D.sessions)
    assert len(stored) == 1 and stored[0].token_hash == hashlib.sha256(raw.encode()).hexdigest() != raw


def test_session_rotates_on_signin(env):
    app, fd = env
    c = client(app)
    sign_in(c, "admin", ADMIN_PW)
    first = c.cookies.get("__Host-session")
    sign_in(c, "admin", ADMIN_PW)
    second = c.cookies.get("__Host-session")
    assert first != second
    assert len(rows(fd, D.sessions)) == 1  # the presented session was dropped
    stale = client(app)
    stale.cookies.set("__Host-session", first, domain="testserver.local")
    assert stale.get("/api/me").status_code == 401


def test_idle_and_absolute_expiry(env):
    app, fd = env
    c, _a, _ = settled_user(app, "alice")
    assert c.get("/api/me").status_code == 200
    base = fd.now()
    fd.now = lambda: base + 15 * 86400
    assert c.get("/api/me").status_code == 401
    assert [x for x in rows(fd, D.sessions) if x.user_id != 1] == []  # only the admin's own session is left
    c2, _a2, _ = settled_user(app, "bob")
    t = fd.now()
    for day in range(1, 32, 7):  # keep it alive past the 14-day idle window
        fd.now = lambda d=day: t + d * 86400
        c2.get("/api/me")
    fd.now = lambda: t + 31 * 86400
    assert c2.get("/api/me").status_code == 401


def test_logout_is_post_only_and_ends_session(env):
    app, fd = env
    c, _a, _ = settled_user(app, "alice")
    assert c.get("/logout").status_code == 405
    assert c.get("/api/me").status_code == 200
    r = c.post("/logout", headers=HDR)
    assert r.status_code == 303 and r.headers["location"] == "/login"
    assert c.get("/api/me").status_code == 401
    assert [x for x in rows(fd, D.sessions) if x.user_id != 1] == []  # only the admin's own session is left


def test_anonymous_html_redirects_and_api_gets_401(env):
    app, _ = env
    c = client(app)
    r = c.get("/page")
    assert r.status_code == 303 and r.headers["location"] == "/login?next=/page"
    assert c.get("/api/me").status_code == 401
    assert c.get("/page", headers={"Accept": "application/json"}).status_code == 401


# CSRF ----------------------------------------------------------------------------------------------
def test_csrf_rejects_same_site_and_cross_site(env):
    app, _ = env
    c = client(app)
    for site in ("same-site", "cross-site"):
        r = c.post("/login", data={"username": "admin", "password": ADMIN_PW}, headers={"Sec-Fetch-Site": site, "Origin": BASE})
        assert r.status_code == 403, site
    assert c.post("/login", data={"username": "admin", "password": ADMIN_PW}, headers={"Origin": "https://other.testserver"}).status_code == 403
    assert c.post("/login", data={"username": "admin", "password": ADMIN_PW}, headers={"Origin": "null"}).status_code == 403
    assert c.post("/login", data={"username": "admin", "password": ADMIN_PW}, headers={"Origin": "http://testserver"}).status_code == 403


def test_csrf_missing_headers_rejected_even_without_session(env):
    app, _ = env
    c = client(app)
    assert c.post("/login", data={"username": "admin", "password": ADMIN_PW}).status_code == 403  # login CSRF
    assert c.post("/api/things").status_code == 403
    for m in ("put", "patch", "delete"):
        assert getattr(c, m)("/api/things").status_code == 403


def test_csrf_accepts_same_origin_and_token(env):
    app, _ = env
    c, _a, _ = settled_user(app, "alice")
    assert c.post("/api/things", headers={"Sec-Fetch-Site": "same-origin"}).status_code == 200
    assert c.post("/api/things", headers=HDR).status_code == 200
    assert c.post("/api/things", headers={"Sec-Fetch-Site": "none"}).status_code == 200
    me = c.get("/page")
    assert me.status_code == 200
    from foundation.service import AuthService  # noqa: F401
    token = app.state.foundation.auth.lookup(c.cookies.get("__Host-session")).csrf_token
    assert c.post("/api/things", headers={"X-CSRF-Token": token}).status_code == 200
    assert c.post("/api/things", headers={"X-CSRF-Token": token + "x"}).status_code == 403


def test_csrf_exempt_prefix_only_for_cookieless_requests_on_segment_boundary(tmp_path):
    app, _ = make_app(tmp_path, config={"csrf_exempt_prefixes": ["/hooks/"]})
    anon = client(app)
    assert anon.post("/hooks/x").status_code == 404  # past CSRF, no such route
    assert anon.post("/hooksy/x").status_code == 403  # not the same segment
    assert anon.post("/api/things").status_code == 403
    c, _a, _ = settled_user(app, "alice")
    assert c.post("/hooks/x").status_code == 403  # has the session cookie: no exemption


@pytest.mark.parametrize("bad", ["/", "/admin", "/admin/", "/api", "/hooks", "/login/", "/a/../admin/", "/account/x/", "/__foundation/", "//", "hooks/", "/ad/", "/", "/invite/"])
def test_csrf_exempt_prefix_validation(tmp_path, bad):
    if bad == "/ad/":
        make_app(tmp_path, config={"csrf_exempt_prefixes": [bad]})  # not a protected segment: allowed
        return
    with pytest.raises(Exception):
        make_app(tmp_path, config={"csrf_exempt_prefixes": [bad]})


def test_trusted_proxies_from_env_wins_and_validates(tmp_path):
    app, fd = make_app(tmp_path, env={"FOUNDATION_TRUSTED_PROXIES": "1"})
    assert fd.cfg.trusted_proxies == 1
    c = client(app)
    for i in range(30):
        sign_in(c, f"nobody-{i}", "not-the-password-9999", headers={**HDR, "X-Forwarded-For": f"10.0.0.{i}, 203.0.113.7"})
    assert sign_in(c, "nobody-x", "not-the-password-9999", headers={**HDR, "X-Forwarded-For": "1.1.1.1, 203.0.113.7"}).status_code == 429
    assert make_app(tmp_path, config={"trusted_proxies": 1}, name="b.db")[1].cfg.trusted_proxies == 1
    assert make_app(tmp_path, env={"FOUNDATION_TRUSTED_PROXIES": "0"}, config={"trusted_proxies": 1}, name="c.db")[1].cfg.trusted_proxies == 0
    with pytest.raises(Exception):
        make_app(tmp_path, env={"FOUNDATION_TRUSTED_PROXIES": "many"}, name="d.db")


def test_signin_attempt_is_counted_before_hashing(env):
    from foundation import passwords
    app, fd = env
    seen = []
    real = passwords._scrypt

    def spy(*a, **kw):
        seen.append(fd.throttle.count("addr", "testclient"))  # what the counters say while a hash runs
        return real(*a, **kw)
    passwords._scrypt = spy
    try:
        sign_in(client(app), "admin", "not-the-password-9999")
    finally:
        passwords._scrypt = real
    assert seen == [1]


def test_successful_signin_does_not_use_up_address_budget(env):
    app, fd = env
    c = client(app)
    for _ in range(40):
        assert sign_in(c, "admin", ADMIN_PW).status_code == 303
    assert fd.throttle.count("addr", "testclient") == 0


def test_signin_across_a_minute_boundary_leaves_no_count(env, monkeypatch):
    """The undo hits the bucket the attempt went into, even when the minute rolls over during the sign-in."""
    from foundation import auth as fauth
    app, fd = env
    t = (fd.now() // 60) * 60 + 59
    fd.now = lambda: t
    real_verify = fauth.verify_password

    def verify_then_roll(*a, **k):
        ok = real_verify(*a, **k)
        fd.now = lambda: t + 2  # next minute bucket
        return ok

    monkeypatch.setattr(fauth, "verify_password", verify_then_roll)
    assert sign_in(client(app), "admin", ADMIN_PW).status_code == 303
    assert fd.throttle.count("addr", "testclient") == 0


def test_hash_slot_timeout_answers_503(env, monkeypatch):
    from foundation import passwords
    app, fd = env
    monkeypatch.setattr(passwords, "HASH_WAIT_S", 0.05)
    held = [passwords._sem.acquire() for _ in range(2)]
    try:
        r = sign_in(client(app), "admin", ADMIN_PW)
    finally:
        for _ in held:
            passwords._sem.release()
    assert r.status_code == 503 and r.headers["retry-after"] == "5"
    assert fd.throttle.count("addr", "testclient") == 0 and fd.throttle.count("acct", hashlib.sha256(b"admin").hexdigest()[:32]) == 0
    assert sign_in(client(app), "admin", ADMIN_PW).status_code == 303


def test_csrf_proxy_scheme_only_trusted_when_configured(tmp_path):
    app, _ = make_app(tmp_path, config={"trusted_proxies": 1})
    c = client(app)
    # request arrives as https already in the test client; an http Origin must still fail
    assert c.post("/login", data={"username": "x", "password": "y"}, headers={"Origin": "http://testserver"}).status_code == 403


# next= ---------------------------------------------------------------------------------------------
@pytest.mark.parametrize("bad", ["//x", "/\\x", "/\tx", "%2F%2Fx", "https://x", "/%5Cx", "/%09x", "javascript:alert(1)", "/%252F%252Fx", "///x"])
def test_next_open_redirect_vectors(env, bad):
    app, _ = env
    c = client(app)
    r = sign_in(c, "admin", ADMIN_PW, next_=bad)
    assert r.status_code == 303
    assert r.headers["location"] in ("/account", "/")  # never the attacker's value


def test_next_relative_path_is_kept(env):
    app, _ = env
    a = admin_client(app)
    create_user(a, "carol")
    c = client(app)
    sign_in(c, "carol", USER_PW)
    c.post("/account/password", data={"current_password": USER_PW, "new_password": USER_PW + "x"}, headers=HDR)
    c2 = client(app)
    r = sign_in(c2, "carol", USER_PW + "x", next_="/page?a=1")
    assert r.headers["location"] == "/page?a=1"


def test_safe_next_unit():
    from foundation.util import safe_next
    assert safe_next("/a/b?c=d") == "/a/b?c=d"
    assert safe_next(None) == "/" and safe_next("") == "/" and safe_next("x") == "/"
    assert safe_next("/" + "a" * 600) == "/"


# throttles -------------------------------------------------------------------------------------------
def test_account_throttle_locks_after_ten_failures_and_blocks_before_hashing(env):
    app, fd = env
    c = client(app)
    for _ in range(10):
        assert sign_in(c, "admin", "not-the-password-9999").status_code == 401
    r = sign_in(c, "admin", ADMIN_PW)  # even the right password is refused now
    assert r.status_code == 429
    assert any(a.action == "signin_blocked" for a in fd.audit.page(0))


def test_failed_signin_counts_aggregate_per_minute(env):
    app, fd = env
    c = client(app)
    for _ in range(5):
        sign_in(c, "nobody-here", "not-the-password-9999")
    failed = [a for a in fd.audit.page(0) if a.action == "signin_failed"]
    assert len(failed) == 1 and failed[0].n == 5
    assert failed[0].target.startswith("h:") and "nobody" not in failed[0].target and failed[0].actor == ""


def test_address_throttle_trusted_proxies_zero_ignores_header(env):
    app, _ = env
    c = client(app)
    for i in range(30):  # 30 different names from one socket peer; the header says otherwise
        sign_in(c, f"nobody-{i}", "not-the-password-9999", headers={**HDR, "X-Forwarded-For": f"10.0.0.{i}"})
    r = sign_in(c, "nobody-x", "not-the-password-9999", headers={**HDR, "X-Forwarded-For": "10.9.9.9"})
    assert r.status_code == 429


def test_address_throttle_trusted_proxies_one_uses_rightmost_hop(tmp_path):
    app, _ = make_app(tmp_path, config={"trusted_proxies": 1})
    c = client(app)
    for i in range(30):  # attacker spoofs the leftmost hop; the proxy appends the real one
        sign_in(c, f"nobody-{i}", "not-the-password-9999", headers={**HDR, "X-Forwarded-For": f"10.0.0.{i}, 203.0.113.7"})
    blocked = sign_in(c, "nobody-x", "not-the-password-9999", headers={**HDR, "X-Forwarded-For": "10.1.1.1, 203.0.113.7"})
    other = sign_in(c, "nobody-x", "not-the-password-9999", headers={**HDR, "X-Forwarded-For": "10.1.1.1, 203.0.113.8"})
    assert blocked.status_code == 429
    assert other.status_code == 401


def test_throttle_window_expires(env):
    app, fd = env
    c = client(app)
    for _ in range(10):
        sign_in(c, "admin", "not-the-password-9999")
    assert sign_in(c, "admin", ADMIN_PW).status_code == 429
    base = fd.now()
    fd.now = lambda: base + 1000
    assert sign_in(c, "admin", ADMIN_PW).status_code == 303


# sign-up policies --------------------------------------------------------------------------------------
def test_signup_closed_by_default(env):
    app, fd = env
    c = client(app)
    assert c.get("/signup").status_code == 404
    assert c.post("/signup", data={"username": "dave", "password": USER_PW}, headers=HDR).status_code == 404
    assert [u.username for u in rows(fd, D.users)] == ["admin"]


def test_signup_open_creates_plain_user_and_ignores_role(tmp_path):
    app, fd = make_app(tmp_path, config={"signup": "open", "roles": ["editor"]})
    c = client(app)
    r = c.post("/signup", data={"username": "Dave", "password": USER_PW, "role": "admin"}, headers=HDR)
    assert r.status_code == 303
    u = [x for x in rows(fd, D.users) if x.username == "dave"][0]
    assert u.role == "user" and not u.must_change
    assert c.get("/api/me").json() == {"u": "dave", "role": "user"}


@pytest.mark.parametrize("name", ["admin", "ADMIN", "fd-platform-test", "editor", "ab"])
def test_signup_reserved_and_invalid_names_share_one_message(tmp_path, name):
    app, fd = make_app(tmp_path, config={"signup": "open", "roles": ["editor"]})
    r = client(app).post("/signup", data={"username": name, "password": USER_PW}, headers=HDR)
    assert r.status_code == 422 and "can&#x27;t be used" in r.text
    assert "That username can&#x27;t be used." in client(app).post("/signup", data={"username": "admin", "password": USER_PW}, headers=HDR).text


def test_signup_rejects_short_password_and_per_address_limit(tmp_path):
    app, _ = make_app(tmp_path, config={"signup": "open"})
    c = client(app)
    assert c.post("/signup", data={"username": "erin", "password": "short"}, headers=HDR).status_code == 422
    for i in range(4):
        c.post("/signup", data={"username": f"user{i}x", "password": USER_PW}, headers=HDR)
    assert c.post("/signup", data={"username": "last-one", "password": USER_PW}, headers=HDR).status_code == 429


def test_signup_invite_policy_has_no_open_signup(tmp_path):
    app, _ = make_app(tmp_path, config={"signup": "invite"})
    assert client(app).get("/signup").status_code == 404


def test_config_validation(tmp_path):
    with pytest.raises(Exception):
        make_app(tmp_path, config={"signup": "wide-open"})
    with pytest.raises(Exception):
        make_app(tmp_path, config={"roles": [f"r{i}" for i in range(9)]})
    with pytest.raises(Exception):
        make_app(tmp_path, config={"trusted_proxies": -1}, name="b.db")


# must-change, kill sessions -------------------------------------------------------------------------------
def test_must_change_blocks_every_require_user_route(env):
    app, _ = env
    c = client(app)
    sign_in(c, "admin", ADMIN_PW)
    assert c.get("/api/me").status_code == 403
    assert c.get("/api/me").json() == {"detail": "password_change_required"}
    r = c.get("/page")
    assert r.status_code == 303 and r.headers["location"] == "/account"
    assert c.get("/editors").status_code == 303
    assert c.post("/api/things", headers=HDR).status_code == 403
    assert c.get("/admin").status_code == 303
    assert c.get("/account").status_code == 200  # the change form itself works


def test_password_change_kills_other_sessions_and_keeps_this_one(env):
    app, _ = env
    a = admin_client(app)
    other = client(app)
    sign_in(other, "admin", ADMIN_NEW)
    assert other.get("/api/me").status_code == 200
    r = a.post("/account/password", data={"current_password": ADMIN_NEW, "new_password": "not-the-password-4444"}, headers=HDR)
    assert r.status_code == 303
    assert other.get("/api/me").status_code == 401
    assert a.get("/api/me").status_code == 200


def test_password_change_needs_current_password(env):
    app, _ = env
    a = admin_client(app)
    r = a.post("/account/password", data={"current_password": "not-the-password-9999", "new_password": "not-the-password-4444"}, headers=HDR)
    assert r.status_code == 403
    assert a.post("/account/password", data={"current_password": ADMIN_NEW, "new_password": "short"}, headers=HDR).status_code == 422


def test_signout_others(env):
    app, _ = env
    a = admin_client(app)
    other = client(app)
    sign_in(other, "admin", ADMIN_NEW)
    assert a.post("/account/signout-others", headers=HDR).status_code == 200
    assert other.get("/api/me").status_code == 401
    assert a.get("/api/me").status_code == 200


def test_anonymous_account_routes(env):
    app, _ = env
    c = client(app)
    assert c.get("/account").status_code == 303
    assert c.post("/account/password", data={}, headers=HDR).status_code == 303
    assert c.post("/account/signout-others", headers=HDR).status_code == 303


# roles --------------------------------------------------------------------------------------------------------
def test_require_role_checks(tmp_path):
    app, _ = make_app(tmp_path, config={"roles": ["editor"]})
    a = admin_client(app)
    create_user(a, "eddie", role="editor")
    create_user(a, "plain", role="user")
    ed = client(app)
    sign_in(ed, "eddie", USER_PW)
    ed.post("/account/password", data={"current_password": USER_PW, "new_password": USER_PW + "x"}, headers=HDR)
    pl = client(app)
    sign_in(pl, "plain", USER_PW)
    pl.post("/account/password", data={"current_password": USER_PW, "new_password": USER_PW + "x"}, headers=HDR)
    assert ed.get("/editors").status_code == 200
    assert pl.get("/editors").status_code == 403
    assert a.get("/editors").status_code == 200  # admin passes every role check
    assert client(app).get("/editors").status_code == 303


def test_health_is_public_and_empty_of_data(env):
    app, _ = env
    r = client(app).get("/__foundation/health")
    assert r.status_code == 200 and r.text == "ok"


def test_pages_escape_user_content_and_set_headers(tmp_path):
    from foundation.pages import tag
    assert str(tag("td", "<script>alert(1)</script>", title='"x"')) == '<td title="&quot;x&quot;">&lt;script&gt;alert(1)&lt;/script&gt;</td>'
    app, fd = make_app(tmp_path)
    a = admin_client(app)
    r = a.get("/admin")
    assert "default-src 'self'" in r.headers["content-security-policy"] and "frame-ancestors 'none'" in r.headers["content-security-policy"]
    assert "<script" not in r.text


def test_throttle_fails_closed_when_the_counter_write_fails(env, monkeypatch, caplog):
    """K219: a failed counter write is treated as over the limit, so sign-in answers the throttled response."""
    app, fd = env
    c = client(app)

    def boom(*a, **k):
        raise RuntimeError("disk full")

    monkeypatch.setattr(fd.db.engine, "begin", boom)
    assert fd.throttle.hit("addr", "x") is None
    assert fd.throttle.reserve("addr", "x", 1000) is None
    monkeypatch.undo()
    monkeypatch.setattr(type(fd.throttle), "hit", lambda self, scope, ident: None)
    r = sign_in(c, "admin", ADMIN_PW)  # even the right password is refused
    assert r.status_code == 429
    assert any(a.action == "signin_blocked" for a in fd.audit.page(0))
