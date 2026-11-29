"""K171: `lock_app` must not open InnoDB's read view before FOR UPDATE blocks.

The SQLite test records the statements (SQLite can't show the race); the `mysql`-marked test reproduces it against a real
server (CI job mysql-integration sets MYSQL_ADMIN_URL)."""
import os
import threading
import time
from datetime import datetime
from urllib.parse import urlparse

import pytest
from sqlalchemy import create_engine, event, text
from sqlalchemy.orm import sessionmaker

from app import backups, models
from app.db import Base


def _seed_app(session) -> int:
    user = models.User(email="k171@example.com", password_hash="not-the-hash")
    session.add(user)
    session.flush()
    app = models.App(owner_id=user.id, name="k171", hostname="k171.example.test", image="x/y:1", port=8080)
    session.add(app)
    session.flush()
    backups.ensure_config(session, app)  # an app has its backup config before anyone backs up or restores
    session.commit()
    return app.id


def test_lock_app_reads_nothing_between_commit_and_for_update(db_session):
    """After the commit that ends the pre-lock transaction, the very next statement must be the FOR UPDATE: a plain
    SELECT (e.g. refreshing the expired app row for app.id) would create the MySQL read view too early."""
    app = db_session.get(models.App, _seed_app(db_session))
    log: list[str] = []
    bind = db_session.get_bind()

    def rec(conn, cursor, statement, params, context, executemany):
        log.append(statement.strip())

    def mark(session):
        log.append("COMMIT")

    event.listen(bind, "before_cursor_execute", rec)
    event.listen(db_session, "after_commit", mark)
    try:
        backups.lock_app(db_session, app)
    finally:
        event.remove(bind, "before_cursor_execute", rec)
        event.remove(db_session, "after_commit", mark)
    after = log[len(log) - 1 - log[::-1].index("COMMIT") + 1:]  # statements after the LAST commit
    # (SQLite renders no FOR UPDATE; the locking SELECT is the one on app_backup_config, and nothing else may precede it)
    assert len(after) == 1 and after[0].startswith("SELECT app_backup_config."), after


@pytest.mark.mysql
def test_lock_app_waiter_sees_the_run_the_other_request_committed():
    # A scratch database needs CREATE DATABASE: the narrowed picopaas_admin (CI's second mysql step) may not, so prefer root.
    url = os.environ.get("MYSQL_TEST_ROOT_URL") or os.environ.get("MYSQL_ADMIN_URL")
    if not url:
        pytest.skip("MYSQL_TEST_ROOT_URL/MYSQL_ADMIN_URL not set; skipping real MySQL integration tests")
    p = urlparse(url)
    dbname = "picopaas_k171"
    base = f"mysql+pymysql://{p.username}:{p.password or ''}@{p.hostname}:{p.port or 3306}"
    admin = create_engine(base + "/", isolation_level="AUTOCOMMIT")
    with admin.connect() as c:
        c.execute(text(f"DROP DATABASE IF EXISTS {dbname}"))
        c.execute(text(f"CREATE DATABASE {dbname}"))
    eng = create_engine(f"{base}/{dbname}")
    try:
        Base.metadata.create_all(eng)
        Session = sessionmaker(bind=eng, expire_on_commit=True)
        seed = Session()
        aid = _seed_app(seed)
        seed.close()

        s1, s2 = Session(), Session()
        app1, app2 = s1.get(models.App, aid), s2.get(models.App, aid)  # both requests have loaded the app, like the route dependency
        backups.lock_app(s1, app1)  # request 1 wins the lock and holds it
        seen: dict = {}
        started = threading.Event()

        def second():
            started.set()
            try:
                backups.lock_app(s2, app2)  # blocks until request 1 commits
                seen["active"] = backups.active_run(s2, aid)
            except Exception as exc:  # surface the real error instead of a KeyError below
                seen["error"] = repr(exc)

        t = threading.Thread(target=second)
        t.start()
        started.wait(5)
        time.sleep(1.0)  # let request 2 reach (and block on) its FOR UPDATE
        s1.add(models.BackupRun(app_id=aid, kind="db", trigger="manual", status="queued", created_at=datetime(2026, 11, 29)))
        s1.commit()
        t.join(15)
        assert not t.is_alive()
        assert "error" not in seen, seen.get("error")
        assert seen["active"] is not None, "the waiting request read a stale snapshot and missed the committed run"
        s1.close()
        s2.close()
    finally:
        eng.dispose()
        with admin.connect() as c:
            c.execute(text(f"DROP DATABASE IF EXISTS {dbname}"))
        admin.dispose()
