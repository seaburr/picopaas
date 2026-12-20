"""Admin portal at /admin (role admin only): users, invites, audit. Telemetry and the data browser plug in later."""
from __future__ import annotations

from fastapi import APIRouter, HTTPException, Request
from sqlalchemy import delete, select, update
from starlette.responses import RedirectResponse, Response

from . import config as C
from . import db as D
from .auth import endpoint, password_problem, require_role
from .csrf import request_origin
from .pages import Safe, button, field, form, select_, table, tag
from .passwords import hash_password
from .service import LimitReached, NameTaken, User
from .util import client_addr, norm_username

require_admin = require_role("admin")


def build_router(fd) -> APIRouter:
    r = APIRouter(prefix="/admin")
    tp = fd.cfg.trusted_proxies
    roles = fd.cfg.valid_roles

    def nav() -> list[tuple[str, str]]:
        return [("Users", "/admin"), ("Invites", "/admin/invites"), ("Audit", "/admin/audit"), *fd.admin_nav,
                ("Account", "/account")]

    def page(title: str, body: object, status: int = 200) -> Response:
        return fd.page(title, body if isinstance(body, Safe) else tag("div", body), status=status, nav=nav(), no_referrer=True)

    def admin(request: Request) -> User:
        return require_admin(request)

    def addr_of(request: Request) -> str:
        return client_addr(request, tp)

    def step_up(request: Request, me: User, data: dict[str, str]) -> bool:
        return fd.auth.stepup_ok(me, str(data.get("admin_password", "")), addr_of(request))

    def stepup_field() -> Safe:
        return field("Your password (to confirm)", "admin_password", "password", autocomplete="current-password", required=True)

    def err(msg: str, status: int = 409) -> Response:
        return page("Not done", tag("div", tag("p", msg, class_="fd-error"), tag("a", "Back", href="/admin")), status)

    def target(request: Request):
        try:
            uid = int(request.path_params["uid"])
        except ValueError:
            raise HTTPException(status_code=404)
        with fd.db.engine.connect() as conn:
            row = conn.execute(select(D.users).where(D.users.c.id == uid)).first()
        if row is None:
            raise HTTPException(status_code=404)
        return row

    # users ---------------------------------------------------------------------------------------
    def users_get(request: Request):
        admin(request)
        q = request.query_params.get("q", "")[:64].strip().lower()
        try:
            pg = max(0, int(request.query_params.get("page", "0")))
        except ValueError:
            pg = 0
        U = D.users
        stmt = select(U).order_by(U.c.id)
        if q:
            stmt = stmt.where(U.c.username.contains(q, autoescape=True))
        with fd.db.engine.connect() as conn:
            rows = list(conn.execute(stmt.offset(pg * C.ADMIN_PAGE_SIZE).limit(C.ADMIN_PAGE_SIZE)))
        t = table(["User", "Role", "Status", "Last sign-in"], [
            [tag("a", u.username, href=f"/admin/users/{u.id}"), u.role,
             "disabled" if u.disabled else ("must change password" if u.must_change else "active"),
             u.last_login_at or "never"] for u in rows])
        pager = tag("p", tag("a", "Next page", href=f"/admin?q={q}&page={pg + 1}") if len(rows) == C.ADMIN_PAGE_SIZE else "")
        create = form("/admin/users",
                      field("Username", "username", required=True, autocomplete="off"),
                      field("Temporary password", "password", "password", required=True, autocomplete="new-password", minlength=C.PASSWORD_MIN),
                      select_("Role", "role", roles, C.DEFAULT_SIGNUP_ROLE), stepup_field(),
                      button("Create user"))
        return page("Users", tag("div", form("/admin", field("Search", "q", value=q), button("Search"), method="get"),
                                 t, pager, tag("h2", "Create a user"), tag("p", "The person must choose a new password at first sign-in.", class_="fd-muted"),
                                 create))

    def users_post(request: Request, data: dict[str, str]):
        me = admin(request)
        name = norm_username(data.get("username"))
        role = data.get("role", "")
        problem = password_problem(str(data.get("password", "")))
        if name is None or role not in roles:
            return err("Check the username and role.", 422)
        if name == C.TEST_ACCOUNT_NAME or name in roles:
            return err("That username is reserved.", 422)
        if problem:
            return err(problem, 422)
        if not step_up(request, me, data):
            return err("Your password is wrong.", 403)
        h = hash_password(data["password"])
        try:
            with fd.db.engine.begin() as conn:
                uid = fd.auth.create_user(conn, name, h, role, must_change=True)
        except NameTaken:
            return err("That username is taken.", 422)
        except LimitReached:
            return err("The user limit is reached.", 409)
        fd.audit.record("user_created", actor=me.username, target=name, addr=addr_of(request))
        return RedirectResponse(f"/admin/users/{uid}", status_code=303)

    def user_get(request: Request):
        me = admin(request)
        u = target(request)
        base = f"/admin/users/{u.id}"
        forms: list[object] = [
            tag("p", f"Role: {u.role}. Status: {'disabled' if u.disabled else 'active'}.", class_="fd-muted")]
        if u.is_test:
            forms.append(tag("p", "Platform test account: managed by the platform, not from here.", class_="fd-muted"))
            if not u.disabled:
                forms.append(form(f"{base}/disable", stepup_field(), button("Disable")))
        elif u.id != me.id:
            forms += [
                form(f"{base}/disable" if not u.disabled else f"{base}/enable", stepup_field(),
                     button("Enable" if u.disabled else "Disable")),
                tag("h2", "Change role"),
                form(f"{base}/role", select_("Role", "role", roles, u.role), stepup_field(), button("Change role")),
                tag("h2", "Reset password"),
                tag("p", "Creates a one-time link, valid 24 hours. Hand it to the person; their sessions end now.", class_="fd-muted"),
                form(f"{base}/reset", stepup_field(), button("Create reset link")),
                form(f"{base}/signout", button("Sign out everywhere")),
                tag("h2", "Delete"),
                form(f"{base}/delete", stepup_field(), button("Delete user", class_="danger"))]
        else:
            forms.append(tag("p", "You can't change your own account here; use Account.", class_="fd-muted"))
        return page(u.username, tag("div", *forms, tag("p", tag("a", "All users", href="/admin"))))

    def guard(conn, me: User, u) -> str | None:
        """Call first in its transaction: the locking read keeps two admins from demoting each other at once."""
        enabled = fd.auth.lock_enabled_admins(conn)
        if u.id == me.id:
            return "You can't change your own account here."
        if u.id in enabled and len(enabled) <= 1:
            return "That's the last enabled admin."
        return None

    def set_disabled(request: Request, data: dict[str, str]):
        me = admin(request)
        u = target(request)
        disable = request.url.path.endswith("/disable")
        if u.is_test and not disable:
            return err("The platform test account can't be enabled from here.")
        if not step_up(request, me, data):
            return err("Your password is wrong.", 403)
        with fd.db.engine.begin() as conn:
            if disable and not u.is_test and (problem := guard(conn, me, u)):
                return err(problem)
            vals = {"disabled": disable}
            if disable and u.is_test:
                vals["pw_hash"] = "!disabled"
            conn.execute(update(D.users).where(D.users.c.id == u.id).values(**vals))
            if disable:
                fd.auth.kill_sessions(conn, u.id)
        fd.audit.record("user_disabled" if disable else "user_enabled", actor=me.username, target=u.username, addr=addr_of(request))
        return RedirectResponse(f"/admin/users/{u.id}", status_code=303)

    def set_role(request: Request, data: dict[str, str]):
        me = admin(request)
        u = target(request)
        role = data.get("role", "")
        if role not in roles:
            return err("Unknown role.", 422)
        if u.is_test:
            return err("The platform test account can't be changed from here.")
        if not step_up(request, me, data):
            return err("Your password is wrong.", 403)
        with fd.db.engine.begin() as conn:
            if (problem := guard(conn, me, u)) and u.role != role:
                return err(problem)
            conn.execute(update(D.users).where(D.users.c.id == u.id).values(role=role))
            fd.auth.kill_sessions(conn, u.id)
        fd.audit.record("role_changed", actor=me.username, target=f"{u.username}:{role}", addr=addr_of(request))
        return RedirectResponse(f"/admin/users/{u.id}", status_code=303)

    def reset(request: Request, data: dict[str, str]):
        me = admin(request)
        u = target(request)
        if u.id == me.id or u.is_test:
            return err("That account can't be reset from here.")
        if not step_up(request, me, data):
            return err("Your password is wrong.", 403)
        with fd.db.engine.begin() as conn:
            raw = fd.auth.issue_token(conn, "reset", user_id=u.id, role=None, created_by=me.username, ttl=C.RESET_TTL_S)
            fd.auth.kill_sessions(conn, u.id)
        fd.audit.record("reset_issued", actor=me.username, target=u.username, addr=addr_of(request))
        link = f"{request_origin(request, tp)}/reset/{raw}"
        return page("Reset link", tag("div", tag("p", "Give this link to the person. It works once and is shown only now."),
                                      tag("p", tag("code", link))))

    def signout(request: Request, data: dict[str, str]):
        me = admin(request)
        u = target(request)
        with fd.db.engine.begin() as conn:
            fd.auth.kill_sessions(conn, u.id)
        fd.audit.record("user_signout_all", actor=me.username, target=u.username, addr=addr_of(request))
        return RedirectResponse(f"/admin/users/{u.id}", status_code=303)

    def delete_user(request: Request, data: dict[str, str]):
        me = admin(request)
        u = target(request)
        if u.is_test:
            return err("The platform test account can't be deleted from here.")
        if not step_up(request, me, data):
            return err("Your password is wrong.", 403)
        with fd.db.engine.begin() as conn:
            if problem := guard(conn, me, u):
                return err(problem)
            fd.auth.kill_sessions(conn, u.id)
            conn.execute(delete(D.tokens).where(D.tokens.c.user_id == u.id))
            conn.execute(delete(D.users).where(D.users.c.id == u.id))
        fd.audit.record("user_deleted", actor=me.username, target=u.username, addr=addr_of(request))
        return RedirectResponse("/admin", status_code=303)

    r.add_api_route("", endpoint(users_get), methods=["GET"], include_in_schema=False)
    r.add_api_route("/users", endpoint(users_post, True), methods=["POST"], include_in_schema=False)
    r.add_api_route("/users/{uid}", endpoint(user_get), methods=["GET"], include_in_schema=False)
    for action, fn in (("disable", set_disabled), ("enable", set_disabled), ("role", set_role), ("reset", reset),
                       ("signout", signout), ("delete", delete_user)):
        r.add_api_route("/users/{uid}/" + action, endpoint(fn, True), methods=["POST"], include_in_schema=False)

    # invites -------------------------------------------------------------------------------------
    def invites_get(request: Request):
        admin(request)
        T = D.tokens
        with fd.db.engine.connect() as conn:
            rows = list(conn.execute(select(T).where(T.c.kind == "invite", T.c.used_at.is_(None),
                                                     T.c.expires_at > fd.now()).order_by(T.c.id.desc())))
        t = table(["Role", "Created by", "Expires", ""], [
            [i.role, i.created_by, i.expires_at, form(f"/admin/invites/{i.id}/revoke", button("Revoke"))] for i in rows])
        create = form("/admin/invites", select_("Role", "role", roles, C.DEFAULT_SIGNUP_ROLE), stepup_field(),
                      button("Create invite link"))
        return page("Invites", tag("div", t, tag("h2", "New invite"),
                                   tag("p", "A single-use link valid for 7 days. Links are shown once.", class_="fd-muted"), create))

    def invites_post(request: Request, data: dict[str, str]):
        me = admin(request)
        role = data.get("role", "")
        if role not in roles:
            return err("Unknown role.", 422)
        if role == "admin" and not step_up(request, me, data):
            return err("Your password is wrong.", 403)
        try:
            with fd.db.engine.begin() as conn:
                raw = fd.auth.issue_token(conn, "invite", user_id=None, role=role, created_by=me.username, ttl=C.INVITE_TTL_S)
        except LimitReached:
            return err("Too many open invites; revoke some first.")
        fd.audit.record("invite_issued", actor=me.username, target=role, addr=addr_of(request))
        return page("Invite link", tag("div", tag("p", "Give this link to the person. It works once and is shown only now."),
                                       tag("p", tag("code", f"{request_origin(request, tp)}/invite/{raw}"))))

    def invite_revoke(request: Request, data: dict[str, str]):
        me = admin(request)
        try:
            iid = int(request.path_params["iid"])
        except ValueError:
            raise HTTPException(status_code=404)
        with fd.db.engine.begin() as conn:
            n = conn.execute(update(D.tokens).where(D.tokens.c.id == iid, D.tokens.c.kind == "invite",
                                                    D.tokens.c.used_at.is_(None)).values(used_at=fd.now())).rowcount
        if not n:
            raise HTTPException(status_code=404)
        fd.audit.record("invite_revoked", actor=me.username, target=str(iid), addr=addr_of(request))
        return RedirectResponse("/admin/invites", status_code=303)

    r.add_api_route("/invites", endpoint(invites_get), methods=["GET"], include_in_schema=False)
    r.add_api_route("/invites", endpoint(invites_post, True), methods=["POST"], include_in_schema=False)
    r.add_api_route("/invites/{iid}/revoke", endpoint(invite_revoke, True), methods=["POST"], include_in_schema=False)

    # audit ---------------------------------------------------------------------------------------
    def audit_get(request: Request):
        admin(request)
        try:
            pg = max(0, int(request.query_params.get("page", "0")))
        except ValueError:
            pg = 0
        rows = fd.audit.page(pg)
        t = table(["Minute", "Action", "Actor", "Target", "Address", "Count"],
                  [[a.ts, a.action, a.actor, a.target, a.addr, a.n] for a in rows])
        more = tag("p", tag("a", "Older", href=f"/admin/audit?page={pg + 1}")) if len(rows) == C.AUDIT_PAGE_SIZE else ""
        return page("Audit", tag("div", t, more, tag("p", "Failed sign-ins are kept 14 days, everything else 90. Failed attempts show a hash, not the name tried.", class_="fd-muted")))

    r.add_api_route("/audit", endpoint(audit_get), methods=["GET"], include_in_schema=False)
    return r

