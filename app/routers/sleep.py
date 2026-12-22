"""Manual sleep and wake: an owner scales an idle app to zero pods and back.

Sleeping keeps the database, bucket, volume, domains and the app slot (it still counts against the app cap), but the
reconciler renders zero replicas, so its CPU and memory are free. Wake re-checks the project's app limit first.
"""
from datetime import datetime, timezone

from fastapi import APIRouter, Depends, HTTPException
from sqlalchemy.orm import Session

import logging

from app import audit, jobs, models, projects, ratelimit, schemas
from app.db import get_db
from app.dependencies import get_active_user, get_kube
from app.providers.base import KubeProvider
from app.routers.apps import _app_out

router = APIRouter(prefix="/apps", tags=["apps"])
log = logging.getLogger(__name__)


def _requeue(app: models.App, *, clear_backoff: bool = True) -> None:
    # The reconciler only applies pending apps (and sweeps running/sleeping ones): re-render with the new replica count.
    app.status = "pending"
    app.status_detail = None
    app.status_reason = None
    app.deploying_since = None
    if clear_backoff:  # K235: a wake must not wipe the failure backoff of an erroring app
        app.reset_retry()


def _member_app(db: Session, app_id: int, user: models.User) -> models.App:
    # Members only (404 for anyone else, 403 while the project is suspended), and no admin back door: this is the owner's switch.
    return projects.get_app_for_member(db, app_id, user)


@router.post("/{app_id}/sleep", response_model=schemas.AppOut)
def sleep_app(app_id: int, db: Session = Depends(get_db), user: models.User = Depends(get_active_user),
              kube: KubeProvider = Depends(get_kube)):
    app = _member_app(db, app_id, user)
    if app.status == "suspended":
        raise HTTPException(status_code=409, detail="This app is suspended, so it can't be put to sleep.")
    ratelimit.check_sleep_wake(db, app.id)
    if not app.sleeping:
        app.sleeping = True
        app.slept_at = datetime.now(timezone.utc).replace(tzinfo=None)
        _requeue(app)
        db.commit()
        audit.record(db, user, "app.sleep", "app", app.id)
        try:  # K229: stop in-flight cron / one-off pods now (the reconciler repeats it if the cluster call fails)
            jobs.stop_running_jobs(db, app, kube, "sleeping")
        except Exception as exc:  # noqa: BLE001
            db.rollback()
            log.warning("app %s: stopping jobs on sleep failed: %s", app.id, type(exc).__name__)
    db.refresh(app)
    return _app_out(app)


@router.post("/{app_id}/wake", response_model=schemas.AppOut)
def wake_app(app_id: int, db: Session = Depends(get_db), user: models.User = Depends(get_active_user)):
    app = _member_app(db, app_id, user)
    if app.status == "suspended":
        raise HTTPException(status_code=409, detail="This app is suspended, so it can't be woken. Contact an administrator.")
    ratelimit.check_sleep_wake(db, app.id)
    if app.sleeping:
        project = db.get(models.Project, app.project_id) if app.project_id else None
        if project is not None:
            limit = projects.effective_project_app_limit(db, project)
            if projects.live_app_count(db, project.id) > limit:
                raise HTTPException(status_code=409, detail=(
                    f"This project is over its limit of {limit} app{'' if limit == 1 else 's'}, "
                    "so this app can't be woken. Delete an app, or ask an administrator to raise the limit."))
        app.sleeping = False
        app.slept_at = None
        _requeue(app, clear_backoff=False)
        db.commit()
        audit.record(db, user, "app.wake", "app", app.id)
    db.refresh(app)
    return _app_out(app)
