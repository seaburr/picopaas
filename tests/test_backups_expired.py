"""Retention forgets snapshots: the platform learns about it (marker), marks the runs expired and refuses to restore them."""
from datetime import timedelta

from app import backups, config, models
from app.providers.backup import parse_pod_output
from tests.conftest import utcnow_naive
from tests.test_backups import (NOW, _ghost_like, _restore, _succeeded, admin, dl, on, pair, runner, user)  # noqa: F401

FULL = "d0d0d0d0" + "1" * 56


def url(aid, run):
    return f"/apps/{aid}/backups/{run}/restore"


def runs_of(db, trigger):
    db.expire_all()
    return db.query(models.BackupRun).filter_by(trigger=trigger).all()


# --- marker parsing ---

def test_marker_collects_only_64_hex_ids_before_the_result():
    lines = ["PICOPAAS_STEP applying retention", f"PICOPAAS_FORGOTTEN {FULL} not-hex {'A' * 64} {'2' * 63} -x {'3' * 64}",
             'PICOPAAS_RESULT {"snapshot_id":"cafe0123","bytes_added":1,"repo_bytes":2}']
    result, error = parse_pod_output(lines)
    assert error is None and result["snapshot_id"] == "cafe0123"
    assert result["forgotten"] == [FULL, "3" * 64]


def test_marker_without_a_result_or_with_garbage_adds_nothing():
    assert parse_pod_output([f"PICOPAAS_FORGOTTEN {FULL}"]) == (None, None)
    result, _ = parse_pod_output(["PICOPAAS_FORGOTTEN zzz", 'PICOPAAS_RESULT {"pruned":true}'])
    assert "forgotten" not in result


# --- expiry marking ---

def _finish_backup(db, runner, aid, forgotten):
    _, (mine,) = backups.enqueue_set(db, db.get(models.App, aid), ["db"], "manual", utcnow_naive())
    db.commit()
    backups.tick(db, runner, utcnow_naive())
    name = [s.name for s in runner.started if s.run_id == mine.id][0]
    runner.finish(name, {"snapshot_id": "5afe5afe", "bytes_added": 1, "repo_bytes": 2, "forgotten": forgotten})
    backups.tick(db, runner, utcnow_naive())


def test_forgotten_snapshot_marks_matching_runs_of_that_app_and_kind_only(dl, user, db_session, runner):
    aid, run_db, run_bk = dl
    other = _ghost_like(user, db_session, "elsewhere")
    other_run = _succeeded(db_session, other, "db", "d0d0d0d0")  # same short id, other app
    _finish_backup(db_session, runner, aid, [FULL])
    db_session.expire_all()
    assert db_session.get(models.BackupRun, run_db).snapshot_expired_at is not None
    assert db_session.get(models.BackupRun, run_bk).snapshot_expired_at is None  # other kind
    assert db_session.get(models.BackupRun, other_run).snapshot_expired_at is None  # other app
    new = [r for r in runs_of(db_session, "manual") if r.snapshot_id == "5afe5afe"][0]
    assert new.snapshot_expired_at is None


def test_non_hex_forgotten_entries_are_ignored(dl, user, db_session, runner):
    aid, run_db, _ = dl
    _finish_backup(db_session, runner, aid, ["d0d0d0d0", "not hex", 7, "D0D0D0D0" + "1" * 56])
    assert db_session.get(models.BackupRun, run_db).snapshot_expired_at is None


def test_api_lists_expired_runs_and_parts(dl, user, db_session, runner):
    aid, run_db, _ = dl
    db_session.get(models.BackupRun, run_db).snapshot_expired_at = utcnow_naive()
    db_session.commit()
    body = user.get(f"/apps/{aid}/backups").json()
    assert [r for r in body["runs"] if r["id"] == run_db][0]["snapshot_expired_at"] is not None
    assert [r for r in body["runs"] if r["trigger"] != "restore" and r["id"] != run_db][0]["snapshot_expired_at"] is None


# --- refusals ---

def test_owner_restore_of_an_expired_run_is_409_without_slot_or_safety_backup(dl, user, db_session, runner):
    aid, run_db, _ = dl
    db_session.get(models.BackupRun, run_db).snapshot_expired_at = utcnow_naive()
    db_session.commit()
    r = user.post(url(aid, run_db), json={"confirm": "devlog"})
    assert r.status_code == 409 and "removed by retention" in r.json()["detail"]
    assert runs_of(db_session, "restore") == [] and runs_of(db_session, "manual") == []
    assert backups.owner_restores_in_window(db_session, aid) == [] and runner.started == []


def test_admin_restore_of_an_expired_run_is_409_and_queues_nothing(pair, admin, db_session, runner):
    src, dst, rdb, _ = pair
    db_session.get(models.BackupRun, rdb).snapshot_expired_at = utcnow_naive()
    db_session.commit()
    r = _restore(admin, rdb, dst)
    assert r.status_code == 409 and "removed by retention" in r.json()["detail"]
    assert runs_of(db_session, "restore") == []


# --- failed restore: refund and self-healing ---

def test_snapshot_not_found_restore_is_refunded_and_expires_its_source(dl, user, db_session, runner, monkeypatch):
    aid, run_db, _ = dl
    monkeypatch.setattr(config, "OWNER_RESTORES_PER_DAY", 1)
    body = user.post(url(aid, run_db), json={"confirm": "devlog"}).json()
    backups.tick(db_session, runner, utcnow_naive())
    runner.finish(runner.started[-1].name, {"snapshot_id": "5afe5afe", "bytes_added": 1, "repo_bytes": 2})
    backups.tick(db_session, runner, utcnow_naive())
    backups.tick(db_session, runner, utcnow_naive())
    restore_name = [s.name for s in runner.started if s.env["MODE"] == "restore"][-1]
    runner.fail(restore_name, "restoring the snapshot from the repository failed: snapshot not found")
    backups.tick(db_session, runner, utcnow_naive())
    db_session.expire_all()
    run = db_session.get(models.BackupRun, body["id"])
    assert run.status == "failed" and "snapshot not found" in run.error
    assert db_session.get(models.BackupRun, run_db).snapshot_expired_at is not None
    assert backups.owner_restores_in_window(db_session, aid) == []  # refunded: the one slot is free again
    # the expired run is refused, a newer one is not: no slot was lost
    assert user.post(url(aid, run_db), json={"confirm": "devlog"}).status_code == 409
    assert user.post(url(aid, body["safety_run_id"]), json={"confirm": "devlog"}).status_code == 202


def test_other_failed_restores_still_count(dl, user, db_session):
    aid, run_db, _ = dl
    now = utcnow_naive()
    db_session.add(models.BackupRun(app_id=aid, kind="db", trigger="restore", status="failed", created_at=now,
                                    error="restoring the snapshot from the repository failed: access denied"))
    db_session.add(models.BackupRun(app_id=aid, kind="db", trigger="restore", status="failed", created_at=now - timedelta(hours=1),
                                    error="restoring the snapshot from the repository failed: snapshot not found"))
    db_session.commit()
    assert len(backups.owner_restores_in_window(db_session, aid, now)) == 1


def test_keep_last_reaches_the_job_env(dl, user, db_session, runner):
    aid, _, _ = dl
    backups.enqueue_set(db_session, db_session.get(models.App, aid), ["db"], "manual", utcnow_naive())
    db_session.commit()
    backups.tick(db_session, runner, utcnow_naive())
    assert runner.started[-1].env["KEEP_LAST"] == str(config.BACKUP_KEEP_LAST) == "3"
