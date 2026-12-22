"""Inbound deploy hook. Owner management under /apps/{id}/deploy-hook; the trigger itself is public on purpose
(POST /hooks/deploy/{token}): the unguessable token is the credential, so every failure looks the same (404)."""
import logging
from datetime import datetime, timezone
from typing import Any, Optional

from fastapi import APIRouter, Body, Depends, HTTPException, Request
from pydantic import BaseModel
from sqlalchemy.orm import Session

from app import audit, config, deploy_hook, image_check, models, projects, ratelimit
from app.db import get_db
from app.dependencies import get_active_user, get_registry, require_session_auth
from app.providers.base import Registry
from app.routers.apps import _check_image_cap

log = logging.getLogger(__name__)
router = APIRouter(tags=["deploy-hook"])

NOT_FOUND = "Not found."


class DeployHookOut(BaseModel):
    enabled: bool
    prefix: Optional[str] = None
    created_at: Optional[datetime] = None
    last_triggered_at: Optional[datetime] = None


class DeployHookCreateOut(DeployHookOut):
    """Returned once, at create/rotate: `token` and `url` are never shown again."""
    token: str
    url: str


def _status_out(app: models.App) -> DeployHookOut:
    return DeployHookOut(enabled=app.deploy_hook_hash is not None, prefix=app.deploy_hook_prefix,
                         created_at=app.deploy_hook_created_at, last_triggered_at=app.deploy_hook_last_at)


def _owned(db: Session, app_id: int, user: models.User) -> models.App:
    app = projects.get_app_for_member(db, app_id, user)
    if not deploy_hook.is_owner_of(db, app, user):  # K217: members who aren't owners can see it exists, not manage it
        raise HTTPException(status_code=403, detail="Only a project owner can manage the deploy hook.")
    if app.status == "suspended":
        raise HTTPException(status_code=403, detail="This app is suspended by an administrator, so it can't be changed. "
                                                    "Contact an administrator to get it restored.")
    return app


@router.get("/apps/{app_id}/deploy-hook", response_model=DeployHookOut)
def get_deploy_hook(app_id: int, db: Session = Depends(get_db), user: models.User = Depends(get_active_user)):
    """Whether the app has a hook, its non-secret prefix and when it last fired. Never the token."""
    return _status_out(projects.get_app_for_member(db, app_id, user, allow_admin=True))


@router.post("/apps/{app_id}/deploy-hook", response_model=DeployHookCreateOut, status_code=201)
def create_deploy_hook(app_id: int, db: Session = Depends(get_db), user: models.User = Depends(require_session_auth)):
    """Create the hook, or rotate it (the old token stops working immediately). Browser session only: an API key
    must not be able to mint a second deploy credential."""
    app = _owned(db, app_id, user)
    rotated = app.deploy_hook_hash is not None
    token = deploy_hook.issue(app, user)
    db.commit()
    audit.record(db, user, "app.deploy_hook_rotate" if rotated else "app.deploy_hook_create", "app", app.id,
                 f"prefix={app.deploy_hook_prefix}")
    return DeployHookCreateOut(**_status_out(app).model_dump(), token=token, url=deploy_hook.hook_url(token))


@router.delete("/apps/{app_id}/deploy-hook", status_code=204)
def revoke_deploy_hook(app_id: int, db: Session = Depends(get_db), user: models.User = Depends(require_session_auth)):
    app = _owned(db, app_id, user)
    if app.deploy_hook_hash is not None:
        prefix = app.deploy_hook_prefix
        deploy_hook.revoke(app)
        db.commit()
        audit.record(db, user, "app.deploy_hook_revoke", "app", app.id, f"prefix={prefix}")
    return None


def _blocked(db: Session, app: models.App) -> Optional[str]:
    if app.status == "suspended":
        return "This app is suspended, so it can't be deployed."
    project = db.get(models.Project, app.project_id) if app.project_id else None
    if project is not None and project.status == "suspended":
        return "This app's project is suspended, so it can't be deployed."
    owner = db.get(models.User, app.owner_id)
    creator = db.get(models.User, app.deploy_hook_created_by) if app.deploy_hook_created_by else None
    if owner is None or owner.status != "active" or (creator is not None and creator.status != "active"):
        return "This app's owner account isn't active, so it can't be deployed."
    if app.sleeping:
        return "This app is asleep. Wake it first, then trigger the deploy again."
    return None


def _target_image(app: models.App, body: Any) -> Optional[str]:
    """The image to move to for an optional {tag} / {digest} body, always in the app's own repository. None = just
    re-check the current reference."""
    if body is None or body == {}:
        return None
    if not isinstance(body, dict) or set(body) - {"tag", "digest"}:
        raise HTTPException(status_code=422, detail="Send an empty body, or JSON with only `tag` or `digest`.")
    tag, digest = body.get("tag"), body.get("digest")
    if tag is not None and digest is not None:
        raise HTTPException(status_code=422, detail="Send `tag` or `digest`, not both.")
    repo = image_check.image_repo(app.image)
    if tag is not None:
        if not isinstance(tag, str) or not tag or len(tag) > config.DEPLOY_HOOK_TAG_MAX or not deploy_hook.TAG_RE.match(tag):
            raise HTTPException(status_code=422, detail="`tag` isn't a valid image tag.")
        return f"{repo}:{tag}"
    if digest is not None:
        if not isinstance(digest, str) or not deploy_hook.DIGEST_RE.match(digest):
            raise HTTPException(status_code=422, detail="`digest` must look like sha256:<64 hex characters>.")
        return f"{repo}@{digest}"
    return None


@router.post("/hooks/deploy/{token}")
def trigger_deploy_hook(
    token: str,
    request: Request,
    body: Optional[dict] = Body(default=None),
    db: Session = Depends(get_db),
    registry: Registry = Depends(get_registry),
):
    """Public on purpose: the token is the credential. Unknown, revoked or malformed tokens all get the same 404."""
    return _trigger(token, request, body, db, registry)


@router.post("/hooks/deploy")
def trigger_deploy_hook_bearer(
    request: Request,
    body: Optional[dict] = Body(default=None),
    db: Session = Depends(get_db),
    registry: Registry = Depends(get_registry),
):
    """Same hook with the token in `Authorization: Bearer <token>`, so it stays out of URLs and access logs."""
    scheme, _, token = (request.headers.get("authorization") or "").partition(" ")
    return _trigger(token.strip() if scheme.lower() == "bearer" else "", request, body, db, registry)


def _trigger(token: str, request: Request, body: Optional[dict], db: Session, registry: Registry):
    ratelimit.check_deploy_hook_ip(db, request)
    app = deploy_hook.find_app(db, token)
    if app is None:
        ratelimit.record_deploy_hook_invalid(db, request)
        raise HTTPException(status_code=404, detail=NOT_FOUND)
    ratelimit.check_deploy_hook_token(db, app.id)
    reason = _blocked(db, app)
    if reason:
        raise HTTPException(status_code=409, detail=reason)
    new_image = _target_image(app, body)
    now = datetime.now(timezone.utc).replace(tzinfo=None)
    actor = f"deploy-hook:{app.deploy_hook_prefix}"
    if new_image is not None and new_image != app.image:
        run_as_uid, digest = _check_image_cap(registry, new_image, app)
        app.image = new_image
        app.run_as_uid = run_as_uid
        app.image_digest = digest
        app.image_update_error = None
        app.rejected_digest = None  # an explicit deploy overrides an earlier rejection
        app.image_checked_at = now if digest else app.image_checked_at
        app.status = "pending"
        app.status_detail = None
        app.status_reason = None
        app.reset_retry()
        result = "updated"
    else:
        result = image_check.refresh_app_image(db, app, registry)
        if result == "error":
            raise HTTPException(status_code=502, detail="Couldn't reach the registry to check the image. Try again in a moment.")
        if result == "rejected":
            raise HTTPException(status_code=422, detail=app.image_update_error or "The new image didn't pass the platform checks.")
    app.deploy_hook_last_at = now
    db.commit()
    audit.record(db, None, "app.deploy_hook_trigger", "app", app.id, f"result={result}", actor_email=actor)
    return {"result": result, "image": app.image, "status": app.status}
