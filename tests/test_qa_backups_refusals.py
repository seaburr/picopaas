"""Backup delete/download refusals for a purged repository, a set already being deleted, a busy repo, and a failed
export cleanup. These guard data destruction paths, so each asserts that nothing was queued."""
from datetime import timedelta


from app import backups, models
from app.providers.backup import BackupRunnerError
from tests.test_backups import NOW, admin, on, other, runner, user  # noqa: F401
from tests.test_backups_sets import _mk_set, api, app_ctx, scoped, vols  # noqa: F401


def _set_url(aid, sid, tail=""):
    return f"/apps/{aid}/backups/sets/{sid}{tail}"


def _purge(db, aid):
    cfg = db.get(models.AppBackupConfig, aid)
    cfg.repo_password_enc = None
    db.commit()


def _delete_runs(db):
    return db.query(models.BackupRun).filter_by(trigger="delete").count()


def test_deleting_or_downloading_a_purged_backup_is_410_and_queues_nothing(app_ctx, user, db_session):
    aid = app_ctx
    sid, ids = _mk_set(db_session, aid, {"db": "succeeded"})
    _purge(db_session, aid)
    r = user.delete(_set_url(aid, sid))
    assert r.status_code == 410 and "purged" in r.json()["detail"]
    r = user.post(_set_url(aid, sid, "/download"))
    assert r.status_code == 410 and "purged" in r.json()["detail"]
    r = user.delete(f"/apps/{aid}/backups/{ids['db']}")
    assert r.status_code == 410
    assert _delete_runs(db_session) == 0
    assert db_session.get(models.BackupRun, ids["db"]).status == "succeeded"  # untouched


def test_set_already_deleting_or_deleted_is_refused(app_ctx, user, db_session):
    aid = app_ctx
    deleting, _ = _mk_set(db_session, aid, {"db": "succeeded"}, delete_status="deleting")
    r = user.delete(_set_url(aid, deleting))
    assert r.status_code == 409 and "already being deleted" in r.json()["detail"]
    r = user.post(_set_url(aid, deleting, "/download"))
    assert r.status_code == 404  # a set in any delete state is not downloadable
    gone, _ = _mk_set(db_session, aid, {"db": "succeeded"}, delete_status="deleted")
    assert user.delete(_set_url(aid, gone)).status_code == 404
    assert _delete_runs(db_session) == 0


def test_a_part_already_deleting_blocks_a_second_delete(app_ctx, user, db_session):
    aid = app_ctx
    sid, _ = _mk_set(db_session, aid, {"db": "deleting", "volume": "succeeded"})
    r = user.delete(_set_url(aid, sid))
    assert r.status_code == 409 and "already being deleted" in r.json()["detail"]
    assert user.post(_set_url(aid, sid, "/download")).status_code == 409  # and its package can't be built meanwhile


def test_delete_set_refused_while_the_repo_is_busy(app_ctx, user, db_session):
    aid = app_ctx
    old, _ = _mk_set(db_session, aid, {"db": "succeeded"})
    _mk_set(db_session, aid, {"db": "running"}, created=NOW + timedelta(minutes=5))  # another backup in the same db repo
    r = user.delete(_set_url(aid, old))
    assert r.status_code == 409 and "already queued or running" in r.json()["detail"]
    assert _delete_runs(db_session) == 0


def test_set_with_no_finished_part_has_nothing_to_download(app_ctx, user, db_session):
    aid = app_ctx
    sid, _ = _mk_set(db_session, aid, {"db": "failed", "volume": "failed"})
    r = user.post(_set_url(aid, sid, "/download"))
    assert r.status_code == 422 and "nothing to download" in r.json()["detail"]


def test_removing_a_ready_package_that_cannot_be_deleted_aborts_the_delete(app_ctx, user, db_session, runner, monkeypatch):
    aid = app_ctx
    sid, _ = _mk_set(db_session, aid, {"db": "succeeded"})
    assert user.post(_set_url(aid, sid, "/download")).status_code == 202
    exp = db_session.query(models.BackupRun).filter_by(trigger="export").one()
    exp.status, exp.finished_at = "succeeded", NOW  # a ready package that holds the backup
    db_session.commit()
    monkeypatch.setattr(backups, "_now", lambda now=None: NOW + timedelta(minutes=1) if now is None else now)

    def boom(keys):
        raise BackupRunnerError("storage down")

    monkeypatch.setattr(runner, "delete_exports", boom)
    r = user.delete(_set_url(aid, sid))
    assert r.status_code == 503 and "couldn't remove the prepared download" in r.json()["detail"]
    db_session.expire_all()
    assert _delete_runs(db_session) == 0 and db_session.get(models.BackupSet, sid).delete_status is None
    assert db_session.get(models.BackupRun, exp.id).status == "succeeded"  # still there: nothing half-deleted
