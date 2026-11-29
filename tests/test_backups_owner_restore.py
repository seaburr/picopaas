"""Owner self-serve restore: POST /apps/{id}/backups/{run_id}/restore (over the app itself, with a safety backup first)."""
from datetime import timedelta

from app import backups, config, models
from tests.conftest import utcnow_naive
from tests.test_backups import (NOW, _ghost_like, _succeeded, admin, dl, on, other, runner, user)  # noqa: F401


def url(aid, run):
    return f"/apps/{aid}/backups/{run}/restore"


def go(client, aid, run, confirm="devlog", **kw):
    return client.post(url(aid, run), json={"confirm": confirm, **kw})


def audit_rows(db, action):
    db.expire_all()
    return db.query(models.AuditLog).filter_by(action=action).all()


def test_happy_path_safety_backup_then_restore(dl, user, db_session, runner):
    aid, run_db, _ = dl
    r = go(user, aid, run_db)
    assert r.status_code == 202, r.text
    body = r.json()
    assert body["trigger"] == "restore" and body["kind"] == "db" and body["status"] == "queued"
    assert body["source_run_id"] == run_db and body["safety_run_id"] is not None
    safety = db_session.get(models.BackupRun, body["safety_run_id"])
    assert (safety.kind, safety.trigger, safety.status, safety.app_id) == ("db", "manual", "queued", aid)
    assert db_session.get(models.BackupRun, body["id"]).set_id == safety.set_id
    # the safety backup starts; the restore waits for it
    backups.tick(db_session, runner, utcnow_naive())
    modes = [s.env["MODE"] for s in runner.started]
    assert modes == ["backup"] or "restore" not in modes
    assert db_session.get(models.BackupRun, body["id"]).status == "queued"
    runner.finish(runner.started[-1].name, {"snapshot_id": "5afe5afe", "bytes_added": 1, "repo_bytes": 2})
    backups.tick(db_session, runner, utcnow_naive())
    backups.tick(db_session, runner, utcnow_naive())
    spec = [s for s in runner.started if s.env["MODE"] == "restore"][-1]
    assert spec.env["SNAPSHOT"] == "d0d0d0d0" and spec.run_id == body["id"]
    assert db_session.get(models.BackupRun, body["id"]).status == "running"
    runs = {x["id"]: x for x in user.get(f"/apps/{aid}/backups").json()["runs"]}
    assert runs[body["id"]]["trigger"] == "restore" and runs[body["id"]]["source_run_id"] == run_db
    assert runs[body["safety_run_id"]]["status"] == "succeeded"


def test_restore_fails_without_restoring_when_safety_backup_fails(dl, user, db_session, runner):
    aid, run_db, _ = dl
    body = go(user, aid, run_db).json()
    backups.tick(db_session, runner, utcnow_naive())
    runner.fail(runner.started[-1].name, "boom")
    backups.tick(db_session, runner, utcnow_naive())
    backups.tick(db_session, runner, utcnow_naive())
    run = db_session.get(models.BackupRun, body["id"])
    assert run.status == "failed" and "safety backup" in run.error
    assert all(s.env["MODE"] != "restore" for s in runner.started)


def test_bucket_restore(dl, user, db_session, runner):
    aid, _, run_bk = dl
    r = go(user, aid, run_bk)
    assert r.status_code == 202 and r.json()["kind"] == "bucket"


def test_audit_and_event_without_secrets(dl, user, db_session):
    aid, run_db, _ = dl
    body = go(user, aid, run_db).json()
    (a,) = audit_rows(db_session, "backup.restore_requested")
    assert a.actor_email == "user@example.com" and a.target_id == str(aid)
    assert a.detail == f"run={body['id']} from_run={run_db} kind=db safety_run={body['safety_run_id']}"
    ev = db_session.query(models.AppEvent).filter_by(app_id=aid, kind="restore").one()
    assert "restore" in ev.message and "d0d0d0d0" not in ev.message


def test_wrong_confirm_422_and_nothing_queued(dl, user, db_session):
    aid, run_db, _ = dl
    for bad in ("Devlog", "devlog ", ""):
        r = go(user, aid, run_db, confirm=bad)
        assert r.status_code == 422 and "name" in str(r.json()["detail"])
    assert db_session.query(models.BackupRun).filter_by(trigger="restore").count() == 0


def test_validation_extra_field_and_missing_confirm(dl, user):
    aid, run_db, _ = dl
    assert go(user, aid, run_db, target_app_id=1).status_code == 422
    assert user.post(url(aid, run_db), json={}).status_code == 422


def test_anonymous_401(dl, make_client):
    aid, run_db, _ = dl
    assert go(make_client(), aid, run_db).status_code == 401


def test_other_users_app_404(dl, other, db_session):
    aid, run_db, _ = dl
    assert go(other, aid, run_db).status_code == 404
    assert db_session.query(models.BackupRun).filter_by(trigger="restore").count() == 0


def test_platform_admin_follows_the_same_rules(dl, admin, db_session):
    aid, run_db, _ = dl
    assert go(admin, aid, run_db, confirm="wrong").status_code == 422
    assert go(admin, aid, run_db).status_code == 202


def test_cross_app_run_404(dl, user, db_session):
    aid, run_db, _ = dl
    other_app = _ghost_like(user, db_session, "devlog-copy")
    foreign = _succeeded(db_session, other_app, "db", "f0f0f0f0")
    r = go(user, aid, foreign)
    assert r.status_code == 404
    assert go(user, aid, 99999).status_code == 404
    assert db_session.query(models.BackupRun).filter_by(trigger="restore").count() == 0


def test_failed_deleted_and_nonbackup_runs_refused(dl, user, db_session):
    aid, run_db, run_bk = dl
    r = db_session.get(models.BackupRun, run_db)
    r.status = "failed"
    db_session.commit()
    assert go(user, aid, run_db).status_code == 422
    r.status = "deleting"
    db_session.commit()
    assert go(user, aid, run_db).status_code == 409
    r.status = "deleted"
    db_session.commit()
    assert go(user, aid, run_db).status_code == 404
    x = db_session.get(models.BackupRun, run_bk)
    x.trigger = "export"
    db_session.commit()
    assert go(user, aid, run_bk).status_code == 422


def test_purged_repo_410(dl, user, db_session):
    aid, run_db, _ = dl
    db_session.get(models.AppBackupConfig, aid).purged_at = utcnow_naive()
    db_session.commit()
    assert go(user, aid, run_db).status_code == 410


def test_suspended_app_refused(dl, user, db_session):
    aid, run_db, _ = dl
    db_session.get(models.App, aid).status = "suspended"
    db_session.commit()
    assert go(user, aid, run_db).status_code == 403
    assert db_session.query(models.BackupRun).filter_by(trigger="restore").count() == 0


def test_suspended_project_refused_for_member_and_admin(dl, user, admin, db_session):
    aid, run_db, _ = dl
    app = db_session.get(models.App, aid)
    db_session.get(models.Project, app.project_id).status = "suspended"
    db_session.commit()
    assert go(user, aid, run_db).status_code == 403
    assert go(admin, aid, run_db).status_code == 403
    assert db_session.query(models.BackupRun).filter_by(trigger="restore").count() == 0


def test_second_restore_while_one_active_409(dl, user, db_session):
    aid, run_db, run_bk = dl
    assert go(user, aid, run_db).status_code == 202
    r = go(user, aid, run_bk)
    assert r.status_code == 409 and "already" in r.json()["detail"]
    assert db_session.query(models.BackupRun).filter_by(trigger="restore").count() == 1


def test_rate_limit_429_with_retry_after(dl, user, db_session, monkeypatch):
    aid, run_db, _ = dl
    monkeypatch.setattr(config, "OWNER_RESTORES_PER_DAY", 2)
    now = utcnow_naive()
    for i in range(2):
        db_session.add(models.BackupRun(app_id=aid, kind="db", trigger="restore", status="succeeded",
                                        created_at=now - timedelta(hours=1 + i), source_run_id=run_db))
    db_session.commit()
    r = go(user, aid, run_db)
    assert r.status_code == 429 and int(r.headers["Retry-After"]) > 0 and "2 times per day" in r.json()["detail"]
    # older than 24 h no longer counts
    for row in db_session.query(models.BackupRun).filter_by(trigger="restore").all():
        row.created_at = now - timedelta(hours=25)
    db_session.commit()
    assert go(user, aid, run_db).status_code == 202


def test_backups_not_usable(dl, user, monkeypatch):
    aid, run_db, _ = dl
    monkeypatch.setattr(config, "BACKUPS_ENABLED", False)
    assert go(user, aid, run_db).status_code == 422


def test_admin_disabled_app_403(dl, user, db_session):
    aid, run_db, _ = dl
    db_session.get(models.AppBackupConfig, aid).admin_disabled = True
    db_session.commit()
    assert go(user, aid, run_db).status_code == 403


def test_storage_full_blocks_with_clear_message(dl, user, db_session):
    aid, run_db, _ = dl
    db_session.get(models.AppBackupConfig, aid).db_repo_bytes = config.BACKUP_MAX_BYTES_PER_APP + 1
    db_session.commit()
    r = go(user, aid, run_db)
    assert r.status_code == 409 and "safety backup" in r.json()["detail"]


def test_admin_cross_app_route_unchanged(dl, admin, user, db_session):
    aid, run_db, _ = dl
    dst = _ghost_like(user, db_session, "devlog-copy")
    r = admin.post(f"/admin/backups/{run_db}/restore", json={"target_app_id": dst})
    assert r.status_code == 202
    assert db_session.get(models.BackupRun, r.json()["id"]).set_id is None
    assert admin.post(f"/admin/backups/{run_db}/restore", json={"target_app_id": aid}).status_code == 409


def test_safety_backup_protects_the_snapshot_being_restored(dl, user, db_session, runner):
    """K172: the safety backup's retention (keep one) used to forget the snapshot the owner picked, so every restore failed."""
    aid, run_db, _ = dl
    body = go(user, aid, run_db).json()
    backups.tick(db_session, runner, utcnow_naive())
    spec = runner.started[-1]
    assert spec.run_id == body["safety_run_id"] and spec.env["MODE"] == "backup"
    assert spec.env["PROTECT_SNAPSHOT"] == "d0d0d0d0"


def test_ordinary_backup_protects_nothing(dl, user, db_session, runner):
    aid, _, _ = dl
    assert user.post(f"/apps/{aid}/backups", json={"kinds": ["db"]}).status_code in (200, 202)
    backups.tick(db_session, runner, utcnow_naive())
    assert all("PROTECT_SNAPSHOT" not in s.env for s in runner.started)
