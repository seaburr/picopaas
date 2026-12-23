"""Scheduled jobs (cron) and one-off runs of an app. Members of the app's project only (not platform admins: the command
runs with the app's secrets). Request models live here, next to the routes."""
import logging
from datetime import datetime, timedelta, timezone
from typing import Any, List, Literal, Optional

from fastapi import APIRouter, Depends, HTTPException, Query, Response
from pydantic import BaseModel, ConfigDict, Field, field_validator
from sqlalchemy import func, select
from sqlalchemy.exc import IntegrityError
from sqlalchemy.orm import Session

from app import audit, config, cronspec, db_locking, jobs, k8s_manifests, models, projects
from app.db import get_db
from app.db_locking import locked_read
from app.dependencies import get_active_user, get_kube
from app.log_redact import redact_line
from app.providers.base import KubeProvider

log = logging.getLogger(__name__)
router = APIRouter(prefix="/apps", tags=["jobs"])



def _check_command(v: Any) -> list[str]:
    try:
        return jobs.validate_command(v)
    except jobs.JobInputError as exc:
        raise ValueError(str(exc))


def _check_schedule(v: Any) -> str:
    try:
        return cronspec.validate(v)
    except cronspec.ScheduleError as exc:
        raise ValueError(str(exc))


class JobCreate(BaseModel):
    model_config = ConfigDict(extra="forbid")
    name: str = Field(min_length=1, max_length=config.JOB_NAME_MAX)
    schedule: str = Field(min_length=1, max_length=config.JOB_SCHEDULE_MAX)
    command: List[str]
    enabled: bool = True

    @field_validator("name")
    @classmethod
    def _name(cls, v: str) -> str:
        if not jobs.NAME_RE.match(v):
            raise ValueError("The name can use lowercase letters, digits and hyphens, and must start and end with a letter or digit.")
        return v

    @field_validator("schedule")
    @classmethod
    def _schedule(cls, v: str) -> str:
        return _check_schedule(v)

    @field_validator("command")
    @classmethod
    def _command(cls, v: list) -> list:
        return _check_command(v)


class JobPatch(BaseModel):
    model_config = ConfigDict(extra="forbid")
    schedule: Optional[str] = Field(default=None, min_length=1, max_length=config.JOB_SCHEDULE_MAX)
    command: Optional[List[str]] = None
    enabled: Optional[bool] = None

    @field_validator("schedule")
    @classmethod
    def _schedule(cls, v):
        return None if v is None else _check_schedule(v)

    @field_validator("command")
    @classmethod
    def _command(cls, v):
        return None if v is None else _check_command(v)


class RunCreate(BaseModel):
    model_config = ConfigDict(extra="forbid")
    command: List[str]
    timeout_seconds: Optional[int] = Field(default=None, ge=10, le=config.JOB_DEADLINE_MAX_SECONDS)

    @field_validator("command")
    @classmethod
    def _command(cls, v):
        return _check_command(v)


class FiringOut(BaseModel):
    name: str
    status: Literal["pending", "running", "succeeded", "failed"]
    reason: Optional[str] = None
    exit_code: Optional[int] = None
    created_at: Optional[datetime] = None
    started_at: Optional[datetime] = None
    finished_at: Optional[datetime] = None


class JobOut(BaseModel):
    id: int
    name: str
    schedule: str
    effective_schedule: str  # what the CronJob runs on: minute 0 is shifted by a fixed per-app offset (cronspec.effective)
    command: List[str]
    enabled: bool
    state: Literal["active", "disabled", "paused"]  # paused: the app is asleep or suspended, so the CronJob is suspended
    created_at: datetime
    last_run: Optional[FiringOut] = None
    runs: List[FiringOut] = []  # newest first; only on the single-job read


class RunOut(BaseModel):
    id: int
    command: List[str]
    timeout_seconds: int
    status: Literal["pending", "running", "succeeded", "failed", "expired"]
    reason: Optional[str] = None
    exit_code: Optional[int] = None  # the container's exit code once it has ended (null when it never started or was stopped)
    created_at: datetime
    started_at: Optional[datetime] = None
    finished_at: Optional[datetime] = None


class LogsOut(BaseModel):
    lines: List[str]
    truncated: bool = False
    note: Optional[str] = None


def _app(db: Session, app_id: int, user: models.User, *, write: bool = False) -> models.App:
    app = projects.get_app_for_member(db, app_id, user, allow_admin=False, detail="App not found.")
    if write and app.status == "suspended":
        raise HTTPException(status_code=409, detail="This app is suspended, so its jobs can't be changed.")
    return app


def _firing(j: dict[str, Any]) -> FiringOut:
    return FiringOut(name=j["name"], status=j["phase"], reason=j.get("reason"), created_at=j.get("created_at"),
                     started_at=j.get("started_at"), finished_at=j.get("finished_at"), exit_code=j.get("exit_code"))


def _firings(kube: KubeProvider, app_id: int) -> dict[int, list[FiringOut]]:
    """Cron firings per AppJob id, newest first. Empty when the cluster can't be read (history is informational)."""
    out: dict[int, list[FiringOut]] = {}
    try:
        for j in kube.list_jobs(k8s_manifests.namespace_name(app_id)):
            if j.get("kind") == "cron" and j.get("ref_id") is not None:
                out.setdefault(j["ref_id"], []).append(_firing(j))
    except Exception as exc:  # noqa: BLE001
        log.warning("app %s: reading job history failed: %s", app_id, type(exc).__name__)
    return out


def _job_out(app: models.App, job: models.AppJob, firings: list[FiringOut], with_runs: bool) -> JobOut:
    state = "disabled" if not job.enabled else ("paused" if jobs.asleep(app) else "active")
    return JobOut(id=job.id, name=job.name, schedule=job.schedule,
                  effective_schedule=cronspec.effective(job.schedule, app.id), command=list(job.command), enabled=job.enabled,
                  state=state, created_at=job.created_at, last_run=firings[0] if firings else None,
                  runs=firings[:config.JOB_HISTORY_LIST_MAX] if with_runs else [])


def _job_or_404(db: Session, app: models.App, job_id: int) -> models.AppJob:
    job = db.query(models.AppJob).filter(models.AppJob.id == job_id, models.AppJob.app_id == app.id,
                                         models.AppJob.pending_delete.is_(False)).first()
    if job is None:
        raise HTTPException(status_code=404, detail="Job not found.")
    return job


def _raise_quota_now(db: Session, app: models.App, kube: KubeProvider) -> None:
    """K228: the quota's job-pod headroom exists only while the app has an enabled job or an active run, so it has to be
    applied BEFORE the CronJob is created. Best effort (the reconciler renders it every tick); skipped when nothing needs it."""
    if jobs.needs_headroom(db, app.id):
        try:
            jobs.raise_quota(db, app, kube)
        except Exception as exc:  # noqa: BLE001
            db.rollback()
            log.warning("app %s: raising the job quota failed: %s", app.id, type(exc).__name__)


def _sync_now(db: Session, app: models.App, kube: KubeProvider) -> None:
    """Best effort right after a change; the reconciler repeats it every tick if the cluster call fails."""
    try:
        jobs.sync_app(db, app, kube)
    except Exception as exc:  # noqa: BLE001
        db.rollback()
        log.warning("app %s: applying cron jobs failed: %s", app.id, type(exc).__name__)


def _detail(command: list[str]) -> str:
    return redact_line(" ".join(command))[:200]


# --- scheduled jobs -------------------------------------------------------------------------------------------------

@router.get("/{app_id}/jobs", response_model=List[JobOut])
def list_jobs(app_id: int, db: Session = Depends(get_db), user: models.User = Depends(get_active_user),
              kube: KubeProvider = Depends(get_kube)):
    app = _app(db, app_id, user)
    rows = (db.query(models.AppJob).filter(models.AppJob.app_id == app.id, models.AppJob.pending_delete.is_(False))
            .order_by(models.AppJob.id).all())
    fired = _firings(kube, app.id) if rows else {}
    return [_job_out(app, j, fired.get(j.id, []), False) for j in rows]


@router.post("/{app_id}/jobs", response_model=JobOut, status_code=201)
def create_job(app_id: int, body: JobCreate, db: Session = Depends(get_db), user: models.User = Depends(get_active_user),
               kube: KubeProvider = Depends(get_kube)):
    app = _app(db, app_id, user, write=True)
    aid, uid = app.id, user.id
    # Serialize creations per app (the job rows are read with locking reads, so the cap can't be passed by two requests).
    db.execute(locked_read(select(models.App.id).where(models.App.id == aid).with_for_update(),
                           "serializes job creation per app"))
    taken = db.execute(locked_read(
        select(models.AppJob.id).where(models.AppJob.app_id == aid).with_for_update(),
        "the cap check IS this locked read")).scalars().all()
    if len(taken) >= config.JOBS_MAX_PER_APP:
        raise HTTPException(status_code=409, detail=f"An app can have at most {config.JOBS_MAX_PER_APP} scheduled jobs.")
    job = models.AppJob(app_id=aid, name=body.name, schedule=body.schedule, command=body.command,
                        enabled=body.enabled, created_by=uid)
    db.add(job)
    try:
        db.commit()
    except IntegrityError:
        db.rollback()
        raise HTTPException(status_code=409, detail="This app already has a job with that name.")
    app = db.get(models.App, aid)
    audit.record(db, db.get(models.User, uid), "app.job.create", "app", aid, f"{body.name}: {body.schedule}")
    _raise_quota_now(db, app, kube)
    _sync_now(db, app, kube)
    job = db.get(models.AppJob, job.id)
    return _job_out(app, job, [], False)


@router.get("/{app_id}/jobs/{job_id}", response_model=JobOut)
def get_job(app_id: int, job_id: int, db: Session = Depends(get_db), user: models.User = Depends(get_active_user),
            kube: KubeProvider = Depends(get_kube)):
    app = _app(db, app_id, user)
    job = _job_or_404(db, app, job_id)
    return _job_out(app, job, _firings(kube, app.id).get(job.id, []), True)


@router.patch("/{app_id}/jobs/{job_id}", response_model=JobOut)
def patch_job(app_id: int, job_id: int, body: JobPatch, db: Session = Depends(get_db),
              user: models.User = Depends(get_active_user), kube: KubeProvider = Depends(get_kube)):
    app = _app(db, app_id, user, write=True)
    job = _job_or_404(db, app, job_id)
    changes = body.model_dump(exclude_unset=True)
    if "schedule" in changes and body.schedule is not None:
        job.schedule = body.schedule
    if "command" in changes and body.command is not None:
        job.command = body.command
    if "enabled" in changes and body.enabled is not None:
        job.enabled = body.enabled
    db.commit()
    audit.record(db, user, "app.job.update", "app", app.id, f"{job.name}: {','.join(sorted(changes))}")
    _raise_quota_now(db, app, kube)
    _sync_now(db, app, kube)
    job = db.get(models.AppJob, job_id)
    return _job_out(app, job, _firings(kube, app.id).get(job.id, []), True)


@router.delete("/{app_id}/jobs/{job_id}", status_code=204)
def delete_job(app_id: int, job_id: int, db: Session = Depends(get_db), user: models.User = Depends(get_active_user),
               kube: KubeProvider = Depends(get_kube)):
    app = _app(db, app_id, user, write=True)
    job = _job_or_404(db, app, job_id)
    name = job.name
    job.pending_delete = True  # the reconciler removes the CronJob and the row if the cluster call below fails
    db.commit()
    audit.record(db, user, "app.job.delete", "app", app.id, name)
    _sync_now(db, app, kube)
    return Response(status_code=204)


@router.get("/{app_id}/jobs/{job_id}/logs", response_model=LogsOut)
def job_logs(app_id: int, job_id: int, tail: int = Query(config.RUN_LOG_TAIL_DEFAULT, ge=1, le=config.RUN_LOG_TAIL_MAX),
             db: Session = Depends(get_db), user: models.User = Depends(get_active_user),
             kube: KubeProvider = Depends(get_kube)):
    """Output of the job's most recent firing (kept about an hour after it finishes)."""
    app = _app(db, app_id, user)
    job = _job_or_404(db, app, job_id)
    latest = _firings(kube, app.id).get(job.id, [])
    if not latest:
        return LogsOut(lines=[], note="This job hasn't run yet, or its last run is older than an hour.")
    return _logs(app, kube, latest[0].name, tail)


def _logs(app: models.App, kube: KubeProvider, job_name: str, tail: int) -> LogsOut:
    try:
        raw = kube.job_logs(k8s_manifests.namespace_name(app.id), job_name, tail)
    except LookupError:
        return LogsOut(lines=[], note="The run is gone (finished runs are removed after about an hour).")
    except Exception as exc:  # noqa: BLE001
        log.warning("app %s: reading job logs failed: %s", app.id, type(exc).__name__)
        raise HTTPException(status_code=502, detail="Couldn't read the logs right now. Try again in a moment.")
    lines, truncated = jobs.clean_logs(app, raw, tail)
    return LogsOut(lines=lines, truncated=truncated)


# --- one-off runs ---------------------------------------------------------------------------------------------------

def _run_out(run: models.AppRun, st: dict[str, Any]) -> RunOut:
    return RunOut(id=run.id, command=list(run.command), timeout_seconds=run.deadline_seconds, status=st["status"],
                  reason=st.get("reason"), exit_code=st.get("exit_code"), created_at=run.created_at, started_at=st.get("started_at"),
                  finished_at=st.get("finished_at"))


def _run_or_404(db: Session, app: models.App, run_id: int) -> models.AppRun:
    run = db.query(models.AppRun).filter(models.AppRun.id == run_id, models.AppRun.app_id == app.id).first()
    if run is None:
        raise HTTPException(status_code=404, detail="Run not found.")
    return run


def _index(kube: KubeProvider, app_id: int) -> dict[str, dict[str, Any]]:
    try:
        return jobs.jobs_index(kube, app_id)
    except Exception as exc:  # noqa: BLE001
        log.warning("app %s: reading runs failed: %s", app_id, type(exc).__name__)
        raise HTTPException(status_code=502, detail="Couldn't reach the cluster right now. Try again in a moment.")


@router.post("/{app_id}/runs", response_model=RunOut, status_code=201)
def create_run(app_id: int, body: RunCreate, db: Session = Depends(get_db), user: models.User = Depends(get_active_user),
               kube: KubeProvider = Depends(get_kube)):
    """Start the command once, in the app's environment. One run at a time per app."""
    app = _app(db, app_id, user, write=True)
    if app.status != "running":
        raise HTTPException(status_code=409, detail="The app has to be running to start a run (sleeping, suspended and deploying apps can't).")
    aid, uid = app.id, user.id
    index = _index(kube, aid)
    active = db.query(models.AppRun).filter(models.AppRun.app_id == aid, models.AppRun.active_slot.is_not(None)).all()
    jobs.settle(db, active, index)
    since = datetime.now(timezone.utc).replace(tzinfo=None) - timedelta(hours=24)
    made = db.query(func.count(models.AppRun.id)).filter(models.AppRun.app_id == aid, models.AppRun.created_at >= since).scalar()
    if made >= config.RUN_MAX_PER_DAY:
        raise HTTPException(status_code=429, detail=f"An app can start {config.RUN_MAX_PER_DAY} runs per 24 hours. Try again later.",
                            headers={"Retry-After": "3600"})
    # Cluster-wide cap on active runs (one small node). K174: the platform singleton row is locked as the first statement
    # of a fresh transaction, so the count below sees every run committed before we got the lock; the run is added and
    # committed in the same transaction, which releases the lock.
    timeout = body.timeout_seconds or config.JOB_DEADLINE_SECONDS
    db_locking.lock_first(db, select(models.PlatformInit.id).where(models.PlatformInit.id == 1).with_for_update(),
                          keys=[("platform", 1)])
    busy = db.query(func.count(models.AppRun.id)).filter(models.AppRun.active_slot.is_not(None)).scalar()
    if busy >= config.JOBS_MAX_ACTIVE_CLUSTER:
        db.rollback()
        raise HTTPException(status_code=429, headers={"Retry-After": "60"},
                            detail="The platform is running as many one-off runs as it can right now. Try again in a minute or two.")
    run = models.AppRun(app_id=aid, command=body.command, active_slot=1, created_by=uid, deadline_seconds=timeout)
    db.add(run)
    try:
        db.commit()
    except IntegrityError:
        db.rollback()
        raise HTTPException(status_code=409, detail="A run is already in progress for this app. Wait for it to finish.")
    app = db.get(models.App, aid)
    try:
        jobs.raise_quota(db, app, kube)  # K228: the headroom first, then the Job
        kube.apply([jobs.run_manifest(app, run)])
    except Exception as exc:  # noqa: BLE001
        db.rollback()
        log.warning("app %s: starting a run failed: %s", aid, type(exc).__name__)
        run.active_slot = None
        db.commit()
        raise HTTPException(status_code=502, detail="Couldn't start the run right now. Try again in a moment.")
    audit.record(db, db.get(models.User, uid), "app.run.create", "app", aid, f"run {run.id}: {_detail(body.command)}")
    jobs.prune_runs(db, aid)
    run = db.get(models.AppRun, run.id)
    return _run_out(run, {k: v for k, v in jobs.run_status(run, _safe_index(kube, aid)).items() if k != "expire"})


def _safe_index(kube: KubeProvider, app_id: int) -> dict[str, dict[str, Any]]:
    try:
        return jobs.jobs_index(kube, app_id)
    except Exception:  # noqa: BLE001
        return {}


@router.get("/{app_id}/runs", response_model=List[RunOut])
def list_runs(app_id: int, db: Session = Depends(get_db), user: models.User = Depends(get_active_user),
              kube: KubeProvider = Depends(get_kube)):
    app = _app(db, app_id, user)
    runs = (db.query(models.AppRun).filter(models.AppRun.app_id == app.id).order_by(models.AppRun.id.desc())
            .limit(config.RUN_HISTORY_KEEP).all())
    states = jobs.settle(db, runs, _index(kube, app.id), kube) if runs else {}
    return [_run_out(r, states[r.id]) for r in runs]


@router.get("/{app_id}/runs/{run_id}", response_model=RunOut)
def get_run(app_id: int, run_id: int, db: Session = Depends(get_db), user: models.User = Depends(get_active_user),
            kube: KubeProvider = Depends(get_kube)):
    app = _app(db, app_id, user)
    run = _run_or_404(db, app, run_id)
    return _run_out(run, jobs.settle(db, [run], _index(kube, app.id), kube)[run.id])


@router.get("/{app_id}/runs/{run_id}/logs", response_model=LogsOut)
def run_logs(app_id: int, run_id: int, tail: int = Query(config.RUN_LOG_TAIL_DEFAULT, ge=1, le=config.RUN_LOG_TAIL_MAX),
             db: Session = Depends(get_db), user: models.User = Depends(get_active_user),
             kube: KubeProvider = Depends(get_kube)):
    app = _app(db, app_id, user)
    run = _run_or_404(db, app, run_id)
    return _logs(app, kube, k8s_manifests.run_job_name(run.id), tail)
