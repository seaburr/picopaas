"""Backups API (docs/design/backups.md, phase 1a): list runs + status, on-demand run, per-app setting, admin overview.

The API never touches the cluster: POST only queues a `BackupRun`; the leader's scheduler tick (app/backups.py) starts
the Job. Read-scope API keys can list but not create (the global read-only gate blocks every non-GET). Owner or
platform admin only; anyone else gets 404.

A backup is a SET (`backups[]`): the db, blob storage and volume parts one "Back up now" / schedule slot produced, shown, downloaded
(`POST .../backups/sets/{set_id}/download`, ONE .tar.gz package) and deleted (`DELETE .../backups/sets/{set_id}`) as one. The per-run
endpoints below keep working for single parts.

Download: `POST /apps/{id}/backups/{run_id}/download` queues an export Job (the snapshot as one .sql.gz / .pgdump / .tar.gz file in
the backup bucket's exports/ prefix, swept after an hour); `GET /apps/{id}/backups/exports/{export_id}` is polled and returns a
10-minute presigned URL once the file is ready.

Admin restore (`POST /admin/backups/{run_id}/restore`) queues a restore Job like a backup: it is admin-only, restores
into ANOTHER app by default, and only over the source app when `overwrite_source` is set and that app is suspended.
"""
from datetime import datetime
from typing import List, Literal, Optional

from fastapi import APIRouter, Depends, HTTPException
from pydantic import BaseModel, ConfigDict, Field
from sqlalchemy.orm import Session

from app import audit, backups, config, models, platform_settings, projects
from app.db import get_db
from app.dependencies import get_active_user, require_admin_session, require_platform_admin
from app.providers.backup import BackupRunner, BackupRunnerError, KubeBackupRunner
from app.routers.app_ops import _get_app_or_404

router = APIRouter(prefix="/apps", tags=["backups"])
admin_router = APIRouter(prefix="/admin", tags=["admin"], dependencies=[Depends(require_platform_admin)])

DISABLED_MSG = "Backups aren't enabled on this platform."
MISCONFIGURED_MSG = "Backups are enabled but the backup storage isn't configured yet. Ask an administrator."
RUNS_SHOWN = 30


def get_backup_runner() -> BackupRunner:
    """Signs download URLs only (the API never starts Jobs). Overridden in tests with FakeBackupRunner."""
    return KubeBackupRunner()


class ExportFailureOut(BaseModel):
    """The latest FAILED download (within the last hour) when nothing newer is live: show `error` instead of a generic message."""
    id: int
    error: str
    at: Optional[datetime] = None


class RunExportOut(BaseModel):
    """The latest live download of a backup run (queued, running or ready), so a UI can show "Ready to download"."""
    id: int
    status: str  # queued | running | ready
    available_until: Optional[datetime] = None  # once ready


class BackupRunOut(BaseModel):
    model_config = ConfigDict(from_attributes=True)

    id: int
    kind: str
    trigger: str
    status: str  # queued | running | succeeded | failed | deleting (an owner delete is in progress)
    created_at: datetime
    started_at: Optional[datetime] = None
    finished_at: Optional[datetime] = None
    bytes_added: Optional[int] = None
    repo_bytes: Optional[int] = None
    snapshot_id: Optional[str] = None
    snapshot_expired_at: Optional[datetime] = None  # retention removed the snapshot: listed, but cannot be restored (409)
    error: Optional[str] = None
    source_run_id: Optional[int] = None  # restore runs: the backup run that was restored
    set_id: Optional[int] = None  # the backup (set) this run is a part of
    export: Optional[RunExportOut] = None  # GET /apps/{id}/backups only
    failed_export: Optional[ExportFailureOut] = None  # GET /apps/{id}/backups only


class SetPartOut(BaseModel):
    run_id: int
    kind: str  # db | bucket | volume
    status: str  # queued | running | succeeded | failed | deleting
    bytes_added: Optional[int] = None
    error: Optional[str] = None
    snapshot_expired_at: Optional[datetime] = None  # retention removed this part's snapshot: it cannot be restored


class SetExportOut(BaseModel):
    id: int  # export id: GET /apps/{id}/backups/exports/{id}
    status: str  # queued | running | ready
    available_until: Optional[datetime] = None  # once ready


class BackupSetOut(BaseModel):
    """One backup: all the parts one trigger produced. status: running | succeeded | partial (some parts failed) | failed | deleting."""
    id: int
    trigger: str  # scheduled | manual | final
    created_at: datetime
    finished_at: Optional[datetime] = None  # null while a part is queued or running
    status: str
    size_bytes: int = 0  # new data stored by the succeeded parts (restic deduplicates, so later backups add little)
    parts: List[SetPartOut] = []
    export: Optional[SetExportOut] = None  # the latest live package download (queued, running or ready), else null
    failed_export: Optional[ExportFailureOut] = None  # the latest failed download within the hour (only when `export` is null)


class VolumeBackupsOut(BaseModel):
    has_volume: bool
    available: bool  # the volume is part of backups (admin turned volume backups on)
    note: Optional[str] = None  # why not, in words for the UI (null when available or no volume)


class BackupKindOut(BaseModel):
    kind: str
    last_backup_at: Optional[datetime] = None
    last_status: Optional[str] = None
    last_error: Optional[str] = None
    last_bytes: Optional[int] = None
    repo_bytes: int = 0


class BackupsOut(BaseModel):
    feature_enabled: bool  # BACKUPS_ENABLED on this platform
    configured: bool  # backup bucket + key present
    enabled: bool  # this app's scheduled-backups setting (always false while admin_disabled)
    admin_disabled: bool = False  # a platform admin locked backups off: no scheduled or manual backups, the owner can't re-enable
    admin_disabled_reason: Optional[str] = None
    admin_disabled_message: Optional[str] = None  # ready-to-show text, existing backups are kept
    max_held: int = 14  # most backups kept (oldest roll off after each new one)
    held: int = 0  # backups currently held
    manual_per_hour: int = 1
    export_per_hour: int = 3
    storage_full: bool = False  # repo_bytes >= cap_bytes: new backups are refused until older ones roll off
    cap_override: bool = False  # cap_bytes is a per-app admin override
    schedule: str
    state: str  # disabled | pending | ok | stale | failing
    kinds: List[BackupKindOut] = []
    last_backup_at: Optional[datetime] = None
    last_success_at: Optional[datetime] = None
    last_status: Optional[str] = None
    last_error: Optional[str] = None
    next_backup_at: Optional[datetime] = None
    repo_bytes: int = 0  # this app's backup storage in use
    cap_bytes: int  # this app's effective ceiling (admin override, else the platform default)
    backups: List[BackupSetOut] = []  # newest first
    volume_backups: VolumeBackupsOut
    runs: List[BackupRunOut] = []  # the same parts, flat (kept for older clients)


class BackupCreateIn(BaseModel):
    model_config = ConfigDict(extra="forbid")
    kinds: Optional[List[Literal["db", "volume", "bucket"]]] = None  # default: everything this app has


class BackupConfigIn(BaseModel):
    model_config = ConfigDict(extra="forbid")
    enabled: Optional[bool] = None
    schedule: Optional[Literal["daily", "weekly", "off"]] = None


def _failure(e: Optional[models.BackupRun]) -> Optional[ExportFailureOut]:
    if e is None:
        return None
    return ExportFailureOut(id=e.id, error=e.error or "the download could not be prepared", at=e.finished_at or e.created_at)


def _run_out(run: models.BackupRun, export: Optional[models.BackupRun], failed: Optional[models.BackupRun] = None) -> BackupRunOut:
    out = BackupRunOut.model_validate(run)
    if export is None:
        out.failed_export = _failure(failed)
    if export is not None:
        state = backups.export_state(export)
        out.export = RunExportOut(id=export.id, status=state, available_until=backups.export_available_until(export) if state == "ready" else None)
    return out


def _set_out(st: models.BackupSet, parts: List[models.BackupRun], export: Optional[models.BackupRun],
             failed: Optional[models.BackupRun] = None) -> BackupSetOut:
    out = BackupSetOut(
        id=st.id, trigger=st.trigger, created_at=st.created_at, finished_at=backups.set_finished_at(parts),
        status=backups.set_status(st, parts), size_bytes=backups.set_size(parts),
        parts=[SetPartOut(run_id=p.id, kind=p.kind, status=p.status, bytes_added=p.bytes_added, error=p.error,
                          snapshot_expired_at=p.snapshot_expired_at) for p in parts])
    if export is None:
        out.failed_export = _failure(failed)
    if export is not None:
        state = backups.export_state(export)
        out.export = SetExportOut(id=export.id, status=state, available_until=backups.export_available_until(export) if state == "ready" else None)
    return out


def _out(db: Session, app: models.App) -> BackupsOut:
    cfg = db.get(models.AppBackupConfig, app.id)
    runs = []
    if backups.enabled():
        runs = (db.query(models.BackupRun)
                .filter(models.BackupRun.app_id == app.id, models.BackupRun.trigger.notin_(("purge", "export", "delete", "prune")),
                        models.BackupRun.status != "deleted")
                .order_by(models.BackupRun.created_at.desc(), models.BackupRun.id.desc()).limit(RUNS_SHOWN).all())
    live = backups.live_exports_by_run(db, app.id, [r.id for r in runs]) if runs else {}
    sets = backups.listed_sets(db, app.id, RUNS_SHOWN) if backups.enabled() else []
    set_live = backups.live_exports_by_set(db, app.id, [st.id for st, _ in sets]) if sets else {}
    kinds = []
    for kind in backups.eligible_kinds(app):
        p = backups.prefix(kind)
        kinds.append(BackupKindOut(
            kind=kind, last_backup_at=getattr(cfg, f"{p}_last_backup_at", None), last_status=getattr(cfg, f"{p}_last_status", None),
            last_error=getattr(cfg, f"{p}_last_error", None), last_bytes=getattr(cfg, f"{p}_last_bytes", None),
            repo_bytes=getattr(cfg, f"{p}_repo_bytes", 0) or 0))
    locked = bool(cfg and cfg.admin_disabled)
    on = (cfg.enabled if cfg is not None else (backups.default_enabled(app, db) and backups.enabled())) and not locked
    cap = backups.app_cap_bytes(db, cfg)
    failed_runs: dict[int, models.BackupRun] = {}
    failed_sets: dict[int, models.BackupRun] = {}
    if backups.enabled():
        for e in backups.listed_exports(db, app.id):  # newest first
            if backups.export_state(e) != "failed":
                continue
            if e.kind == "package" and e.set_id is not None:
                failed_sets.setdefault(e.set_id, e)
            elif e.source_run_id is not None:
                failed_runs.setdefault(e.source_run_id, e)
    return BackupsOut(
        feature_enabled=backups.enabled(), configured=config.backups_configured(), enabled=on,
        admin_disabled=locked, admin_disabled_reason=cfg.admin_disabled_reason if locked else None,
        admin_disabled_message=(backups.ADMIN_DISABLED_MSG + backups.ADMIN_DISABLED_KEPT
                                + (f" Reason: {cfg.admin_disabled_reason}" if cfg.admin_disabled_reason else "")) if locked else None,
        max_held=int(platform_settings.get(db, "backup_max_held_per_app")), held=backups.held_count(db, app.id),
        manual_per_hour=int(platform_settings.get(db, "backup_manual_per_hour")),
        export_per_hour=int(platform_settings.get(db, "backup_export_max_per_hour")),
        storage_full=backups.repo_bytes(cfg) >= cap, cap_override=bool(cfg and cfg.max_bytes_override),
        schedule=cfg.schedule if cfg is not None else "daily",
        state=backups.app_state(cfg) if cfg is not None else ("pending" if on else "disabled"),
        kinds=kinds, last_backup_at=cfg.last_backup_at if cfg else None, last_success_at=cfg.last_success_at if cfg else None,
        last_status=cfg.last_status if cfg else None, last_error=cfg.last_error if cfg else None,
        next_backup_at=cfg.next_backup_at if cfg else None, repo_bytes=backups.repo_bytes(cfg),
        cap_bytes=cap, runs=[_run_out(r, live.get(r.id), failed_runs.get(r.id)) for r in runs],
        backups=[_set_out(st, parts, set_live.get(st.id), failed_sets.get(st.id)) for st, parts in sets],
        volume_backups=VolumeBackupsOut(has_volume=backups.has_volume(app), available="volume" in backups.eligible_kinds(app),
                                        note=backups.volume_backup_note(app)))


def _require_usable() -> None:
    if not backups.enabled():
        raise HTTPException(status_code=422, detail=DISABLED_MSG)
    if not config.backups_configured():
        raise HTTPException(status_code=503, detail=MISCONFIGURED_MSG)


@router.get("/{app_id}/backups", response_model=BackupsOut)
def list_backups(app_id: int, db: Session = Depends(get_db), user: models.User = Depends(get_active_user)):
    """Backup status and recent runs. Works (with feature_enabled false) when backups are off, so UIs can degrade."""
    return _out(db, _get_app_or_404(db, app_id, user))


@router.post("/{app_id}/backups", response_model=List[BackupRunOut], status_code=202)
def create_backup(app_id: int, body: Optional[BackupCreateIn] = None, db: Session = Depends(get_db),
                  user: models.User = Depends(get_active_user), runner: BackupRunner = Depends(get_backup_runner)):
    """Queue an on-demand backup (`backup_manual_per_hour` per app per hour, default 1). The scheduler starts it within a minute.
    403 when a platform admin disabled backups for the app; 409 when the app's backup storage is full (older backups are rolled off
    first; try again shortly)."""
    app = _get_app_or_404(db, app_id, user)
    _require_usable()
    available = backups.eligible_kinds(app)
    wanted = list(body.kinds) if body and body.kinds else list(available)
    if "volume" in wanted and "volume" not in available:
        raise HTTPException(status_code=422, detail=backups.volume_backup_note(app) or "This app has no volume to back up.")
    if "bucket" in wanted and "bucket" not in available:
        raise HTTPException(status_code=422, detail="This app has no blob storage to back up yet." if app.want_storage
                            else "This app has no blob storage to back up.")
    if not wanted or any(k not in available for k in wanted):
        raise HTTPException(status_code=422, detail=backups.volume_backup_note(app) or (
            "This app has no database to back up yet." if app.want_db
            else "This app has no database, blob storage or volume to back up."))
    cfg = backups.lock_app(db, app)  # per-app row lock until the commit below: a double click gets 409/429, not a second run
    if cfg.admin_disabled:
        raise HTTPException(status_code=403, detail=backups.ADMIN_DISABLED_MSG + backups.ADMIN_DISABLED_KEPT)
    if backups.active_run(db, app.id) is not None:
        raise HTTPException(status_code=409, detail="A backup is already queued or running for this app.")
    wait = backups.manual_cooldown(db, app.id)
    per_hour = int(platform_settings.get(db, "backup_manual_per_hour"))
    if wait is not None:
        raise HTTPException(status_code=429, detail=f"You can start {per_hour} backup{'' if per_hour == 1 else 's'} per hour for this app. "
                            f"Try again in {max(1, wait // 60)} minutes.", headers={"Retry-After": str(wait)})
    wait = backups.user_manual_cooldown(db, app.owner_id, project_id=app.project_id)
    if wait is not None:
        raise HTTPException(status_code=429, detail="You've started a lot of backups across your apps this hour. "
                            f"Try again in {max(1, wait // 60)} minutes.", headers={"Retry-After": str(wait)})
    if backups.repo_bytes(cfg) >= backups.app_cap_bytes(db, cfg):
        full = backups.app_full_msg(db, cfg)
        rolled = backups.roll_off(db, app, runner, 1, "storage_full")
        raise HTTPException(status_code=409, detail=full + (" The oldest backup is being removed to make room; try again in a few minutes."
                                                           if rolled else " Delete a backup you no longer need, then try again."))
    if backups.total_repo_bytes(db) >= backups.total_cap_bytes(db):
        raise HTTPException(status_code=409, detail="Backup storage for the platform is full right now. Try again later or ask an administrator.")
    st, runs = backups.enqueue_set(db, app, wanted, "manual")
    db.commit()
    audit.record(db, user, "backup.create", "app", app.id, f"trigger=manual set={st.id} kinds=" + ",".join(wanted))
    return [BackupRunOut.model_validate(r) for r in runs]


@router.patch("/{app_id}/backups", response_model=BackupsOut)
def update_backup_config(app_id: int, body: BackupConfigIn, db: Session = Depends(get_db),
                         user: models.User = Depends(get_active_user)):
    """Turn an app's backups on/off or switch daily/weekly/off."""
    app = _get_app_or_404(db, app_id, user)
    _require_usable()
    if not backups.eligible_kinds(app) and not backups.wants_backups(app):
        raise HTTPException(status_code=422, detail="This app has no database, blob storage or volume to back up.")
    cfg = backups.ensure_config(db, app)
    if cfg.admin_disabled and (body.enabled or body.schedule in ("daily", "weekly")):
        raise HTTPException(status_code=403, detail=backups.ADMIN_DISABLED_MSG + backups.ADMIN_DISABLED_KEPT)
    was = (cfg.enabled, cfg.schedule)
    if body.enabled is not None:
        cfg.enabled = body.enabled
    if body.schedule is not None:
        cfg.schedule = body.schedule
    if cfg.schedule == "off":
        cfg.next_backup_at = None
    elif cfg.enabled and (body.schedule is not None or body.enabled) and cfg.next_backup_at is None:
        cfg.next_backup_at = backups.compute_next(app.id, datetime.utcnow(), cfg.schedule)
    db.commit()
    audit.record(db, user, "backup.config_changed", "app", app.id,
                 f"enabled={cfg.enabled} schedule={cfg.schedule} (was enabled={was[0]} schedule={was[1]})")
    return _out(db, app)


class AdminBackupLockIn(BaseModel):
    """Admin control of one app's backups. Send only what you change."""
    model_config = ConfigDict(extra="forbid")
    admin_disabled: Optional[bool] = None
    reason: Optional[str] = Field(default=None, max_length=255)  # required when admin_disabled is true
    max_bytes: Optional[int] = Field(default=None, ge=1024**2)  # per-app storage ceiling; null clears it (platform default)


@admin_router.put("/apps/{app_id}/backups", response_model=BackupsOut)
def admin_set_backup_lock(app_id: int, body: AdminBackupLockIn, db: Session = Depends(get_db),
                          admin: models.User = Depends(require_platform_admin)):
    """Lock backups off for an app (with a reason shown to the owner) or lift the lock, and/or set this app's storage ceiling.
    While locked no scheduled or manual backup runs and the owner can't turn backups on; existing backups are kept and stay
    downloadable and deletable. Returns the same payload as GET /apps/{id}/backups."""
    app = db.get(models.App, app_id)
    if app is None or app.deleted_at is not None:
        raise HTTPException(status_code=404, detail="We can't find that app.")
    _require_usable()
    sent = body.model_fields_set
    reason = (body.reason or "").strip()
    if body.admin_disabled and not reason:
        raise HTTPException(status_code=422, detail="Give a reason; the app's owner will see it.")
    if "max_bytes" in sent and body.max_bytes is not None and body.max_bytes > backups.override_cap_bytes(db):
        raise HTTPException(status_code=422, detail="A per-app ceiling can't exceed the per-app backup ceiling or the platform total.")
    cfg = backups.ensure_config(db, app)
    if body.admin_disabled is not None and body.admin_disabled != cfg.admin_disabled:
        cfg.admin_disabled = body.admin_disabled
        cfg.admin_disabled_reason = reason if body.admin_disabled else None
        db.commit()
        audit.record(db, admin, "backup.admin_disabled" if cfg.admin_disabled else "backup.admin_enabled", "app", app.id,
                     f"reason={reason}" if cfg.admin_disabled else "lock lifted")
    elif body.admin_disabled and reason != (cfg.admin_disabled_reason or ""):
        cfg.admin_disabled_reason = reason
        db.commit()
        audit.record(db, admin, "backup.admin_disabled", "app", app.id, f"reason={reason} (updated)")
    if "max_bytes" in sent and body.max_bytes != cfg.max_bytes_override:
        cfg.max_bytes_override = body.max_bytes
        db.commit()
        audit.record(db, admin, "backup.ceiling_set", "app", app.id, f"max_bytes={body.max_bytes if body.max_bytes else 'default'}")
    return _out(db, app)


@admin_router.get("/apps/{app_id}/backups", response_model=BackupsOut)
def admin_get_backups(app_id: int, db: Session = Depends(get_db)):
    app = db.get(models.App, app_id)
    if app is None or app.deleted_at is not None:
        raise HTTPException(status_code=404, detail="We can't find that app.")
    return _out(db, app)


@admin_router.get("/backups")
def admin_backups(db: Session = Depends(get_db)):
    """Fleet overview: per app state/last success/bytes, platform total vs cap, apps retained after deletion."""
    return backups.overview(db)


class RestoreIn(BaseModel):
    model_config = ConfigDict(extra="forbid")
    target_app_id: int
    overwrite_source: bool = False


@admin_router.post("/backups/{run_id}/restore", response_model=BackupRunOut, status_code=202)
def restore_backup(run_id: int, body: RestoreIn, db: Session = Depends(get_db),
                   admin: models.User = Depends(require_platform_admin)):
    """Queue a restore of a succeeded database or blob storage backup into the target app's database or bucket (replacing
    what is there). The scheduler starts the Job within a minute; poll GET /apps/{target}/backups for the result."""
    _require_usable()
    source = db.get(models.BackupRun, run_id)
    if source is None:
        raise HTTPException(status_code=404, detail="We can't find that backup run.")
    target = db.get(models.App, body.target_app_id)
    if target is None or target.deleted_at is not None:
        raise HTTPException(status_code=404, detail="We can't find the target app. It may have been deleted.")
    try:
        run = backups.enqueue_restore(db, source, target, body.overwrite_source)
    except backups.RestoreRefused as exc:
        raise HTTPException(status_code=exc.status, detail=str(exc)) from None
    db.commit()
    audit.record(db, admin, "backup.restore", "app", target.id,
                 f"run={run.id} from_run={source.id} from_app={source.app_id} kind={source.kind}"
                 + (" overwrite_source" if target.id == source.app_id else ""))
    return BackupRunOut.model_validate(run)


class OwnerRestoreIn(BaseModel):
    model_config = ConfigDict(extra="forbid")
    confirm: str = Field(max_length=253, description="The app's name, exactly")


class OwnerRestoreOut(BackupRunOut):
    safety_run_id: Optional[int] = None  # the backup of the current data taken first; the restore starts when it succeeds


@router.post("/{app_id}/backups/{run_id}/restore", response_model=OwnerRestoreOut, status_code=202)
def owner_restore_backup(app_id: int, run_id: int, body: OwnerRestoreIn, db: Session = Depends(get_db),
                         user: models.User = Depends(get_active_user)):
    """Restore one of this app's own succeeded database or blob storage backups OVER the app's current data.
    `confirm` must equal the app's name. A safety backup of the current data is queued first (`safety_run_id`); the restore
    starts only after it succeeds, and fails (nothing restored) if it doesn't. One backup or restore at a time per app (409);
    `OWNER_RESTORES_PER_DAY` restores per app per rolling 24 h (429, Retry-After). Poll GET /apps/{id}/backups: the restore is
    in `runs` (trigger `restore`, `source_run_id` = this run)."""
    app = _get_app_or_404(db, app_id, user)
    _require_usable()
    if app.status == "suspended":
        raise HTTPException(status_code=403, detail="This app is suspended, so nothing can be restored into it.")
    source = db.get(models.BackupRun, run_id)
    if source is None or source.app_id != app.id or source.status == "deleted":
        raise HTTPException(status_code=404, detail="We can't find that backup run.")
    if body.confirm != app.name:
        raise HTTPException(status_code=422, detail="Type the app's name exactly to confirm the restore.")
    backups.lock_app(db, app)
    try:
        run, safety = backups.enqueue_owner_restore(db, app, source)
    except backups.RestoreRefused as exc:
        db.rollback()
        headers = {"Retry-After": str(exc.retry_after)} if exc.retry_after else None
        raise HTTPException(status_code=exc.status, detail=str(exc), headers=headers) from None
    db.commit()
    audit.record(db, user, "backup.restore_requested", "app", app.id,
                 f"run={run.id} from_run={source.id} kind={source.kind} safety_run={safety.id}")
    out = OwnerRestoreOut.model_validate(run)
    out.safety_run_id = safety.id
    return out


class BackupExportOut(BaseModel):
    export_id: int
    run_id: int = 0  # the backup run being downloaded (0 for a whole-backup package: see set_id)
    set_id: Optional[int] = None  # the backup (set) being downloaded as one package
    kind: str
    status: str  # queued | running | ready | failed | expired
    filename: Optional[str] = None
    size_bytes: Optional[int] = None  # once ready
    url: Optional[str] = None  # only when status == ready: presigned GET, valid url_expires_in seconds from this response
    url_expires_in: Optional[int] = None
    available_until: Optional[datetime] = None  # the file is deleted from staging after this
    error: Optional[str] = None
    created_at: datetime


def _export_out(db: Session, app: models.App, run: models.BackupRun, runner: Optional[BackupRunner]) -> BackupExportOut:
    source = db.get(models.BackupRun, run.source_run_id) if run.source_run_id else None
    state = backups.export_state(run)
    ext = (run.export_key or "").split(".", 1)[-1]
    if run.set_id and run.kind == "package":
        filename = backups.export_set_filename(app, run.set_id) if run.export_key else None
    else:
        filename = backups.export_filename(app, source, ext) if source is not None and run.export_key else None
    out = BackupExportOut(
        export_id=run.id, run_id=run.source_run_id or 0, set_id=run.set_id, kind=run.kind, status=state, created_at=run.created_at,
        filename=filename, error=run.error if state == "failed" else None)
    if state == "ready" and run.export_key and out.filename:
        out.size_bytes = run.bytes_added
        out.available_until = backups.export_available_until(run)
    if state == "ready" and runner is not None and run.export_key and out.filename:
        try:
            out.url = runner.presign_export(run.export_key, config.BACKUP_EXPORT_URL_SECONDS, out.filename)
        except BackupRunnerError:
            raise HTTPException(status_code=503, detail="We couldn't prepare the download link. Try again in a minute.") from None
        out.url_expires_in = config.BACKUP_EXPORT_URL_SECONDS
    return out


@router.post("/{app_id}/backups/{run_id}/download", response_model=BackupExportOut, status_code=202)
def start_download(app_id: int, run_id: int, db: Session = Depends(get_db), user: models.User = Depends(get_active_user)):
    """Prepare a succeeded database or blob storage backup as a single file (3 per app per hour). 202 + poll the export."""
    app = _get_app_or_404(db, app_id, user, allow_suspended=True)
    _require_usable()
    source = db.get(models.BackupRun, run_id)
    if source is None or source.app_id != app.id:
        raise HTTPException(status_code=404, detail="We can't find that backup run.")
    try:
        run, new = backups.enqueue_export(db, app, source)
    except backups.ExportRefused as exc:
        headers = {"Retry-After": str(exc.retry_after)} if exc.retry_after else None
        raise HTTPException(status_code=exc.status, detail=str(exc), headers=headers) from None
    db.commit()
    if new:
        audit.record(db, user, "backup.download", "app", app.id, f"run={source.id} kind={source.kind} export={run.id}")
    return _export_out(db, app, run, None)


@router.get("/{app_id}/backups/exports", response_model=List[BackupExportOut])
def list_downloads(app_id: int, db: Session = Depends(get_db), user: models.User = Depends(get_active_user)):
    """The app's downloads that are not expired (queued, running, ready, and failed ones from the last hour), newest first.
    `url` is always null here: GET the single export for a fresh 10-minute link while it is ready."""
    app = _get_app_or_404(db, app_id, user)
    return [_export_out(db, app, r, None) for r in backups.listed_exports(db, app.id)]


@router.get("/{app_id}/backups/exports/{export_id}", response_model=BackupExportOut)
def get_download(app_id: int, export_id: int, db: Session = Depends(get_db), user: models.User = Depends(get_active_user),
                 runner: BackupRunner = Depends(get_backup_runner)):
    """Poll a download. When status is ready, `url` is a fresh 10-minute presigned GET (keep polling for another)."""
    app = _get_app_or_404(db, app_id, user)
    run = db.get(models.BackupRun, export_id)
    if run is None or run.app_id != app.id or run.trigger != "export":
        raise HTTPException(status_code=404, detail="We can't find that download.")
    out = _export_out(db, app, run, runner)
    if out.url:  # never the URL, key or any credential in the detail
        audit.record(db, user, "backup.download_link", "app", app.id,
                     f"export={run.id} run={run.source_run_id}{backups.set_tag(run)} kind={run.kind} expires_in={config.BACKUP_EXPORT_URL_SECONDS}")
    return out


class BackupDeleteOut(BaseModel):
    run_id: int  # the backup run being deleted (as in the path)
    status: str  # always "deleting" here
    delete_run_id: int


@router.delete("/{app_id}/backups/{run_id}", response_model=BackupDeleteOut, status_code=202)
def delete_backup(app_id: int, run_id: int, db: Session = Depends(get_db), user: models.User = Depends(get_active_user),
                  runner: BackupRunner = Depends(get_backup_runner)):
    """Delete one succeeded database or blob storage backup (its restic snapshot, then prune). 202; the run shows
    `status: "deleting"` in GET /apps/{id}/backups until the Job ends, then disappears (or returns to `succeeded` on failure).
    409 while a backup, restore, download or delete is active for that repo. A ready download of the run is removed with it."""
    app = _get_app_or_404(db, app_id, user)
    _require_usable()
    source = db.get(models.BackupRun, run_id)
    if source is None or source.app_id != app.id or source.status == "deleted":
        raise HTTPException(status_code=404, detail="We can't find that backup run.")
    try:
        run, exports = backups.enqueue_delete(db, app, source, runner)
    except backups.DeleteRefused as exc:
        db.rollback()
        raise HTTPException(status_code=exc.status, detail=str(exc)) from None
    db.commit()
    audit.record(db, user, "backup.delete", "app", app.id,
                 f"run={source.id} kind={source.kind} snapshot={(source.snapshot_id or '')[:8]}")
    for e in exports:
        audit.record(db, user, "backup.export_deleted", "app", app.id, f"export={e.id} run={source.id} reason=backup_deleted")
    return BackupDeleteOut(run_id=source.id, status="deleting", delete_run_id=run.id)


# --- whole backups (sets) ---------------------------------------------------------------------

def _get_set_or_404(db: Session, app: models.App, set_id: int) -> models.BackupSet:
    st = db.get(models.BackupSet, set_id)
    if st is None or st.app_id != app.id or st.delete_status == "deleted":
        raise HTTPException(status_code=404, detail="We can't find that backup.")
    return st


@router.post("/{app_id}/backups/sets/{set_id}/download", response_model=BackupExportOut, status_code=202)
def start_set_download(app_id: int, set_id: int, db: Session = Depends(get_db), user: models.User = Depends(get_active_user)):
    """Prepare a whole backup as ONE .tar.gz package: `database.sql.gz` or `database.pgdump`, `blob-storage.tar.gz`, `volume.tar.gz`
    (only the parts that succeeded) and `MANIFEST.json`. 202 + poll GET .../exports/{export_id}, exactly like a single-run download.
    Counts as one of the 3 downloads per app per hour; 409 while a part is still running or another download is being prepared."""
    app = _get_app_or_404(db, app_id, user, allow_suspended=True)
    _require_usable()
    st = _get_set_or_404(db, app, set_id)
    try:
        run, new = backups.enqueue_set_export(db, app, st)
    except backups.ExportRefused as exc:
        db.rollback()
        headers = {"Retry-After": str(exc.retry_after)} if exc.retry_after else None
        raise HTTPException(status_code=exc.status, detail=str(exc), headers=headers) from None
    db.commit()
    if new:
        audit.record(db, user, "backup.download", "app", app.id, f"set={st.id} kinds={','.join(p.kind for p in backups.set_parts(db, st))} export={run.id}")
    return _export_out(db, app, run, None)


class SetDeleteOut(BaseModel):
    set_id: int
    status: str  # deleting | deleted (a backup with nothing to forget is deleted at once)
    delete_run_ids: List[int] = []


@router.delete("/{app_id}/backups/sets/{set_id}", response_model=SetDeleteOut, status_code=202)
def delete_backup_set(app_id: int, set_id: int, db: Session = Depends(get_db), user: models.User = Depends(get_active_user),
                      runner: BackupRunner = Depends(get_backup_runner)):
    """Delete a whole backup: every part's snapshot is forgotten and pruned. 202; the set shows `status: "deleting"` in
    GET /apps/{id}/backups until the last Job ends, then disappears. 409 while a part is running or a download is being prepared."""
    app = _get_app_or_404(db, app_id, user)
    _require_usable()
    st = _get_set_or_404(db, app, set_id)
    try:
        runs, exports = backups.enqueue_delete_set(db, app, st, runner)
    except backups.DeleteRefused as exc:
        db.rollback()
        raise HTTPException(status_code=exc.status, detail=str(exc)) from None
    db.commit()
    audit.record(db, user, "backup.delete", "app", app.id,
                 f"set={st.id} runs={','.join(str(r.source_run_id) for r in runs) or '-'} kinds={','.join(r.kind for r in runs) or '-'}")
    for e in exports:
        audit.record(db, user, "backup.export_deleted", "app", app.id, f"export={e.id} set={st.id} reason=backup_deleted")
    return SetDeleteOut(set_id=st.id, status=st.delete_status or "deleted", delete_run_ids=[r.id for r in runs])


# --- admin: download any app's backups, including deleted apps' ------------------------------------
# Browser session only (like platform logs): a leaked admin API key must not be able to pull tenant data. Reuses the owner export
# path (backups.enqueue_set_export, the same per-app hourly limit, the same Job and 10-minute presigned link).

class AdminBackupSetsOut(BaseModel):
    app_id: int
    app_name: str
    owner_email: Optional[str] = None
    deleted: bool
    purge_after: Optional[datetime] = None  # deleted apps: their backups are purged then
    purged: bool = False
    backups: List[BackupSetOut]


def _admin_app_or_404(db: Session, app_id: int) -> models.App:
    app = db.get(models.App, app_id)
    if app is None:
        raise HTTPException(status_code=404, detail="We can't find that app.")
    return app


@admin_router.get("/apps/{app_id}/backup-sets", response_model=AdminBackupSetsOut, dependencies=[Depends(require_admin_session)])
def admin_list_backup_sets(app_id: int, db: Session = Depends(get_db)):
    """The app's backups (whole sets, newest first), also when the app is deleted and its owner can no longer see them."""
    app = _admin_app_or_404(db, app_id)
    cfg = db.get(models.AppBackupConfig, app.id)
    owner = db.get(models.User, app.owner_id)
    sets = backups.listed_sets(db, app.id, RUNS_SHOWN) if backups.enabled() else []
    live = backups.live_exports_by_set(db, app.id, [st.id for st, _ in sets]) if sets else {}
    deleted = app.deleted_at is not None
    return AdminBackupSetsOut(
        app_id=app.id, app_name=app.name, owner_email=projects.owners_label(db, app, owner.email if owner else "") or None, deleted=deleted,
        purge_after=cfg.deleted_retention_until if cfg and deleted else None, purged=bool(cfg and cfg.purged_at),
        backups=[_set_out(st, parts, live.get(st.id)) for st, parts in sets])


@admin_router.post("/apps/{app_id}/backup-sets/{set_id}/download", response_model=BackupExportOut, status_code=202,
                   dependencies=[Depends(require_admin_session)])
def admin_start_set_download(app_id: int, set_id: int, db: Session = Depends(get_db),
                             admin: models.User = Depends(require_admin_session)):
    """Queue the whole-backup .tar.gz package for any app (deleted ones too). Same limits as the owner path (3 per app per hour)."""
    app = _admin_app_or_404(db, app_id)
    _require_usable()
    st = _get_set_or_404(db, app, set_id)
    try:
        run, new = backups.enqueue_set_export(db, app, st)
    except backups.ExportRefused as exc:
        db.rollback()
        headers = {"Retry-After": str(exc.retry_after)} if exc.retry_after else None
        raise HTTPException(status_code=exc.status, detail=str(exc), headers=headers) from None
    db.commit()
    if new:
        audit.record(db, admin, "backup.download", "app", app.id,
                     f"set={st.id} kinds={','.join(p.kind for p in backups.set_parts(db, st))} export={run.id} admin"
                     + (" deleted_app" if app.deleted_at is not None else ""))
    return _export_out(db, app, run, None)


@admin_router.get("/apps/{app_id}/backup-exports/{export_id}", response_model=BackupExportOut,
                  dependencies=[Depends(require_admin_session)])
def admin_get_download(app_id: int, export_id: int, db: Session = Depends(get_db),
                       admin: models.User = Depends(require_admin_session), runner: BackupRunner = Depends(get_backup_runner)):
    """Poll an export; when ready, `url` is a fresh 10-minute presigned link (audited as backup.download_link)."""
    app = _admin_app_or_404(db, app_id)
    run = db.get(models.BackupRun, export_id)
    if run is None or run.app_id != app.id or run.trigger != "export":
        raise HTTPException(status_code=404, detail="We can't find that download.")
    out = _export_out(db, app, run, runner)
    if out.url:
        audit.record(db, admin, "backup.download_link", "app", app.id,
                     f"export={run.id} run={run.source_run_id}{backups.set_tag(run)} kind={run.kind} expires_in={config.BACKUP_EXPORT_URL_SECONDS} admin")
    return out
