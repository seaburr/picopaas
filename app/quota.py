"""Quota polling (ARCHITECTURE.md: caps live in app/config.py).

`poll_quotas` refreshes sizes and flips resources read-only when they cross
their cap (and back when they drop under it). A failure on one resource is
logged and skipped; the over_quota flag only changes after the provider call
succeeded, so a failed flip is retried on the next poll.
"""
from __future__ import annotations

import logging
from typing import Any, Callable, Optional

from sqlalchemy.orm import Session

from app import crypto, models, notifications, resources
from app.config import (  # noqa: F401
    DB_QUOTA_BYTES, DEPLOY_TIMEOUT_MINUTES, PG_HARD_CAP_RATIO, STORAGE_QUOTA_BYTES, STORAGE_QUOTA_POLL_SECONDS,
)
from app.providers.base import MySQLAdmin, ObjectStore

log = logging.getLogger(__name__)

CAPACITY_WARN_PCT = 80
# How old an app's new bucket key has to be before the old one is revoked although the app's new pod isn't running. The
# next poll would be too late for the deploy timeout, so this is one poll less, and a little more for polls that vary.
KEY_WAIT_SECONDS = max(0, DEPLOY_TIMEOUT_MINUTES * 60 - STORAGE_QUOTA_POLL_SECONDS + 30)


def _summary(exc: Exception) -> str:
    from app.reconciler import _provider_error_summary

    return _provider_error_summary(exc)


def _mb(n: int) -> str:
    return f"{n / 1024 / 1024:.1f} MB"


def _bounce_app(app: models.App | None) -> None:
    """Roll the app's pod (same mechanism as the restart endpoint) so any database session we could not
    kill is closed when the old pod terminates. Caller commits."""
    if app is None or app.status in ("suspended", "pending"):
        return
    import uuid

    app.restart_nonce = uuid.uuid4().hex[:16]
    app.status = "pending"
    app.reset_retry()


def _poll_db(session: Session, row: models.AppDatabase, admin: MySQLAdmin) -> bool:
    """Returns True if the DB is over its limit.

    REVOKE alone does NOT stop an already-open session (MySQL applies database-level privilege changes only
    on the next USE), so the provider also kills the app user's sessions. While the DB stays over its cap we
    re-run the enforcement every poll: it is cheap, and it catches sessions that reconnected, or a kill that
    failed earlier. If the sessions could not be killed (no privilege, or invisible to the admin account),
    the app's pod is rolled once, on the flip, which closes its connections."""
    size = admin.db_size_bytes(row.app_id)
    try:
        app_password: str | None = crypto.decrypt(row.password_encrypted)
    except Exception:  # unreadable: the provider falls back to the admin kill, then the pod roll
        app_password = None
    limit = resources.db_quota_bytes(row.app)
    over = size > limit
    result: dict | None = None
    flipped = over != row.over_quota
    # PostgreSQL has no un-undoable REVOKE, so enforcement is two-stage (providers/postgres.py): stage 1 at the cap
    # (read-only default + kill sessions, overridable by the tenant), stage 2 (REVOKE CONNECT) past
    # PG_HARD_CAP_RATIO x the cap. Re-run every poll while over, like MySQL, so stage 2 escalates when it is reached.
    extra: dict = {}
    if getattr(row.server, "engine", "mysql") == "pg":
        extra["hard"] = size > limit * PG_HARD_CAP_RATIO
    if flipped:
        result = admin.set_read_only(row.app_id, over, app_password, **extra)
        row.over_quota = over
        if over:
            notifications.notify(session, row.app_id, "quota_exceeded", "The database reached its size limit and is read-only.")
        log.warning(
            "quota: app %s db write access %s (%s, limit %d MB)",
            row.app_id, "REVOKED" if over else "restored", _mb(size), limit // 1024 // 1024,
        )
    elif over:
        result = admin.set_read_only(row.app_id, True, app_password, **extra)
    if over and result is not None:
        killed, failed = result.get("killed", 0), result.get("failed", 0)
        path = result.get("path", "admin")
        # Via the app user the list is authoritative (0 listed = no other sessions); via admin, 0 listed may mean
        # the account can't see the app's threads, so it is unverified.
        unverified = bool(result.get("list_error")) or (result.get("listed", 0) == 0 and path not in ("app-user", "pg"))
        if flipped or killed or failed:
            log.warning(
                "quota: app %s db sessions: killed %d, failed %d%s (via %s)",
                row.app_id, killed, failed, ", listing failed" if result.get("list_error") else "", path,
            )
        if flipped and (failed or unverified):
            log.warning("quota: app %s: could not confirm open db sessions were killed; rolling the app", row.app_id)
            _bounce_app(row.app)
    row.size_bytes = size
    session.commit()
    return over


def apply_storage_state(session: Session, row: models.AppStorage, store: ObjectStore, size: int) -> bool:
    """Record `size`, and flip the bucket key read-only / read-write if the over-cap state changed.
    Returns True if over. Does NOT revoke old keys (see `revoke_stale_keys`)."""
    limit = resources.storage_quota_bytes(row.app)
    over = size > limit
    was, new_creds = row.access_key, None
    if over != row.over_quota:
        log.warning(
            "quota: app %s storage write access %s (%s, limit %d MB)",
            row.app_id, "REVOKED" if over else "restored", _mb(size), limit // 1024 // 1024,
        )
        new_creds = store.set_read_only(row.app_id, over)
        row.over_quota = over
        if over:
            notifications.notify(session, row.app_id, "quota_exceeded", "The storage bucket reached its size limit and is read-only.")
    try:
        if new_creds:
            # Spaces grants are immutable, so the key was replaced: persist it and
            # have the reconciler re-render the Secret and roll the pod.
            store_key(session, row, new_creds, was)
            # Never flip a suspended app to pending (that would un-suspend it); unsuspend requeues and the
            # reconciler then renders the new stored key.
            if row.app is not None and row.app.status not in ("error", "suspended"):
                row.app.status = "pending"
        row.size_bytes = size
        session.commit()
    except Exception:
        session.rollback()
        if new_creds:  # stored (old) key keeps working; drop the unpersisted new one
            try:
                store.delete_key(row.app_id, new_creds["access_key"])
            except Exception:
                log.warning("could not discard unpersisted key for app %s", row.app_id)
        raise
    return over


def store_key(session: Session, row: models.AppStorage, creds: dict[str, Any], was: str) -> None:
    """Store an app's new bucket key in place of `was`, unless a rotation or a quota check stored another one meanwhile: the last one to
    write would bring back the rights of a key that was just replaced. Caller commits."""
    changed = session.query(models.AppStorage).filter_by(id=row.id, access_key=was).update(
        {"access_key": creds["access_key"], "secret_key_encrypted": crypto.encrypt(creds["secret_key"])})
    if not changed:
        raise RuntimeError("the bucket's key was changed at the same time")


def revoke_stale_keys(row: models.AppStorage, store: ObjectStore) -> None:
    """Delete every key but the stored one, once the app's pods have that one.

    The running pod holds the old key until the reconciler has replaced it. Revoking it earlier makes reads AND writes
    fail with InvalidAccessKeyId, for good if the new pod can't start (K259). So an app that isn't running its latest
    version keeps the old key, and with it the right to write over the cap, but never longer than a deploy may take
    (KEY_WAIT_SECONDS). The age of the new key counts, which another deploy can't reset. Also runs on every poll, so a
    revoke that failed earlier is retried."""
    rolling = row.app is not None and row.app.status in ("pending", "deploying", "error")
    try:
        store.revoke_other_keys(row.app_id, row.access_key, KEY_WAIT_SECONDS if rolling else 0)
    except Exception:
        log.warning("could not revoke old storage key for app %s", row.app_id)


def _poll_storage(session: Session, row: models.AppStorage, store: ObjectStore) -> bool:
    size = store.bucket_size_bytes(row.app_id)
    before = row.access_key
    over = apply_storage_state(session, row, store, size)
    if row.access_key == before:  # nothing was swapped now; clean up leftovers of an earlier swap
        revoke_stale_keys(row, store)
    return over


def poll_quotas(
    session: Session,
    *,
    mysql_admin_factory: Callable[[Any], MySQLAdmin],
    object_store: ObjectStore,
    databases: bool = True,
    storage: bool = True,
) -> None:
    dbs = buckets = over_n = 0
    if databases:
        for row in session.query(models.AppDatabase).all():
            app_id = row.app_id
            try:
                over_n += bool(_poll_db(session, row, mysql_admin_factory(row.server)))
                dbs += 1
            except Exception as exc:
                session.rollback()
                log.warning("quota: db check/enforcement failed for app %s: %s", app_id, _summary(exc))
    if storage:
        for srow in session.query(models.AppStorage).all():
            app_id = srow.app_id
            try:
                over_n += bool(_poll_storage(session, srow, object_store))
                buckets += 1
            except Exception as exc:
                session.rollback()
                log.warning("quota: storage check/enforcement failed for app %s: %s", app_id, _summary(exc))
    log.info("quota poll: %d dbs, %d buckets checked, %d over limit", dbs, buckets, over_n)


def check_app_quota(
    session: Session, app: models.App, *, mysql_admin_factory: Callable[[Any], MySQLAdmin], object_store: Optional[ObjectStore],
) -> None:
    """Run this one app's DB + storage quota check now (used after an admin changes its quotas, so a raised limit
    restores a revoked app immediately instead of at the next poll). Failures are logged; the poll retries."""
    if app.database is not None:
        try:
            _poll_db(session, app.database, mysql_admin_factory(app.database.server))
        except Exception as exc:  # noqa: BLE001
            session.rollback()
            log.warning("quota: db check failed for app %s: %s", app.id, _summary(exc))
    if app.storage is not None and object_store is not None:
        try:
            _poll_storage(session, app.storage, object_store)
        except Exception as exc:  # noqa: BLE001
            session.rollback()
            log.warning("quota: storage check failed for app %s: %s", app.id, _summary(exc))


def capacity_summary(session: Session) -> list[dict]:
    out = []
    for server in session.query(models.DbServer).order_by(models.DbServer.id).all():
        used = session.query(models.AppDatabase).filter_by(db_server_id=server.id).count()
        pct = round(100 * used / server.max_databases, 1) if server.max_databases else 100.0
        out.append(
            {
                "name": server.name,
                "status": server.status,
                "used": used,
                "max_databases": server.max_databases,
                "pct": pct,
                "warn": pct >= CAPACITY_WARN_PCT,
            }
        )
    return out
