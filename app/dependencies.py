from datetime import datetime, timedelta, timezone
import re
from typing import Optional

from fastapi import Depends, HTTPException, Request
from sqlalchemy.orm import Session

from app import models, ratelimit
from app.config import SESSION_COOKIE_NAME
from app.db import get_db
from app.providers.base import Registry
from app.providers.registry import RegistryClient
from app.security import hash_api_key, read_access_token, session_is_current

# One shared RegistryClient (its own httpx.Client is reused across requests).
# Overridden in tests via `app.dependency_overrides[get_registry]` with a
# `app.providers.fake.FakeRegistry`.
_registry_client = RegistryClient()

# Only write last_used_at when it is older than this, so busy keys don't write per request.
API_KEY_LAST_USED_THROTTLE = timedelta(minutes=5)

# A read-only API key may only make non-mutating requests. Session (cookie) auth is always full access.
SAFE_METHODS = frozenset({"GET", "HEAD", "OPTIONS"})


API_KEY_DISABLED_MESSAGE = "This API key was disabled by a platform admin."

_kube_client = None


def get_kube():
    """Lazy real KubeClient (tests override with FakeKubeProvider)."""
    global _kube_client
    if _kube_client is None:
        from app.providers.kube import KubeClient

        _kube_client = KubeClient()
    return _kube_client


def get_db_server_checker():
    """Real connection checker for admin db-server create/rotate (tests override with FakeDbServerChecker)."""
    from app.providers.dbcheck import RealDbServerChecker

    return RealDbServerChecker()


def get_registry() -> Registry:
    return _registry_client


def _user_from_request(request: Request, db: Session) -> Optional[models.User]:
    """Resolve a user from either the session cookie (UI) or a Bearer API key (CLI/YAML).

    Sets request.state.auth_via to "cookie" or "api_key" accordingly.
    """
    token = request.cookies.get(SESSION_COOKIE_NAME)
    if token:
        session = read_access_token(token)
        if session is not None:
            user = db.get(models.User, session[0])
            if (user is not None and user.status not in ("deleted", "rejected")
                    and session_is_current(session[1], user.password_hash)):
                request.state.auth_via = "cookie"
                request.state.api_scope = "full"  # a browser session always has full access
                return user

    auth_header = request.headers.get("Authorization", "")
    if auth_header.startswith("Bearer "):
        raw_key = auth_header[len("Bearer "):]
        key_hash = hash_api_key(raw_key)
        api_key = (
            db.query(models.ApiKey)
            .filter(models.ApiKey.hashed == key_hash, models.ApiKey.revoked_at.is_(None))
            .first()
        )
        if api_key is not None and api_key.disabled_at is not None:
            # Kill switch: a reversible admin hold. No user, no rate-limit counting, no last_used update; the
            # single 401 in get_current_user (every route, Kaisen included) reads this flag for its message.
            request.state.api_key_disabled = True
            return None
        if api_key is None:
            # A bearer that matches no key: counted globally (security alert), then per client IP; 429 past the
            # per-IP limit propagates (wrong keys only). Valid keys never reach the per-IP check.
            ratelimit.record_invalid_api_key(db)
            ratelimit.check_invalid_api_key_ip(db, request)
        else:
            ratelimit.check_api_key_budget(db, api_key)  # 429 propagates: not swallowed into "no user" -> 401
            now = datetime.now(timezone.utc)
            last = api_key.last_used_at
            if last is not None and last.tzinfo is None:
                last = last.replace(tzinfo=timezone.utc)
            if last is None or now - last > API_KEY_LAST_USED_THROTTLE:
                api_key.last_used_at = now
                db.commit()
            request.state.auth_via = "api_key"
            request.state.api_scope = api_key.scope or "full"
            request.state.api_key_id = api_key.id
            user = db.get(models.User, api_key.user_id)
            if user is not None and user.status not in ("deleted", "rejected"):
                return user

    return None


_PRESIGN_PATH = re.compile(r"^(/api)?/apps/\d+/storage/presign/?$")


def get_current_user(request: Request, db: Session = Depends(get_db)) -> models.User:
    user = _user_from_request(request, db)
    if user is None:
        if getattr(request.state, "api_key_disabled", False):
            raise HTTPException(status_code=401, detail=API_KEY_DISABLED_MESSAGE)
        raise HTTPException(status_code=401, detail="You're logged out. Log in again, or check that your API key (PICOPAAS_TOKEN) is valid and not revoked.")
    db.info["user_id"] = user.id
    db.info["http_method"] = request.method  # read by projects.forbid_if_suspended (writes to a suspended project: 403)
    # Read-only keys can authenticate anywhere but may only make non-mutating requests. Enforced at this single
    # choke point so it covers app, admin and spec routes alike (every authenticated route depends on this).
    # POST /apps/{id}/storage/presign is a POST that can be a pure read (GET presign); the route itself
    # rejects PUT presigns for read-scope keys.
    if (getattr(request.state, "api_scope", "full") == "read" and request.method not in SAFE_METHODS
            and not _PRESIGN_PATH.match(request.url.path)):
        raise HTTPException(
            status_code=403,
            detail="This API key is read-only. Create a full-access key to make changes.",
        )
    return user


def get_active_user(current_user: models.User = Depends(get_current_user)) -> models.User:
    """Shared gate for /apps*, /api/keys* and spec endpoints (cookie and API key alike)."""
    if current_user.status == "pending":
        raise HTTPException(status_code=403, detail="Your account is waiting for administrator approval. You'll be able to deploy once it's approved.")
    if current_user.status != "active":
        raise HTTPException(status_code=403, detail="Your account is suspended and your apps are stopped. Contact an administrator to restore it.")
    return current_user


def require_session_auth(request: Request, current_user: models.User = Depends(get_active_user)) -> models.User:
    """Guards actions an API key must never perform even at full scope — currently key management, so a leaked
    key can neither mint another key nor change a key's scope (Chas, 2026-10-20). Browser session only."""
    if getattr(request.state, "auth_via", None) != "cookie":
        raise HTTPException(
            status_code=403,
            detail="API keys are managed from the web UI only; an API key can't create or revoke keys.",
        )
    return current_user


def require_session_user(request: Request, current_user: models.User = Depends(get_active_user)) -> models.User:
    """Active user on a browser session only: membership management must not be possible with a (leaked) API key."""
    if getattr(request.state, "auth_via", None) != "cookie":
        raise HTTPException(status_code=403, detail="Managing project members needs a browser login, not an API key.")
    return current_user


def require_platform_admin(current_user: models.User = Depends(get_current_user)) -> models.User:
    if not current_user.is_platform_admin or current_user.status != "active":
        raise HTTPException(status_code=403, detail="This needs administrator access.")
    return current_user


def require_admin_session(request: Request, current_user: models.User = Depends(require_platform_admin)) -> models.User:
    """Platform admin AND a browser session: for endpoints exposing platform internals (logs) that a leaked admin API key,
    even a read-only one, must not be able to pull."""
    if getattr(request.state, "auth_via", None) != "cookie":
        raise HTTPException(status_code=403, detail="This admin view can only be read from the web UI, not with an API key.")
    return current_user


def require_admin_action(request: Request, current_user: models.User = Depends(require_platform_admin)) -> models.User:
    """Platform admin AND a browser session, for admin writes that change identity, privilege or platform policy
    (approve, promote, reset a password, delete a user, settings, banner...). A stolen admin API key, even at full
    scope, must not be able to plant a second admin or take over another account (ARTEX persistence pattern)."""
    if getattr(request.state, "auth_via", None) != "cookie":
        raise HTTPException(status_code=403, detail="This admin action needs a web login, not an API key.")
    return current_user


def require_admin_stop(request: Request, current_user: models.User = Depends(require_platform_admin)) -> models.User:
    """Platform admin on a web login OR a full-scope API key, for the kill-switch STOP actions (suspend a user, project
    or app, disable an API key, suspend everything a user owns).

    Why keys may stop but not restore: stopping is the emergency lever, so scripts and incident tooling need it without
    a browser, and it is reversible. Restoring (`require_admin_action`, web login only) is the step an attacker with a
    stolen admin key would want, to undo an admin's hold, so it never works with a key. A read-scope key is refused
    (the method gate in get_current_user already blocks its POSTs; checked again here so the rule stands alone).
    Routes using this dependency additionally refuse, for key auth only, targeting the caller, another platform admin,
    or an admin's keys (`require_web_for_admin_target` in routers/admin.py), so a leaked admin key can't lock the
    admins out."""
    if getattr(request.state, "auth_via", None) != "cookie" and getattr(request.state, "api_scope", "full") != "full":
        raise HTTPException(status_code=403, detail="This API key is read-only. Create a full-access key to make changes.")
    return current_user


def get_flow_source():
    """Hubble relay flow reader for app/abuse_flows.py (tests pass a FakeFlowSource straight to `run`)."""
    from app.providers.hubble import HubbleFlowSource

    return HubbleFlowSource()


def get_notifier():
    """Real HTTPS notifier (tests override with FakeNotifier)."""
    from app.providers.notify import HttpNotifier

    return HttpNotifier()


def get_notify_resolver():
    """Name -> list of IP strings, for the save-time check of generic webhook hosts (tests override with a dict)."""
    import socket

    def resolve(host: str) -> list[str]:
        return [i[4][0].split("%")[0] for i in socket.getaddrinfo(host, 443, type=socket.SOCK_STREAM)]

    return resolve
