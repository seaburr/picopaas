"""Unit tests for pure logic that only had incidental coverage: DB-server check classification and image history."""
import socket
import ssl
from datetime import timedelta

import pytest

from app import config, crypto, models, quota
from app.image_history import (HISTORY_KEPT, ROLLBACK_MESSAGE, is_updating, known_digests, manual_rollback,
                               maybe_auto_rollback, previous_good, record_running)
from app.providers import dbcheck
from app.providers.dbcheck import DbServerCheckError, RealDbServerChecker, _classify
from app.providers.fake import FakeMySQLAdmin, FakeObjectStore
from tests.conftest import utcnow_naive


# ---- dbcheck -----------------------------------------------------------------------------------------------------

@pytest.mark.parametrize("exc,expected", [
    (ssl.SSLError("bad"), "TLS handshake failed"),
    (RuntimeError("certificate verify failed"), "TLS handshake failed"),
    (RuntimeError("(1045, Access denied for user)"), "authentication failed"),
    (RuntimeError("password authentication failed"), "authentication failed"),
    (TimeoutError("x"), "connection timed out"),
    (RuntimeError("(2003, timed out)"), "connection timed out"),
    (RuntimeError("timeout and refused"), "connection refused"),
    (ConnectionRefusedError("Connection refused"), "connection refused"),
    (socket.gaierror("Name or service not known"), "host name could not be resolved"),
    (RuntimeError("nodename nor servname provided"), "host name could not be resolved"),
    (ValueError("weird"), "connection failed (ValueError)"),
])
def test_classify_buckets_driver_errors(exc, expected):
    assert _classify(exc).startswith(expected)


def test_checker_never_echoes_driver_text_or_password(monkeypatch):
    def boom(*a, **k):
        raise RuntimeError("Access denied for user 'u'@'h' (using password: YES) hunter2")
    monkeypatch.setattr(RealDbServerChecker, "_mysql", staticmethod(boom))
    with pytest.raises(DbServerCheckError) as ei:
        RealDbServerChecker().check(engine="mysql", host="db.example", port=3306, user="u", password="hunter2",
                                    ca_cert=None)
    msg = str(ei.value)
    assert msg == "Couldn't connect to db.example:3306 as u: authentication failed"
    assert "hunter2" not in msg


def test_checker_routes_by_engine_and_passes_check_errors_through(monkeypatch):
    seen = []
    monkeypatch.setattr(RealDbServerChecker, "_pg", staticmethod(lambda *a: seen.append(("pg", a[0]))))
    monkeypatch.setattr(RealDbServerChecker, "_mysql", staticmethod(lambda *a: seen.append(("mysql", a[0]))))
    chk = RealDbServerChecker()
    chk.check(engine="pg", host="p", port=5432, user="u", password="x", ca_cert="CA")
    chk.check(engine="mysql", host="m", port=3306, user="u", password="x", ca_cert=None, flavor="no-such-flavor")
    assert seen == [("pg", "p"), ("mysql", "m")]  # an unknown flavor falls back to the default

    def already(*a):
        raise DbServerCheckError("custom")
    monkeypatch.setattr(RealDbServerChecker, "_pg", staticmethod(already))
    with pytest.raises(DbServerCheckError, match="^custom$"):
        chk.check(engine="pg", host="p", port=1, user="u", password="x", ca_cert=None)


def test_base_checker_is_abstract():
    with pytest.raises(NotImplementedError):
        dbcheck.DbServerChecker().check(engine="mysql", host="h", port=1, user="u", password="x", ca_cert=None)


def test_mysql_check_opens_and_closes_the_connection(monkeypatch):
    import pymysql
    calls = []

    class Cur:
        def __enter__(self): return self
        def __exit__(self, *a): return False
        def execute(self, sql): calls.append(sql)

    class Conn:
        def cursor(self): return Cur()
        def close(self): calls.append("closed")

    def connect(**kw):
        calls.append(("connect", kw["host"], kw["connect_timeout"], "ssl" in kw))
        return Conn()
    monkeypatch.setattr(pymysql, "connect", connect)
    monkeypatch.setattr(config, "MYSQL_SSL_CA", "")
    RealDbServerChecker._mysql("h", 3306, "u", "x")
    assert calls == [("connect", "h", dbcheck.CHECK_TIMEOUT_S, False), "SELECT 1", "closed"]


# ---- image history ----------------------------------------------------------------------------------------------

def _app(db_session, **kw):
    user = models.User(email="ih@example.com", password_hash="x")
    db_session.add(user)
    db_session.commit()
    fields = dict(owner_id=user.id, name="ih", hostname="ih", image="img:1", port=80, status="running",
                  image_digest="sha256:" + "a" * 64)
    fields.update(kw)
    app = models.App(**fields)
    db_session.add(app)
    db_session.commit()
    return user, app


def _hist(db_session, app, digest, minutes_ago):
    db_session.add(models.AppImageHistory(app_id=app.id, digest=digest, image_ref=f"img:{digest[-3:]}",
                                          run_as_uid=1000, created_at=utcnow_naive() - timedelta(minutes=minutes_ago)))
    db_session.commit()
    db_session.refresh(app)


def test_record_running_dedupes_and_keeps_five(db_session):
    _, app = _app(db_session)
    assert record_running(db_session, app) is True
    assert record_running(db_session, app) is False  # same digest as the newest entry
    for i in range(HISTORY_KEPT + 2):
        app.image_digest = f"sha256:{i:064d}"
        db_session.commit()
        assert record_running(db_session, app) is True
    assert len(app.image_history) == HISTORY_KEPT
    assert app.image_history[0].digest == app.image_digest  # newest first


def test_record_running_ignores_apps_that_are_not_running_or_have_no_digest(db_session):
    _, app = _app(db_session, status="pending")
    assert record_running(db_session, app) is False
    app.status, app.image_digest = "running", None
    assert record_running(db_session, app) is False
    assert not app.image_history


def test_is_updating_needs_history_no_volume_and_a_rollout_status(db_session):
    _, app = _app(db_session, status="deploying")
    assert is_updating(app) is False  # never ran: not an update
    _hist(db_session, app, "sha256:" + "b" * 64, 5)
    assert is_updating(app) is True
    app.status = "running"
    assert is_updating(app) is False
    app.status, app.volume_size_gi = "pending", 1
    assert is_updating(app) is False  # Recreate strategy is real downtime
    assert known_digests(app) == {"sha256:" + "b" * 64}


def test_previous_good_skips_the_current_digest(db_session):
    _, app = _app(db_session)
    assert previous_good(app) is None
    _hist(db_session, app, app.image_digest, 1)
    assert previous_good(app) is None
    _hist(db_session, app, "sha256:" + "c" * 64, 10)
    assert previous_good(app).digest == "sha256:" + "c" * 64


def test_manual_rollback_applies_entry_and_audits(db_session):
    user, app = _app(db_session, status="running")
    cur = app.image_digest
    _hist(db_session, app, "sha256:" + "d" * 64, 10)
    entry = app.image_history[0]
    manual_rollback(db_session, app, entry, user)
    assert (app.image, app.image_digest, app.status) == (entry.image_ref, entry.digest, "pending")
    assert app.rejected_digest == cur
    row = db_session.query(models.AuditLog).filter_by(action="app.rollback").one()
    assert row.target_id == str(app.id)


def test_auto_rollback_only_for_a_digest_that_never_ran(db_session):
    _, app = _app(db_session, status="error")
    assert maybe_auto_rollback(db_session, app) is False  # no history to go back to
    good = "sha256:" + "e" * 64
    _hist(db_session, app, good, 10)
    bad = app.image_digest
    assert maybe_auto_rollback(db_session, app) is True
    assert app.image_digest == good and app.rejected_digest == bad
    assert app.status == "pending" and app.image_update_error == ROLLBACK_MESSAGE
    ev = db_session.query(models.AppEvent).filter_by(app_id=app.id, kind="rollback").one()
    assert ev.message == ROLLBACK_MESSAGE
    assert db_session.query(models.AuditLog).filter_by(action="app.auto_rollback").count() == 1
    # the digest we rolled back to is known-good, so a failure of it is left alone
    app.status = "error"
    assert maybe_auto_rollback(db_session, app) is False


def test_auto_rollback_leaves_suspended_and_digestless_apps(db_session):
    _, app = _app(db_session, status="suspended")
    _hist(db_session, app, "sha256:" + "f" * 64, 10)
    assert maybe_auto_rollback(db_session, app) is False
    app.status, app.image_digest = "error", None
    assert maybe_auto_rollback(db_session, app) is False


# ---- quota edge branches ----------------------------------------------------------------------------------------

def _quota_rows(db_session):
    server = models.DbServer(name="p", host="h", port=3306, admin_user="root",
                             admin_password_encrypted=crypto.encrypt("x"), max_databases=5)
    user = models.User(email="qq@example.com", password_hash="x")
    db_session.add_all([server, user])
    db_session.commit()
    app = models.App(owner_id=user.id, name="qa", hostname="qa", image="i", port=80, want_db=True, want_storage=True,
                     status="running")
    db_session.add(app)
    db_session.commit()
    db_session.add(models.AppDatabase(app_id=app.id, db_server_id=server.id, db_name="d", db_user="u",
                                      password_encrypted=crypto.encrypt("p")))
    db_session.add(models.AppStorage(app_id=app.id, bucket="b", endpoint="e", region="r", access_key="old",
                                     secret_key_encrypted=crypto.encrypt("old")))
    db_session.commit()
    return app


def test_bounce_app_skips_suspended_and_pending(db_session):
    app = _quota_rows(db_session)
    quota._bounce_app(None)
    for status in ("suspended", "pending"):
        app.status = status
        quota._bounce_app(app)
        assert app.status == status and not app.restart_nonce
    app.status = "running"
    quota._bounce_app(app)
    assert app.status == "pending" and app.restart_nonce


def test_unreadable_db_password_does_not_stop_enforcement(db_session):
    app = _quota_rows(db_session)
    app.database.password_encrypted = "not-encrypted"
    db_session.commit()
    admin = FakeMySQLAdmin()
    admin.sizes[app.id] = config.DB_QUOTA_BYTES + 1
    quota.poll_quotas(db_session, mysql_admin_factory=lambda s: admin, object_store=FakeObjectStore())
    assert app.database.over_quota and admin.read_only[app.id] is True


def test_suspended_app_is_not_unsuspended_by_a_storage_key_swap(db_session):
    app = _quota_rows(db_session)
    app.status = "suspended"
    db_session.commit()
    store = FakeObjectStore()
    store.create_bucket_and_key(app.id)
    store.sizes[app.id] = config.STORAGE_QUOTA_BYTES + 1
    quota.poll_quotas(db_session, mysql_admin_factory=lambda s: FakeMySQLAdmin(), object_store=store, databases=False)
    assert app.storage.over_quota and app.status == "suspended"


def test_failed_commit_discards_the_unpersisted_storage_key(db_session, monkeypatch):
    app = _quota_rows(db_session)
    store = FakeObjectStore()
    store.create_bucket_and_key(app.id)
    deleted = []
    monkeypatch.setattr(store, "delete_key", lambda app_id, key: deleted.append(key))
    store.sizes[app.id] = config.STORAGE_QUOTA_BYTES + 1
    monkeypatch.setattr(db_session, "commit", lambda: (_ for _ in ()).throw(RuntimeError("db down")))
    with pytest.raises(RuntimeError):
        quota.apply_storage_state(db_session, app.storage, store, config.STORAGE_QUOTA_BYTES + 1)
    assert deleted == [store.creds[app.id]["access_key"]]


def test_revoke_stale_keys_waits_for_rollout_and_swallows_errors(db_session):
    app = _quota_rows(db_session)
    calls = []

    class Store(FakeObjectStore):
        def revoke_other_keys(self, app_id, keep, wait_seconds=0):
            if self.key_age >= wait_seconds:
                calls.append(keep)
                raise RuntimeError("spaces down")
    app.status = "pending"
    quota.revoke_stale_keys(app.storage, Store())
    assert calls == []  # the old key still serves the running pod
    app.status = "running"
    quota.revoke_stale_keys(app.storage, Store())  # logged, not raised
    assert calls == ["old"]


def test_check_app_quota_logs_failures_and_continues(db_session):
    app = _quota_rows(db_session)

    class Boom(FakeObjectStore):
        def bucket_size_bytes(self, app_id):
            raise RuntimeError("down")

    def factory(server):
        raise RuntimeError("no server")
    quota.check_app_quota(db_session, app, mysql_admin_factory=factory, object_store=Boom())
    quota.check_app_quota(db_session, app, mysql_admin_factory=factory, object_store=None)
    assert not app.database.over_quota and not app.storage.over_quota


# ---- project suspension helpers ---------------------------------------------------------------------------------

def _project_with_apps(db_session):
    from app import projects
    user = models.User(email="ps@example.com", password_hash="x")
    db_session.add(user)
    db_session.commit()
    proj = models.Project(name="P", slug="p-ps", created_by=user.id)
    db_session.add(proj)
    db_session.commit()
    apps = {}
    for name, status in (("a", "running"), ("b", "running"), ("own", "suspended")):
        a = models.App(owner_id=user.id, project_id=proj.id, name=name, hostname=f"ps-{name}", image="i", port=80,
                       status=status)
        db_session.add(a)
        apps[name] = a
    gone = models.App(owner_id=user.id, project_id=proj.id, name="gone", hostname="ps-gone", image="i", port=80,
                      status="running", deleted_at=utcnow_naive())
    db_session.add(gone)
    db_session.commit()
    apps["own"].suspended_via, apps["own"].suspended_reason = "admin", "its own reason"
    db_session.commit()
    return projects, user, proj, apps, gone


def test_suspend_project_keeps_an_apps_own_suspension_and_skips_deleted_apps(db_session):
    projects, admin, proj, apps, gone = _project_with_apps(db_session)
    n = projects.suspend_project(db_session, proj, admin, "abuse report")
    db_session.commit()
    assert n == 2 and proj.status == "suspended" and proj.suspended_reason == "abuse report"
    assert apps["a"].suspended_via == apps["b"].suspended_via == "project"
    assert apps["a"].suspended_by == admin.id and apps["a"].suspended_reason == "abuse report"
    assert apps["own"].suspended_via == "admin" and apps["own"].suspended_reason == "its own reason"
    assert gone.status == "running"  # soft-deleted apps are not touched


def test_unsuspend_project_restores_only_what_the_project_suspended(db_session):
    projects, admin, proj, apps, _ = _project_with_apps(db_session)
    projects.suspend_project(db_session, proj, admin, "abuse report", by_user=True)
    assert proj.suspended_by_user is True and apps["a"].suspended_via == "user"
    db_session.commit()
    assert projects.unsuspend_project(db_session, proj) == 0  # default vias=("project",): user-suspended stay down
    assert apps["a"].status == "suspended"
    assert projects.unsuspend_project(db_session, proj, vias=("user",)) == 2
    db_session.commit()
    assert proj.status == "active" and proj.suspended_at is None and proj.suspended_by_user is False
    assert apps["a"].status == "pending" and apps["a"].suspended_via is None and apps["a"].suspended_reason is None
    assert apps["own"].status == "suspended" and apps["own"].suspended_via == "admin"
