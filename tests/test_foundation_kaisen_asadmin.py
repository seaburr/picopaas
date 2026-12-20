"""F2: http_request(as_admin=true): the worker signs in as the platform test account for the builder (design 10.2 item 4)."""
import json

import pytest

from app import config
from app.kaisen import appfoundation, httptool
from app.kaisen.llm import FakeModelClient, reply, tool_use
from app.kaisen.models import KaisenBuild, KaisenRun
from app.kaisen.paths import ToolError
from tests.foundation_kaisen_support import FD_MANIFEST
from tests.kaisen_helpers import FakeRuntime, db
from tests.test_kaisen_harness import http_texts
from tests.test_kaisen_worker import env, go, start, write  # noqa: F401 (env is a fixture)

SESSION = "sess-" + "Zq7Lm2Xa9Pw4Rt6Y"
CSRF = "csrf-" + "Hb3Nk8Vd5Jc1Se0U"
TEST_USER = appfoundation.TEST_USERNAME
MANIFEST = json.dumps(FD_MANIFEST)


def answer_factory(rt, *, login_status=303, cookies=True, admin_body=None):
    """A fake foundation app: POST /login answers like the library does, /admin needs the session cookie."""
    def answer(method, url):
        req = rt.requests[-1]
        path = "/" + url.split("/", 3)[3]
        if method == "POST" and path == "/login":
            hdr = [f"__Host-session={SESSION}; Path=/; Secure; HttpOnly; SameSite=Lax"] if cookies else []
            if cookies and login_status == 303:
                hdr.append(f"csrf={CSRF}; Path=/")
            return login_status, {"location": "/account", "set-cookie": hdr}, b"signed in" if login_status == 303 else b"no"
        has = f"__Host-session={SESSION}" in (req[3].get("Cookie") or "")
        if path == "/admin":
            body = admin_body or f"admin page, your session is {SESSION} and token {CSRF}"
            return (200, {"content-type": "text/html"}, body.encode()) if has else (303, {"location": "/login"}, b"")
        return 200, {"content-type": "text/plain"}, f"{method} {path} cookie={'yes' if has else 'no'}".encode()
    return answer


def deploy_then(env, rt, *steps, manifest=MANIFEST):
    start(env)
    script = [reply(write("kaisen.json", manifest), write("main.py", "x = 1\n")), reply(tool_use("deploy_preview", {}))]
    script += [reply(*s) if isinstance(s, (list, tuple)) else reply(s) for s in steps]
    script += [reply(tool_use("finish", {"summary": "done"}))]
    model = FakeModelClient(script)
    go(model, rt)
    return model


def test_as_admin_signs_in_once_and_reuses_the_session(env):
    rt = FakeRuntime()
    rt.answer = answer_factory(rt)
    admin = {"method": "GET", "path": "/admin", "as_admin": True}
    model = deploy_then(env, rt, tool_use("http_request", admin), tool_use("http_request", {"method": "GET", "path": "/admin"}))
    t1, t2 = http_texts(model)[:2]
    assert "HTTP 200" in t1 and "admin page" in t1 and "HTTP 200" in t2  # second call: same step, jar reused, no sign-in
    posts = [r for r in rt.requests if r[0] == "POST"]
    assert len(posts) == 1
    method, url, body, headers = posts[0]
    assert url.endswith("/login") and url.startswith("https://")
    from app import crypto
    from app.kaisen.models import KaisenSecret
    pw = crypto.decrypt(db().query(KaisenSecret).filter_by(name=config.KAISEN_FOUNDATION_TEST_SECRET).one().value_enc) \
        if db().query(KaisenSecret).filter_by(name=config.KAISEN_FOUNDATION_TEST_SECRET).count() else None
    host = url.split("/")[2]
    assert headers["Origin"] == f"https://{host}"
    assert f"username={TEST_USER}" in body.decode() and "next" not in body.decode()
    if pw:
        assert f"password={pw}" in body.decode()


def test_the_model_never_sees_the_password_or_any_cookie_value(env):
    rt = FakeRuntime()
    rt.answer = answer_factory(rt)
    model = deploy_then(env, rt, tool_use("http_request", {"method": "GET", "path": "/admin", "as_admin": True}),
                        tool_use("http_request", {"method": "GET", "path": "/x"}))
    everything = json.dumps(model.calls, default=str)
    assert SESSION not in everything and CSRF not in everything  # echoed by the app, redacted in this step
    t1 = http_texts(model)[0]
    assert "[REDACTED" in t1.upper() and "__Host-session" in t1  # names only
    from app.kaisen.models import KaisenSecret
    from app import crypto
    row = db().query(KaisenSecret).filter_by(name=config.KAISEN_FOUNDATION_TEST_SECRET).one()
    assert crypto.decrypt(row.value_enc) not in everything


def test_a_failed_sign_in_says_so_plainly_and_is_not_retried(env):
    rt = FakeRuntime()
    rt.answer = answer_factory(rt, login_status=401)
    call = {"method": "GET", "path": "/admin", "as_admin": True}
    model = deploy_then(env, rt, tool_use("http_request", call), tool_use("http_request", call))
    t1, t2 = http_texts(model)[:2]
    assert "admin sign-in failed (HTTP 401)" in t1 and "not retried" in t1
    assert "already failed in this step and is not retried" in t2
    assert len([r for r in rt.requests if r[0] == "POST"]) == 1  # one attempt, no loop
    assert not [r for r in rt.requests if r[1].endswith("/admin")]  # the request itself never went out


def test_a_sign_in_without_a_cookie_is_a_failure(env):
    rt = FakeRuntime()
    rt.answer = answer_factory(rt, cookies=False)
    model = deploy_then(env, rt, tool_use("http_request", {"method": "GET", "path": "/admin", "as_admin": True}))
    assert "admin sign-in failed (HTTP 303)" in http_texts(model)[0]


def test_redirects_are_not_followed_and_next_is_ignored(env):
    rt = FakeRuntime()
    rt.answer = answer_factory(rt)
    model = deploy_then(env, rt, tool_use("http_request", {"method": "GET", "path": "/admin?next=//evil.example", "as_admin": True}))
    login = [r for r in rt.requests if r[0] == "POST"][0]
    assert "evil.example" not in login[1] and login[1].endswith("/login")
    assert login[1].endswith("/login") and "next" not in login[2].decode()
    assert http_texts(model)[0].startswith("(signed in as the platform test admin")


def test_the_host_comes_from_the_live_app_only(env):
    rt = FakeRuntime()
    rt.answer = answer_factory(rt)
    deploy_then(env, rt, tool_use("http_request", {"method": "GET", "path": "/admin", "as_admin": True,
                                                    "host": "evil.example", "url": "https://evil.example/login"}))
    assert {r[1].split("/")[2] for r in rt.requests} == {rt.requests[0][1].split("/")[2]}
    assert all("evil.example" not in r[1] for r in rt.requests)


def test_it_counts_against_the_per_step_budget(env, monkeypatch):
    monkeypatch.setattr(config, "KAISEN_HTTP_MAX_PER_STEP", 2)
    rt = FakeRuntime()
    rt.answer = answer_factory(rt)
    call = {"method": "GET", "path": "/admin", "as_admin": True}
    model = deploy_then(env, rt, tool_use("http_request", call), tool_use("http_request", {"method": "GET", "path": "/a"}),
                        tool_use("http_request", {"method": "GET", "path": "/b"}))
    texts = http_texts(model)
    assert "HTTP 200" in texts[0] and "HTTP 200" in texts[1] and "HTTP request limit reached" in texts[2]


def test_a_second_as_admin_in_a_step_reuses_the_session_and_never_signs_in_again(env):
    rt = FakeRuntime()
    rt.answer = answer_factory(rt)
    call = {"method": "GET", "path": "/admin", "as_admin": True}
    model = deploy_then(env, rt, tool_use("http_request", call), tool_use("http_request", call))
    assert "HTTP 200" in http_texts(model)[1] and len([r for r in rt.requests if r[0] == "POST"]) == 1


def test_as_admin_after_reset_cookies_does_not_sign_in_a_second_time(env):
    rt = FakeRuntime()
    rt.answer = answer_factory(rt)
    call = {"method": "GET", "path": "/admin", "as_admin": True}
    model = deploy_then(env, rt, tool_use("http_request", call),
                        tool_use("http_request", {"method": "GET", "path": "/admin", "reset_cookies": True}),
                        tool_use("http_request", call))
    texts = http_texts(model)
    assert "HTTP 303" in texts[1] and "signs in once per step" in texts[2]
    assert len([r for r in rt.requests if r[0] == "POST"]) == 1


def test_later_post_calls_carry_a_same_origin_header_while_signed_in(env):
    rt = FakeRuntime()
    rt.answer = answer_factory(rt)
    deploy_then(env, rt, tool_use("http_request", {"method": "GET", "path": "/admin", "as_admin": True}),
                tool_use("http_request", {"method": "POST", "path": "/admin/things", "body": "a=1"}))
    last = [r for r in rt.requests if r[1].endswith("/admin/things")][0]
    assert last[3]["Origin"].startswith("https://") and "__Host-session" in last[3]["Cookie"]


def test_as_admin_must_be_a_boolean_and_not_combined_with_reset(env):
    rt = FakeRuntime()
    rt.answer = answer_factory(rt)
    model = deploy_then(env, rt, tool_use("http_request", {"method": "GET", "path": "/admin", "as_admin": "yes"}),
                        tool_use("http_request", {"method": "GET", "path": "/admin", "as_admin": True, "reset_cookies": True}))
    t1, t2 = http_texts(model)[:2]
    assert "'as_admin' must be true or false" in t1 and "either as_admin or reset_cookies" in t2
    assert [r for r in rt.requests if r[0] == "POST"] == []


def test_a_new_step_starts_logged_out(env):
    rt = FakeRuntime()
    rt.answer = answer_factory(rt)
    deploy_then(env, rt, tool_use("http_request", {"method": "GET", "path": "/admin", "as_admin": True}))
    jar = httptool.CookieJar()
    assert jar.admin is None and jar.admin_names == set() and jar.redact == set()


# ---- not available ----------------------------------------------------------------------------------------------

def test_without_the_foundation_as_admin_is_refused_and_nothing_is_sent(env):
    rt = FakeRuntime()
    rt.answer = answer_factory(rt)
    model = deploy_then(env, rt, tool_use("http_request", {"method": "GET", "path": "/admin", "as_admin": True}),
                        manifest='{"runtime": "static"}')
    assert 'only available for a build whose kaisen.json has a "foundation" key' in http_texts(model)[0]
    assert [r for r in rt.requests if r[0] == "POST"] == []


def test_a_web_used_build_has_no_test_account(env):
    rt = FakeRuntime()
    rt.answer = answer_factory(rt)
    env.admin.put("/admin/settings", json={"settings": {"kaisen_web_blocked_with_app_credentials": False}})
    start(env)
    s = db()
    s.get(KaisenBuild, env.bid).used_web = True
    s.commit()
    script = [reply(write("kaisen.json", MANIFEST), write("main.py", "x = 1\n")), reply(tool_use("deploy_preview", {})),
              reply(tool_use("http_request", {"method": "GET", "path": "/admin", "as_admin": True})),
              reply(tool_use("finish", {"summary": "done"}))]
    model = FakeModelClient(script)
    go(model, rt)
    assert "used web access" in http_texts(model)[0]
    assert [r for r in rt.requests if r[0] == "POST"] == []


def test_before_the_first_deploy_there_is_no_preview_and_no_password(env):
    start(env)
    model = FakeModelClient([reply(write("kaisen.json", MANIFEST)),
                             reply(tool_use("http_request", {"method": "GET", "path": "/admin", "as_admin": True})),
                             reply(tool_use("finish", {"summary": "done"}))])
    go(model, FakeRuntime())
    assert "No preview is running" in model.calls[2][-1]["content"][0]["content"]


# ---- the reviewer ------------------------------------------------------------------------------------------------

def _run(env):
    return db().query(KaisenRun).filter_by(build_id=env.bid).first()


def _live_foundation_preview(env, rt):
    start(env)
    deploy_then_script = FakeModelClient([reply(write("kaisen.json", MANIFEST), write("main.py", "x = 1\n")),
                                          reply(tool_use("deploy_preview", {})), reply(tool_use("finish", {"summary": "ok"}))])
    go(deploy_then_script, rt)


def test_the_reviewer_cannot_use_as_admin(env):
    rt = FakeRuntime()
    rt.answer = answer_factory(rt)
    _live_foundation_preview(env, rt)
    n = len(rt.requests)
    with pytest.raises(ToolError, match="builder only"):
        httptool.perform(db(), _run(env), rt, httptool.ReviewerInput({"method": "GET", "path": "/admin", "as_admin": True}),
                         httptool.CookieJar())
    assert len(rt.requests) == n


def test_the_reviewer_does_not_inherit_the_admin_session_from_the_shared_jar(env):
    rt = FakeRuntime()
    rt.answer = answer_factory(rt)
    _live_foundation_preview(env, rt)
    jar = httptool.CookieJar()
    out = httptool.perform(db(), _run(env), rt, {"method": "GET", "path": "/admin", "as_admin": True}, jar)
    assert "HTTP 200" in out and SESSION not in out
    rt.requests.clear()
    out = httptool.perform(db(), _run(env), rt, httptool.ReviewerInput({"method": "GET", "path": "/admin"}), jar)
    assert "Cookie" not in rt.requests[0][3] and "HTTP 303" in out and SESSION not in out
    assert "Cookie" in (httptool.perform(db(), _run(env), rt, {"method": "GET", "path": "/admin"}, jar) and rt.requests[-1][3])


def test_as_admin_needs_a_jar(env):
    rt = FakeRuntime()
    rt.answer = answer_factory(rt)
    _live_foundation_preview(env, rt)
    with pytest.raises(ToolError, match="builder only"):
        httptool.perform(db(), _run(env), rt, {"method": "GET", "path": "/admin", "as_admin": True}, None)


def test_the_tool_description_names_as_admin():
    from app.kaisen import llm
    t = next(t for t in llm.TOOLS if t["name"] == "http_request")
    assert "as_admin" in t["input_schema"]["properties"] and "as_admin" in t["description"]
