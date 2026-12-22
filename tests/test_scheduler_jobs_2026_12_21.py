"""Leader-only scheduler jobs: not leader = nothing runs; leader = work runs and the session closes; a failing job
rolls back, closes and never raises (it would otherwise kill the APScheduler thread's job for good)."""
import importlib
import logging

import pytest

from app import config, scheduler


class _Session:
    def __init__(self):
        self.rollbacks = 0
        self.closed = 0

    def rollback(self):
        self.rollbacks += 1

    def close(self):
        self.closed += 1


# (job name, module that holds the work, attribute the job calls, extra patches as {module: {attr: value}})
JOBS = [
    ("audit_purge_job", "app.audit", "purge_old", {}),
    ("security_alerts_job", "app.security_alerts", "run", {}),
    ("kaisen_upload_sweep_job", "app.kaisen.uploads", "sweep_orphans", {}),
    ("notifications_job", "app.notifications", "deliver_due", {"app.dependencies": {"get_notifier": lambda: object()},
                                                        "app.notifications": {"purge_old": lambda db: 0}}),
    ("metrics_sample_job", "app.health", "sample_app_metrics", {"app.dependencies": {"get_kube": lambda: object()}}),
    ("backup_job", "app.backups", "tick", {"app.backups": {"usable": lambda: True},
                                            "app.providers.backup": {"KubeBackupRunner": lambda: object()}}),
    ("backup_sweep_job", "app.backup_sweeper", "sweep", {"app.backups": {"usable": lambda: True},
                                                          "app.providers.backup": {"KubeBackupRunner": lambda: object()}}),
]


@pytest.fixture
def sess(monkeypatch):
    s = _Session()
    monkeypatch.setattr(scheduler, "SessionLocal", lambda: s)
    monkeypatch.setattr(config, "AUDIT_RETENTION_DAYS", 30)
    return s


def _arm(monkeypatch, module, attr, extra, impl):
    for mod, attrs in extra.items():
        for name, value in attrs.items():
            monkeypatch.setattr(importlib.import_module(mod), name, value)
    monkeypatch.setattr(importlib.import_module(module), attr, impl)


@pytest.mark.parametrize("job,module,attr,extra", JOBS)
def test_follower_replica_does_nothing(job, module, attr, extra, sess, monkeypatch):
    calls = []
    _arm(monkeypatch, module, attr, extra, lambda *a, **k: calls.append(a) or 0)
    monkeypatch.setattr(scheduler, "try_acquire_leader", lambda: False)
    getattr(scheduler, job)()
    assert calls == [] and sess.closed == 0


@pytest.mark.parametrize("job,module,attr,extra", JOBS)
def test_leader_runs_the_work_and_closes_the_session(job, module, attr, extra, sess, monkeypatch, caplog):
    calls = []
    _arm(monkeypatch, module, attr, extra, lambda *a, **k: calls.append(a) or 3)
    monkeypatch.setattr(scheduler, "try_acquire_leader", lambda: True)
    with caplog.at_level(logging.INFO, logger="app.scheduler"):
        getattr(scheduler, job)()
    assert len(calls) == 1 and calls[0][0] is sess
    assert sess.closed == 1 and sess.rollbacks == 0


@pytest.mark.parametrize("job,module,attr,extra", JOBS)
def test_a_failing_job_rolls_back_and_does_not_raise(job, module, attr, extra, sess, monkeypatch, caplog):
    def boom(*a, **k):
        raise RuntimeError("provider exploded")
    _arm(monkeypatch, module, attr, extra, boom)
    monkeypatch.setattr(scheduler, "try_acquire_leader", lambda: True)
    with caplog.at_level(logging.ERROR, logger="app.scheduler"):
        getattr(scheduler, job)()
    assert sess.rollbacks == 1 and sess.closed == 1
    assert any(r.levelno == logging.ERROR for r in caplog.records)


def test_backup_jobs_are_inert_when_backups_are_not_usable(sess, monkeypatch):
    import app.backups
    calls = []
    monkeypatch.setattr(app.backups, "usable", lambda: False)
    monkeypatch.setattr(app.backups, "tick", lambda *a, **k: calls.append("tick"))
    monkeypatch.setattr(scheduler, "try_acquire_leader", lambda: calls.append("lease") or True)
    scheduler.backup_job()
    scheduler.backup_sweep_job()
    assert calls == []  # no leader lease is even taken
    assert sess.closed == 0


def test_audit_purge_is_off_when_retention_is_zero(sess, monkeypatch):
    import app.audit
    monkeypatch.setattr(config, "AUDIT_RETENTION_DAYS", 0)
    monkeypatch.setattr(scheduler, "try_acquire_leader", lambda: pytest.fail("must not take the lease"))
    monkeypatch.setattr(app.audit, "purge_old", lambda *a: pytest.fail("keep-forever must not purge"))
    scheduler.audit_purge_job()


def test_read_ca_returns_pem_or_none(tmp_path, monkeypatch):
    monkeypatch.delenv("MYSQL_SSL_CA", raising=False)
    monkeypatch.setattr(config, "MYSQL_SSL_CA", "")
    assert scheduler._read_ca() is None
    pem = tmp_path / "ca.pem"
    pem.write_text("  -----BEGIN CERTIFICATE-----\nAAA\n-----END CERTIFICATE-----\n\n")
    monkeypatch.setenv("MYSQL_SSL_CA", str(pem))
    assert scheduler._read_ca().endswith("-----END CERTIFICATE-----\n")
    monkeypatch.setenv("MYSQL_SSL_CA", str(tmp_path / "missing.pem"))
    assert scheduler._read_ca() is None  # unreadable file: no CA, not a crash


def test_rotation_failure_never_blocks_startup(monkeypatch):
    from app import crypto
    s = _Session()
    monkeypatch.setattr(scheduler, "SessionLocal", lambda: s)
    monkeypatch.setattr(crypto, "rotate_all", lambda db: (_ for _ in ()).throw(RuntimeError("bad key")))
    scheduler.rotate_encrypted_data()
    assert s.rollbacks == 1 and s.closed == 1
