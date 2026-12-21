"""Sign-in pages and the dependencies the app uses: current_user, require_user, require_role."""
from __future__ import annotations

from typing import Any, Callable
from urllib.parse import parse_qsl, quote

from fastapi import APIRouter, HTTPException, Request
from starlette.concurrency import run_in_threadpool
from starlette.responses import JSONResponse, RedirectResponse, Response

from . import config as C
from .pages import STYLE, Safe, button, field, form, tag
from .passwords import Busy, dummy_hash, hash_password, verify_password
from .service import LimitReached, NameTaken, User
from .util import client_addr, is_reserved, norm_username, safe_next, sha256_hex, wants_json

_UNSET = object()


class AuthRequired(Exception):
    """Raised by require_user; the handler turns it into a redirect (HTML) or 401/403 (API)."""

    def __init__(self, kind: str):
        self.kind = kind  # login | change


def _fd(request: Request):
    return request.app.state.foundation


def current_user(request: Request) -> User | None:
    """The signed-in user or None. Doesn't enforce the must-change-password flag."""
    cached = getattr(request.state, "_fd_user", _UNSET)
    if cached is _UNSET:
        cached = _fd(request).auth.lookup(request.cookies.get(C.SESSION_COOKIE))
        request.state._fd_user = cached
    return cached


def require_user(request: Request) -> User:
    """Dependency: a signed-in user who has already replaced a temporary password."""
    u = current_user(request)
    if u is None:
        raise AuthRequired("login")
    if u.must_change:
        raise AuthRequired("change")
    return u


def require_role(*roles: str) -> Callable[[Request], User]:
    """Dependency factory: the user needs one of the roles (admin always passes)."""
    def dep(request: Request) -> User:
        u = require_user(request)
        if u.role != "admin" and u.role not in roles:
            raise HTTPException(status_code=403, detail="forbidden")
        return u
    return dep


def auth_required_handler(request: Request, exc: AuthRequired) -> Response:
    if exc.kind == "login":
        if wants_json(request):
            return JSONResponse({"detail": "not_authenticated"}, status_code=401)
        here = request.url.path + (f"?{request.url.query}" if request.url.query else "")
        return RedirectResponse(f"/login?next={quote(safe_next(here), safe='/')}", status_code=303)
    if wants_json(request):
        return JSONResponse({"detail": "password_change_required"}, status_code=403)
    return RedirectResponse("/account", status_code=303)


async def read_form(request: Request) -> dict[str, str]:
    cl = request.headers.get("content-length", "")
    if cl.isdigit() and int(cl) > C.MAX_FORM_BYTES:
        raise HTTPException(status_code=413, detail="form too large")
    body = await request.body()
    if len(body) > C.MAX_FORM_BYTES:
        raise HTTPException(status_code=413, detail="form too large")
    if not request.headers.get("content-type", "").startswith("application/x-www-form-urlencoded"):
        return {}
    return dict(parse_qsl(body.decode("utf-8", "replace"), keep_blank_values=True, max_num_fields=50))


def endpoint(fn: Callable[..., Any], with_form: bool = False):
    """Wrap a sync handler: the form is parsed here, the work (DB, scrypt) runs in the thread pool."""
    def busy(request: Request) -> Response:
        resp = _fd(request).page("Try again", tag("p", "The server is busy. Try again in a moment."), status=503)
        resp.headers["Retry-After"] = "5"
        return resp

    if with_form:
        async def ep_form(request: Request):
            data = await read_form(request)
            try:
                return await run_in_threadpool(fn, request, data)
            except Busy:
                return busy(request)
        return ep_form

    async def ep(request: Request):
        try:
            return await run_in_threadpool(fn, request)
        except Busy:
            return busy(request)
    return ep


def password_problem(pw: str) -> str | None:
    if not isinstance(pw, str) or not C.PASSWORD_MIN <= len(pw) <= C.PASSWORD_MAX:
        return f"Passwords are {C.PASSWORD_MIN} to {C.PASSWORD_MAX} characters."
    return None


def build_router(fd) -> APIRouter:
    r = APIRouter()
    tp = fd.cfg.trusted_proxies

    def addr_of(request: Request) -> str:
        return client_addr(request, tp)

    def set_cookie(resp: Response, raw: str) -> Response:
        resp.set_cookie(C.SESSION_COOKIE, raw, max_age=C.SESSION_ABS_S, path="/", secure=True, httponly=True,
                        samesite="lax")
        return resp

    def sign_out_cookie(resp: Response) -> Response:
        resp.delete_cookie(C.SESSION_COOKIE, path="/", secure=True, httponly=True, samesite="lax")
        return resp

    def msg(text: str | None) -> Safe | str:
        return tag("p", text, class_="fd-error", role="alert") if text else ""

    def not_found(request: Request) -> Response:
        return fd.page("Not found", tag("p", "This page or link isn't available."), status=404, no_referrer=True)

    # health and style --------------------------------------------------------------------------
    def health(request: Request):
        return Response("ok", media_type="text/plain")

    def style(request: Request):
        return Response(STYLE, media_type="text/css", headers={"Cache-Control": "public, max-age=3600"})

    r.add_api_route("/__foundation/health", health, methods=["GET"], include_in_schema=False)
    r.add_api_route("/__foundation/style.css", style, methods=["GET"], include_in_schema=False)

    # sign in / out -----------------------------------------------------------------------------
    def login_body(nxt: str, error: str | None = None) -> Safe:
        parts = [msg(error), form("/login",
                                  field("Username", "username", autocomplete="username", required=True),
                                  field("Password", "password", "password", autocomplete="current-password", required=True),
                                  tag("input", type="hidden", name="next", value=nxt), button("Sign in"))]
        if fd.cfg.signup == "open":
            parts.append(tag("p", tag("a", "Create an account", href="/signup")))
        return tag("div", *parts)

    def login_get(request: Request):
        return fd.page("Sign in", login_body(safe_next(request.query_params.get("next"))))

    def login_post(request: Request, data: dict[str, str]):
        addr = addr_of(request)
        nxt = safe_next(data.get("next"))
        th = fd.throttle
        # the attempt is counted before any hashing, so a parallel burst can't all pass the check
        ab = th.reserve("addr", addr, C.ADDRESS_FAIL_LIMIT)
        if ab is None:
            fd.audit.record("signin_blocked", addr=addr)
            return fd.page("Sign in", login_body(nxt, "Too many attempts. Try again later."), status=429)
        raw_name = str(data.get("username", ""))[:64]
        name = norm_username(raw_name)
        row = None
        if name:
            with fd.db.engine.connect() as conn:
                row = fd.auth.get_by_name(conn, name)
        key = sha256_hex(name or raw_name)[:32]
        exempt = bool(row and row.is_test)  # the platform test account: no account lock, still address-limited
        kb = None if exempt else th.reserve("acct", key, C.ACCOUNT_FAIL_LIMIT)
        if not exempt and kb is None:
            th.unhit("addr", addr, ab)
            fd.audit.record("signin_blocked", target="h:" + key[:12], addr=addr)
            return fd.page("Sign in", login_body(nxt, "Too many attempts. Try again later."), status=429)
        try:
            ok = verify_password(str(data.get("password", "")), row.pw_hash if row else dummy_hash())
        except Busy:
            th.unhit("addr", addr, ab)
            th.unhit("acct", key, kb)
            raise
        if not (ok and row is not None and not row.disabled):
            fd.audit.record("signin_failed", target="h:" + key[:12], addr=addr)
            return fd.page("Sign in", login_body(nxt, "Wrong username or password."), status=401)
        th.unhit("addr", addr, ab)  # a success doesn't count against the address
        if not exempt:
            th.clear("acct", key)
        with fd.db.engine.begin() as conn:
            raw, _csrf = fd.auth.start_session(conn, row.id, request.cookies.get(C.SESSION_COOKIE))
        fd.audit.record("signin_ok", actor=row.username, addr=addr)
        return set_cookie(RedirectResponse("/account" if row.must_change else nxt, status_code=303), raw)

    def logout(request: Request, data: dict[str, str]):
        raw = request.cookies.get(C.SESSION_COOKIE)
        u = current_user(request)
        if raw:
            fd.auth.end_session(raw)
        if u:
            fd.audit.record("signout", actor=u.username, addr=addr_of(request))
        return sign_out_cookie(RedirectResponse("/login", status_code=303))

    r.add_api_route("/login", endpoint(login_get), methods=["GET"], include_in_schema=False)
    r.add_api_route("/login", endpoint(login_post, True), methods=["POST"], include_in_schema=False)
    r.add_api_route("/logout", endpoint(logout, True), methods=["POST"], include_in_schema=False)

    # shared create-account flow (signup, invite) -------------------------------------------------
    def account_form(action: str, error: str | None, button_label: str) -> Safe:
        return tag("div", msg(error), form(action,
                   field("Username", "username", autocomplete="username", required=True),
                   field("Password", "password", "password", autocomplete="new-password", required=True,
                         minlength=C.PASSWORD_MIN),
                   button(button_label)))

    def check_new_account(data: dict[str, str]) -> tuple[str | None, str | None]:
        name = norm_username(data.get("username"))
        if name is None or is_reserved(name, fd.cfg.valid_roles):
            return None, "That username can't be used."
        return name, password_problem(str(data.get("password", "")))

    # sign-up -------------------------------------------------------------------------------------
    def signup_get(request: Request):
        if fd.cfg.signup != "open":
            return not_found(request)
        return fd.page("Create an account", account_form("/signup", None, "Create account"))

    def signup_post(request: Request, data: dict[str, str]):
        if fd.cfg.signup != "open":
            return not_found(request)
        addr = addr_of(request)
        if fd.throttle.count("signup", addr) >= C.SIGNUP_ADDR_LIMIT:
            fd.audit.record("signup_blocked", addr=addr)
            return fd.page("Create an account", account_form("/signup", "Too many sign-ups. Try again later.", "Create account"), status=429)
        fd.throttle.hit("signup", addr)
        name, problem = check_new_account(data)  # the role is never read from the request
        if name is None or problem:
            return fd.page("Create an account", account_form("/signup", problem or "That username can't be used.", "Create account"), status=422)
        h = hash_password(data["password"])
        try:
            with fd.db.engine.begin() as conn:
                uid = fd.auth.create_user(conn, name, h, C.DEFAULT_SIGNUP_ROLE)
                raw, _c = fd.auth.start_session(conn, uid, request.cookies.get(C.SESSION_COOKIE))
        except (NameTaken, LimitReached):
            return fd.page("Create an account", account_form("/signup", "That username can't be used.", "Create account"), status=422)
        fd.audit.record("signup", actor=name, addr=addr)
        return set_cookie(RedirectResponse("/", status_code=303), raw)

    r.add_api_route("/signup", endpoint(signup_get), methods=["GET"], include_in_schema=False)
    r.add_api_route("/signup", endpoint(signup_post, True), methods=["POST"], include_in_schema=False)

    # invites and resets (GET shows a form, only POST consumes) -------------------------------------
    def invite_get(request: Request):
        if fd.auth.peek_token("invite", request.path_params["token"]) is None:
            return not_found(request)
        return fd.page("Accept invitation", account_form(f"/invite/{quote(request.path_params['token'], safe='')}", None, "Create account"), no_referrer=True)

    def invite_post(request: Request, data: dict[str, str]):
        token = request.path_params["token"]
        action = f"/invite/{quote(token, safe='')}"
        addr = addr_of(request)
        if fd.throttle.count("signup", addr) >= C.SIGNUP_ADDR_LIMIT:
            return fd.page("Accept invitation", account_form(action, "Too many attempts. Try again later.", "Create account"), status=429, no_referrer=True)
        fd.throttle.hit("signup", addr)
        if fd.auth.peek_token("invite", token) is None:
            return not_found(request)
        name, problem = check_new_account(data)
        if name is None or problem:
            return fd.page("Accept invitation", account_form(action, problem or "That username can't be used.", "Create account"), status=422, no_referrer=True)
        h = hash_password(data["password"])
        try:
            with fd.db.engine.begin() as conn:
                row = fd.auth.consume_token(conn, "invite", token)
                if row is None:
                    return not_found(request)
                role = row.role if row.role in fd.cfg.valid_roles else C.DEFAULT_SIGNUP_ROLE
                uid = fd.auth.create_user(conn, name, h, role)
                raw, _c = fd.auth.start_session(conn, uid, request.cookies.get(C.SESSION_COOKIE))
        except (NameTaken, LimitReached):  # the whole transaction rolled back: the invite is still unused
            return fd.page("Accept invitation", account_form(action, "That username can't be used.", "Create account"), status=422, no_referrer=True)
        fd.audit.record("invite_used", actor=name, addr=addr)
        resp = set_cookie(RedirectResponse("/", status_code=303), raw)
        resp.headers["Referrer-Policy"] = "no-referrer"
        return resp

    def reset_form(action: str, error: str | None) -> Safe:
        return tag("div", msg(error), form(action, field("New password", "password", "password",
                                                         autocomplete="new-password", required=True,
                                                         minlength=C.PASSWORD_MIN), button("Set password")))

    def reset_get(request: Request):
        token = request.path_params["token"]
        if fd.auth.peek_token("reset", token) is None:
            return not_found(request)
        return fd.page("Set a new password", reset_form(f"/reset/{quote(token, safe='')}", None), no_referrer=True)

    def reset_post(request: Request, data: dict[str, str]):
        token = request.path_params["token"]
        action = f"/reset/{quote(token, safe='')}"
        addr = addr_of(request)
        if fd.throttle.count("signup", addr) >= C.SIGNUP_ADDR_LIMIT:
            return fd.page("Set a new password", reset_form(action, "Too many attempts. Try again later."), status=429, no_referrer=True)
        fd.throttle.hit("signup", addr)
        if fd.auth.peek_token("reset", token) is None:
            return not_found(request)
        problem = password_problem(str(data.get("password", "")))
        if problem:
            return fd.page("Set a new password", reset_form(action, problem), status=422, no_referrer=True)
        h = hash_password(data["password"])
        with fd.db.engine.begin() as conn:
            row = fd.auth.consume_token(conn, "reset", token)
            if row is None or row.user_id is None:
                return not_found(request)
            fd.auth.set_password(conn, row.user_id, h, must_change=False)  # also ends every session
        fd.audit.record("password_reset", target=str(row.user_id), addr=addr)
        resp = RedirectResponse("/login", status_code=303)
        resp.headers["Referrer-Policy"] = "no-referrer"
        return resp

    r.add_api_route("/invite/{token}", endpoint(invite_get), methods=["GET"], include_in_schema=False)
    r.add_api_route("/invite/{token}", endpoint(invite_post, True), methods=["POST"], include_in_schema=False)
    r.add_api_route("/reset/{token}", endpoint(reset_get), methods=["GET"], include_in_schema=False)
    r.add_api_route("/reset/{token}", endpoint(reset_post, True), methods=["POST"], include_in_schema=False)

    # account -------------------------------------------------------------------------------------
    def session_only(request: Request) -> User:
        u = current_user(request)
        if u is None:
            raise AuthRequired("login")
        return u

    def account_body(u: User, error: str | None = None, note: str | None = None) -> Safe:
        return tag("div",
                   tag("p", f"Signed in as {u.username} ({u.role}).", class_="fd-muted"),
                   tag("p", "Choose a new password to continue.") if u.must_change else "",
                   msg(error), tag("p", note) if note else "",
                   form("/account/password",
                        field("Current password", "current_password", "password", autocomplete="current-password", required=True),
                        field("New password", "new_password", "password", autocomplete="new-password", required=True, minlength=C.PASSWORD_MIN),
                        button("Change password")),
                   form("/account/signout-others", button("Sign out other sessions")),
                   form("/logout", button("Sign out")))

    def account_get(request: Request):
        return fd.page("Account", account_body(session_only(request)))

    def account_password(request: Request, data: dict[str, str]):
        u = session_only(request)
        addr = addr_of(request)
        new = str(data.get("new_password", ""))
        problem = password_problem(new)
        if problem:
            return fd.page("Account", account_body(u, problem), status=422)
        if not fd.auth.stepup_ok(u, str(data.get("current_password", "")), addr):
            return fd.page("Account", account_body(u, "The current password is wrong."), status=403)
        if new == data.get("current_password"):
            return fd.page("Account", account_body(u, "Choose a different password."), status=422)
        h = hash_password(new)
        with fd.db.engine.begin() as conn:
            fd.auth.set_password(conn, u.id, h, must_change=False)  # every session of the account ends
            raw, _c = fd.auth.start_session(conn, u.id)
        fd.audit.record("password_changed", actor=u.username, addr=addr)
        return set_cookie(RedirectResponse("/", status_code=303), raw)

    def signout_others(request: Request, data: dict[str, str]):
        u = session_only(request)
        with fd.db.engine.begin() as conn:
            fd.auth.kill_sessions(conn, u.id, keep_session_id=u.session_id)
        fd.audit.record("signout_others", actor=u.username, addr=addr_of(request))
        return fd.page("Account", account_body(u, note="Other sessions were signed out."))

    r.add_api_route("/account", endpoint(account_get), methods=["GET"], include_in_schema=False)
    r.add_api_route("/account/password", endpoint(account_password, True), methods=["POST"], include_in_schema=False)
    r.add_api_route("/account/signout-others", endpoint(signout_others, True), methods=["POST"], include_in_schema=False)
    return r

