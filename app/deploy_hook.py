"""Inbound deploy hook: one revocable token per app lets CI redeploy the app with `curl -X POST`.

Only the SHA-256 of the token is stored (like API keys); the token is shown once at create/rotate and never returned
again. The token can only (a) re-resolve the app's current tag, or (b) move to another tag/digest of the SAME image
repository, so a leaked URL cannot point the app at an arbitrary image.
"""
from __future__ import annotations

import hashlib
import hmac
import re
import secrets
from datetime import datetime, timezone
from typing import Optional

from sqlalchemy.orm import Session

from app import config, models

TAG_RE = re.compile(r"^[A-Za-z0-9_][A-Za-z0-9_.-]*\Z")
DIGEST_RE = re.compile(r"^sha256:[0-9a-f]{64}\Z")
TOKEN_RE = re.compile(r"^" + re.escape(config.DEPLOY_HOOK_PREFIX) + r"[0-9a-f]{64}\Z")


def generate_token() -> str:
    return config.DEPLOY_HOOK_PREFIX + secrets.token_hex(32)


def hash_token(token: str) -> str:
    return hashlib.sha256(token.encode()).hexdigest()


def display_prefix(token: str) -> str:
    return token[: len(config.DEPLOY_HOOK_PREFIX) + 6]


def hook_url(token: str) -> str:
    return f"{config.platform_public_url()}/hooks/deploy/{token}"


def issue(app: models.App, user: models.User) -> str:
    """Set a fresh token on `app` (replacing any old one, which stops working at once). Caller commits."""
    token = generate_token()
    app.deploy_hook_hash = hash_token(token)
    app.deploy_hook_prefix = display_prefix(token)
    app.deploy_hook_created_at = datetime.now(timezone.utc).replace(tzinfo=None)
    app.deploy_hook_last_at = None
    app.deploy_hook_created_by = user.id
    return token


def revoke(app: models.App) -> None:
    app.deploy_hook_created_by = None
    app.deploy_hook_hash = None
    app.deploy_hook_prefix = None
    app.deploy_hook_created_at = None
    app.deploy_hook_last_at = None


def is_owner_of(db: Session, app: models.App, user: models.User) -> bool:
    """May `user` manage this app's hook? Project owners only (the creator for an app with no project)."""
    if app.project_id is None:
        return app.owner_id == user.id
    m = (db.query(models.ProjectMember)
         .filter(models.ProjectMember.project_id == app.project_id, models.ProjectMember.user_id == user.id).first())
    return m is not None and m.role == "owner"


def creator_still_entitled(db: Session, app: models.App) -> bool:
    """The hook acts with its creator's authority: it is revoked once they are gone or no longer an owner. A suspended
    creator keeps the row but the hook refuses (409, see routers/hooks.py) until they are restored."""
    creator = db.get(models.User, app.deploy_hook_created_by) if app.deploy_hook_created_by else None
    return creator is not None and creator.status not in ("deleted", "rejected") and is_owner_of(db, app, creator)


def find_app(db: Session, token: str) -> Optional[models.App]:
    """The live app owning this token, or None. Lookup is by the token's hash (an indexed unique column), so the secret
    itself is never compared in a data-dependent way; the stored hash is then compared in constant time as well."""
    if not TOKEN_RE.match(token or ""):
        return None
    digest = hash_token(token)
    app = (db.query(models.App)
           .filter(models.App.deploy_hook_hash == digest, models.App.deleted_at.is_(None)).first())
    if app is None or not hmac.compare_digest(app.deploy_hook_hash or "", digest):
        return None
    if not creator_still_entitled(db, app):  # K217: revoke for good, then look like any unknown token
        revoke(app)
        db.commit()
        return None
    return app
