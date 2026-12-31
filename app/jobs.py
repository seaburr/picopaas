"""Scheduled jobs (cron) and one-off runs of an app.

Both run the app's own pod spec (k8s_manifests.app_pod_spec: same pinned image, Secret env, resource caps, non-root, no
service-account token) with `command` as the entrypoint, in the app's namespace, so the namespace's NetworkPolicies and
ResourceQuota apply to them exactly as to the app. A job pod needs quota headroom (the ResourceQuota carries one extra
app-sized pod, k8s_manifests.resource_quota_manifest(job_pod=True)); a second job pod at the same time fails with
"exceeded quota" and the run shows that reason instead of squeezing the app. Job pods never mount the app's volume.
"""
from __future__ import annotations

import hashlib
import json
import logging
import re
from datetime import datetime, timedelta, timezone
from typing import Any, Optional

from sqlalchemy import select
from sqlalchemy.orm import Session

from app import config, cronspec, crypto, image_check, k8s_manifests, models, resources
from app.log_redact import MASK, redact_line
from app.providers.base import KubeProvider

log = logging.getLogger(__name__)

ACTIVE_PHASES = ("pending", "running")
PENDING_GRACE = timedelta(seconds=90)  # a freshly created Job may not be listed yet


class JobInputError(ValueError):
    pass


NAME_RE = re.compile(r"^[a-z0-9]([a-z0-9-]*[a-z0-9])?\Z")  # \Z, not $: no trailing newline
SOURCE_USER, SOURCE_KAISEN = "user", "kaisen"


def validate_declared(items: Any) -> list[dict[str, Any]]:
    """The `jobs` list of a kaisen.json: [{name, schedule, command}], same rules as the jobs API, unique names, at most
    JOBS_MAX_PER_APP. Returns normalised dicts."""
    if items in (None, False):
        return []
    if not isinstance(items, list):
        raise JobInputError('"jobs" must be a list of {"name", "schedule", "command"} objects.')
    if len(items) > config.JOBS_MAX_PER_APP:
        raise JobInputError(f'"jobs" can declare at most {config.JOBS_MAX_PER_APP} jobs.')
    out, seen = [], set()
    for it in items:
        if not isinstance(it, dict) or set(it) - {"name", "schedule", "command"}:
            raise JobInputError('Each job must look like {"name": "cleanup", "schedule": "0 3 * * *", "command": ["python", "jobs/cleanup.py"]}.')
        name = it.get("name")
        if not isinstance(name, str) or not 0 < len(name) <= config.JOB_NAME_MAX or not NAME_RE.match(name):
            raise JobInputError(f'Job name {name!r}: use 1-{config.JOB_NAME_MAX} lowercase letters, digits and hyphens, starting and ending with a letter or digit.')
        if name in seen:
            raise JobInputError(f'Job name "{name}" is declared twice.')
        seen.add(name)
        try:
            schedule = cronspec.validate(it.get("schedule"))
        except cronspec.ScheduleError as exc:
            raise JobInputError(f'Job "{name}": {exc}') from None
        try:
            command = validate_command(it.get("command"))
        except JobInputError as exc:
            raise JobInputError(f'Job "{name}": {exc}') from None
        out.append({"name": name, "schedule": schedule, "command": command})
    return out


def check_declared_fit(session: Session, app_id: int | None, declared: list[dict[str, Any]]) -> None:
    """Refuse (JobInputError) when a declared job would clash with a user-created job of the same name or push the app
    past JOBS_MAX_PER_APP together with the user's own jobs."""
    if app_id is None:
        return
    rows = session.execute(select(models.AppJob).where(models.AppJob.app_id == app_id,
                                                       models.AppJob.pending_delete.is_(False))).scalars().all()
    mine = {r.name for r in rows if r.source == SOURCE_USER}
    for d in declared:
        if d["name"] in mine:
            raise JobInputError(f'This app already has a job named "{d["name"]}" that you created. Rename the one in kaisen.json or delete yours.')
    if len(mine) + len(declared) > config.JOBS_MAX_PER_APP:
        raise JobInputError(f"An app can have at most {config.JOBS_MAX_PER_APP} scheduled jobs and {len(mine)} of them were "
                            "created by hand. Remove some from kaisen.json or delete one of yours.")


def sync_declared(session: Session, app_id: int, declared: list[dict[str, Any]]) -> None:
    """Make the Kaisen-owned AppJob rows of the app equal `declared` (create / update / mark for removal). Rows with
    source 'user' are never touched; the reconciler applies the CronJobs. Does not commit."""
    rows = session.execute(select(models.AppJob).where(models.AppJob.app_id == app_id)).scalars().all()
    by_name = {r.name: r for r in rows}
    want = {d["name"]: d for d in declared}
    for r in rows:
        if r.source == SOURCE_KAISEN and r.name not in want and not r.pending_delete:
            r.pending_delete = True
    for name, d in want.items():
        r = by_name.get(name)
        if r is None:
            session.add(models.AppJob(app_id=app_id, name=name, schedule=d["schedule"], command=d["command"],
                                      source=SOURCE_KAISEN))
        elif r.source == SOURCE_KAISEN:  # a pending_delete row of ours is revived (the unique name is still taken)
            r.schedule, r.command, r.pending_delete = d["schedule"], d["command"], False


def validate_command(command: Any) -> list[str]:
    """argv list: 1..N non-empty strings, no NUL, length-capped. No shell is involved unless the user writes `sh -c`."""
    if not isinstance(command, list) or not command:
        raise JobInputError("The command must be a non-empty list of arguments.")
    if len(command) > config.JOB_COMMAND_MAX_ARGS:
        raise JobInputError(f"The command can have at most {config.JOB_COMMAND_MAX_ARGS} arguments.")
    total = 0
    for a in command:
        if not isinstance(a, str) or not a:
            raise JobInputError("Every argument must be a non-empty string.")
        if len(a) > config.JOB_ARG_MAX:
            raise JobInputError(f"An argument can be at most {config.JOB_ARG_MAX} characters.")
        if "\x00" in a:
            raise JobInputError("Arguments can't contain NUL characters.")
        total += len(a)
    if total > config.JOB_COMMAND_MAX_TOTAL:
        raise JobInputError(f"The command can be at most {config.JOB_COMMAND_MAX_TOTAL} characters in total.")
    return list(command)


def _template(app: models.App, kind: str, ref_id: int, command: list[str]) -> dict[str, Any]:
    e = resources.effective(app)
    return k8s_manifests.job_pod_template(
        app.id, image_check.pinned_image(app), e, command, kind, ref_id,
        port=app.port, user_env={ev.key: "" for ev in app.env_vars}, run_as_uid=app.run_as_uid,
        db_ca=bool(app.want_db and app.database is not None and app.database.server.ca_cert),
    )


def asleep(app: models.App) -> bool:
    return app.status in ("suspended", "sleeping") or bool(app.sleeping)


def cronjob_for(app: models.App, job: models.AppJob) -> dict[str, Any]:
    return k8s_manifests.cronjob_manifest(
        app.id, job.id, job.name, cronspec.effective(job.schedule, app.id), _template(app, "cron", job.id, list(job.command)),
        suspend=(not job.enabled) or asleep(app))


def _hash(manifest: dict[str, Any]) -> str:
    return hashlib.sha256(json.dumps(manifest, sort_keys=True, default=str).encode()).hexdigest()


def sync_app(session: Session, app: models.App, kube: KubeProvider) -> None:
    """Make the namespace's CronJobs match the app's AppJob rows (idempotent). A re-pinned image, a changed limit,
    sleep/suspend and a missing CronJob (cluster rebuilt) all show up as a different hash or a missing name."""
    ns = k8s_manifests.namespace_name(app.id)
    jobs = session.execute(select(models.AppJob).where(models.AppJob.app_id == app.id).order_by(models.AppJob.id)).scalars().all()
    existing = {c["name"] for c in kube.list_cronjobs(ns)}
    wanted: set[str] = set()
    for j in jobs:
        if j.pending_delete:
            continue
        try:
            cronspec.parse(j.schedule)  # a stored row that no longer validates is skipped, never fails the whole app's sync
        except cronspec.ScheduleError:
            log.warning("app %s: job %s has an invalid stored schedule; skipped", app.id, j.id)
            continue
        m = cronjob_for(app, j)
        name = m["metadata"]["name"]
        wanted.add(name)
        h = _hash(m)
        if name not in existing or j.applied_hash != h:
            kube.apply([m])
            j.applied_hash = h
    for name in sorted(existing - wanted):
        kube.delete_cronjob(ns, name)
    if asleep(app):  # K229: suspend / sleep also stop a cron or one-off pod that is already running
        stop_running_jobs(session, app, kube, "suspended" if app.status == "suspended" else "sleeping")
    for j in jobs:
        if j.pending_delete:
            session.delete(j)
    session.commit()


def needs_headroom(session: Session, app_id: int) -> bool:
    """K228: the ResourceQuota's extra app-sized pod is only for apps with an enabled job or an active run."""
    if session.execute(select(models.AppJob.id).where(
            models.AppJob.app_id == app_id, models.AppJob.enabled.is_(True), models.AppJob.pending_delete.is_(False)
    ).limit(1)).first() is not None:
        return True
    return session.execute(select(models.AppRun.id).where(
        models.AppRun.app_id == app_id, models.AppRun.active_slot.is_not(None)).limit(1)).first() is not None


def raise_quota(session: Session, app: models.App, kube: KubeProvider) -> None:
    """Apply the app's ResourceQuota with job headroom NOW (before a Job / CronJob is created in its namespace). The stored
    render hash is cleared so the next reconcile re-renders and shrinks the quota again once no jobs or runs remain."""
    from app import reconciler
    eff = resources.effective(app)
    try:
        used = kube.get_used_limits(k8s_manifests.namespace_name(app.id))
    except Exception:  # noqa: BLE001 - the steady-state quota is still right
        used = None
    vb = reconciler._volume_backup_of(app, eff)
    kube.apply([k8s_manifests.resource_quota_manifest(
        app.id, eff, used, custom_domain=bool(app.custom_domain and app.custom_domain_status == "active"),
        replicas=1 if reconciler._volume_of(app) else max(1, app.replicas or 1), volume=reconciler._volume_of(app),
        backup_pod=vb["pod"] if vb else None, job_pod=True)])
    app.rendered_hash = None
    session.commit()


def stop_running_jobs(session: Session, app: models.App, kube: KubeProvider, why: str) -> None:
    """K229: delete the app's in-flight Job pods (cron firings and one-off runs); open runs are marked stopped."""
    ns = k8s_manifests.namespace_name(app.id)
    for j in kube.list_jobs(ns):
        if j.get("phase") in ACTIVE_PHASES:
            kube.delete_job(ns, j["name"])
    runs = session.execute(select(models.AppRun).where(
        models.AppRun.app_id == app.id, models.AppRun.active_slot.is_not(None))).scalars().all()
    for r in runs:
        r.active_slot = None
        r.stop_reason = f"stopped: app {why}"
    if runs:
        session.commit()


def headroom_app_ids(session: Session) -> set[int]:
    """needs_headroom for every app at once (two queries per reconcile pass, not two per app)."""
    ids = set(session.execute(select(models.AppJob.app_id).where(
        models.AppJob.enabled.is_(True), models.AppJob.pending_delete.is_(False)).distinct()).scalars().all())
    ids |= set(session.execute(select(models.AppRun.app_id).where(models.AppRun.active_slot.is_not(None)).distinct()).scalars().all())
    return ids


def reconcile_jobs(session: Session, kube: KubeProvider) -> None:
    """Called from reconcile_all each tick: apps with jobs get their CronJobs synced; a failure on one app is logged only."""
    app_ids = set(session.execute(select(models.AppJob.app_id).distinct()).scalars().all())
    app_ids |= set(session.execute(select(models.AppRun.app_id).where(models.AppRun.active_slot.is_not(None))).scalars().all())
    for app_id in sorted(app_ids):
        app = session.get(models.App, app_id)
        if app is None or app.deleted_at is not None or app.status not in ("running", "sleeping", "suspended", "error"):
            continue
        try:
            sync_app(session, app, kube)
        except Exception as exc:  # noqa: BLE001 - retried next tick; never break the sweep
            session.rollback()
            log.warning("app %s: syncing cron jobs failed: %s", app_id, type(exc).__name__)
    reap_runs(session, kube)


# --- one-off runs ---------------------------------------------------------------------------------------------------

def _aware(dt: Optional[datetime]) -> Optional[datetime]:
    if dt is None:
        return None
    return dt if dt.tzinfo else dt.replace(tzinfo=timezone.utc)


def _now() -> datetime:
    return datetime.now(timezone.utc)


def _expired(run: models.AppRun, j: Optional[dict[str, Any]], now: datetime) -> bool:
    """True when the Job should have ended by now but never reported (the cluster's own deadline can lag)."""
    if j is not None and j.get("phase") not in ACTIVE_PHASES:
        return False
    since = _aware(j.get("started_at")) if j and j.get("started_at") else None
    since = since or _aware(run.created_at)
    return now > since + timedelta(seconds=run.deadline_seconds + config.RUN_EXPIRY_GRACE_SECONDS)


def run_status(run: models.AppRun, jobs_by_name: dict[str, dict[str, Any]], now: Optional[datetime] = None) -> dict[str, Any]:
    """status: pending | running | succeeded | failed | expired (Job gone: finished more than an hour ago, or never started)."""
    now = now or _now()
    if run.stop_reason:  # stopped by the platform (app suspended / asleep / timed out): the Job is deleted, so report why
        return {"status": "failed", "reason": run.stop_reason, "started_at": None, "finished_at": None,
                "exit_code": run.exit_code}
    j = jobs_by_name.get(k8s_manifests.run_job_name(run.id))
    if j is not None:
        if _expired(run, j, now):
            return {"status": "failed", "reason": "timed out", "started_at": j.get("started_at"), "finished_at": None,
                    "exit_code": None, "expire": True}
        return {"status": j["phase"], "reason": j.get("reason"), "started_at": j.get("started_at"),
                "finished_at": j.get("finished_at"), "exit_code": j.get("exit_code")}
    if run.exit_code is not None or run.result_reason:  # finished earlier; the Job (and its pod) are gone
        return {"status": "failed", "reason": run.result_reason, "started_at": None, "finished_at": None,
                "exit_code": run.exit_code}
    if now - _aware(run.created_at) < PENDING_GRACE:
        return {"status": "pending", "reason": None, "started_at": None, "finished_at": None, "exit_code": None}
    return {"status": "expired", "reason": None, "started_at": None, "finished_at": None, "exit_code": None}


def jobs_index(kube: KubeProvider, app_id: int) -> dict[str, dict[str, Any]]:
    return {j["name"]: j for j in kube.list_jobs(k8s_manifests.namespace_name(app_id))}


def settle(session: Session, runs: list[models.AppRun], index: dict[str, dict[str, Any]],
           kube: Optional[KubeProvider] = None) -> dict[int, dict[str, Any]]:
    """Status of each run; a finished one frees the app's active slot (and keeps its exit code) so the next run may start.
    A run past its timeout plus grace that the Job never reported is marked failed and its Job deleted."""
    out: dict[int, dict[str, Any]] = {}
    dirty = False
    for r in runs:
        st = run_status(r, index)
        if st.pop("expire", False) and r.active_slot is not None:
            r.stop_reason = "timed out"
            r.result_reason = "timed out"
            if kube is not None:
                try:
                    kube.delete_job(k8s_manifests.namespace_name(r.app_id), k8s_manifests.run_job_name(r.id))
                except Exception as exc:  # noqa: BLE001 - the reconciler retries through reap_runs
                    log.warning("run %s: deleting the expired Job failed: %s", r.id, type(exc).__name__)
            dirty = True
        out[r.id] = st
        if st["status"] == "failed" and r.exit_code is None and st.get("exit_code") is not None:
            r.exit_code = st["exit_code"]
            dirty = True
        if st["status"] == "failed" and not r.result_reason and st.get("reason"):
            r.result_reason = str(st["reason"])[:120]
            dirty = True
        if r.active_slot is not None and st["status"] not in ACTIVE_PHASES:
            r.active_slot = None
            dirty = True
    if dirty:
        session.commit()
    return out


def reap_runs(session: Session, kube: KubeProvider) -> None:
    """Free the active slot of runs that finished (or vanished) without anyone polling them."""
    active = session.execute(select(models.AppRun).where(models.AppRun.active_slot.is_not(None))).scalars().all()
    by_app: dict[int, list[models.AppRun]] = {}
    for r in active:
        by_app.setdefault(r.app_id, []).append(r)
    for app_id, runs in by_app.items():
        try:
            settle(session, runs, jobs_index(kube, app_id), kube)
        except Exception as exc:  # noqa: BLE001
            session.rollback()
            log.warning("app %s: reading runs failed: %s", app_id, type(exc).__name__)


def run_manifest(app: models.App, run: models.AppRun) -> dict[str, Any]:
    return k8s_manifests.run_job_manifest(app.id, run.id, _template(app, "run", run.id, list(run.command)),
                                          run.deadline_seconds)


def prune_runs(session: Session, app_id: int) -> None:
    keep = session.execute(select(models.AppRun.id).where(models.AppRun.app_id == app_id)
                           .order_by(models.AppRun.id.desc()).limit(config.RUN_HISTORY_KEEP)).scalars().all()
    if len(keep) == config.RUN_HISTORY_KEEP:
        session.query(models.AppRun).filter(models.AppRun.app_id == app_id, models.AppRun.id < min(keep),
                                            models.AppRun.active_slot.is_(None)).delete(synchronize_session=False)
        session.commit()


# --- logs -----------------------------------------------------------------------------------------------------------

def _secret_values(app: models.App) -> list[str]:
    """Values of everything the app's Secret holds that could end up in a log (env vars, database and storage credentials)."""
    from app import reconciler
    sources = [lambda e=e: [crypto.decrypt(e.value_encrypted)] for e in app.env_vars]
    if app.want_db and app.database is not None:
        sources.append(lambda: list(reconciler._db_refs(app).values()))
    if app.want_storage and app.storage is not None:
        sources.append(lambda: list(reconciler._storage_refs(app).values()))
    vals: list[str] = []
    for read in sources:
        try:
            vals += read()
        except ValueError:  # K256: only this one is unknown
            continue
    return sorted({v for v in vals if isinstance(v, str) and len(v) >= 6}, key=len, reverse=True)


def clean_logs(app: models.App, lines: list[str], tail: int) -> tuple[list[str], bool]:
    """Last `tail` lines with the app's own secret values and the platform's secret patterns masked, capped to
    config.RUN_LOG_MAX_BYTES (oldest lines drop first). Returns (lines, truncated)."""
    secrets = _secret_values(app)
    out: list[str] = []
    for ln in lines[-tail:]:
        for s in secrets:
            ln = ln.replace(s, MASK)
        out.append(redact_line(ln))
    truncated = len(lines) > tail
    total = 0
    kept: list[str] = []
    for ln in reversed(out):
        total += len(ln.encode("utf-8", "replace")) + 1
        if total > config.RUN_LOG_MAX_BYTES:
            truncated = True
            break
        kept.append(ln)
    return list(reversed(kept)), truncated
