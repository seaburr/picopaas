"""K174: a lock taken after the transaction's first plain SELECT leaves the checks after it on a stale MySQL snapshot.

Covers the guard itself (app/db_locking.py), the three fixed sites (projects.lock_project, volumes._locked_total_in_use,
admin._active_admin_count) with SQLite statement-order tests, and `mysql`-marked two-session tests (CI job
mysql-integration) that reproduce the race against a real server."""
import os
import threading
import time
from urllib.parse import urlparse

import pytest
from sqlalchemy import create_engine, event, select, text
from sqlalchemy.orm import sessionmaker

from app import db_locking, models, projects, volumes
from app.db import Base
from app.routers import admin


def _user(session, email, role="user"):
    u = models.User(email=email, password_hash="not-the-hash", role=role, status="active")
    session.add(u)
    session.flush()
    return u


def _project(session, owner_id):
    p = models.Project(name="k174", slug=f"k174-{owner_id}", created_by=owner_id)
    session.add(p)
    session.flush()
    return p


# --- the guard ---------------------------------------------------------------------------------

def test_guard_catches_a_locking_read_after_a_plain_select(db_session):
    db_session.execute(select(models.User.id)).all()
    with pytest.raises(db_locking.LockOrderViolation):
        db_session.execute(select(models.Project.id).with_for_update()).all()


def test_guard_catches_a_locking_query_after_an_orm_get(db_session):
    u = _user(db_session, "g@example.com")
    db_session.commit()
    db_session.get(models.User, u.id)
    with pytest.raises(db_locking.LockOrderViolation):
        db_session.query(models.User).with_for_update().first()


def test_guard_allows_lock_first_after_the_transaction_ended(db_session):
    db_session.execute(select(models.User.id)).all()
    db_session.commit()
    db_session.execute(select(models.Project.id).with_for_update()).all()
    db_session.execute(select(models.User.id)).all()  # plain reads after the lock are the point


def test_guard_allows_an_explicit_marker_with_a_reason(db_session):
    db_session.execute(select(models.User.id)).all()
    db_session.execute(db_locking.locked_read(select(models.Project.id).with_for_update(), "the locked read is the check")).all()


def test_marker_needs_a_reason():
    with pytest.raises(ValueError):
        db_locking.locked_read(select(models.Project.id).with_for_update(), " ")


def test_guard_resets_on_rollback(db_session):
    db_session.execute(select(models.User.id)).all()
    db_session.rollback()
    db_session.execute(select(models.Project.id).with_for_update()).all()


def test_lock_first_commits_pending_work_and_survives_prior_reads(db_session):
    db_session.execute(select(models.User.id)).all()
    db_session.add(models.User(email="lf@example.com", password_hash="not-the-hash"))
    db_locking.lock_first(db_session, select(models.Project.id).with_for_update())
    assert db_session.scalar(select(models.User.id).where(models.User.email == "lf@example.com")) is not None


# --- statement order (SQLite cannot show the race, so record what follows the last COMMIT) ------

def _after_last_commit(session, fn):
    log: list[str] = []
    bind = session.get_bind()

    def rec(conn, cursor, statement, params, context, executemany):
        log.append(statement.strip())

    def mark(_s):
        log.append("COMMIT")

    event.listen(bind, "before_cursor_execute", rec)
    event.listen(session, "after_commit", mark)
    try:
        fn()
    finally:
        event.remove(bind, "before_cursor_execute", rec)
        event.remove(session, "after_commit", mark)
    return log[len(log) - 1 - log[::-1].index("COMMIT") + 1:]


def test_lock_project_is_the_first_statement_after_the_commit(db_session):
    u = _user(db_session, "lp@example.com")
    p = _project(db_session, u.id)
    db_session.commit()
    project = db_session.get(models.Project, p.id)  # a route has read the project before it locks
    pid = project.id
    after = _after_last_commit(db_session, lambda: projects.lock_project(db_session, pid))
    assert len(after) == 1 and after[0].startswith("SELECT projects.id"), after


def test_lock_projects_locks_in_ascending_order_in_one_statement(db_session):
    u = _user(db_session, "lps@example.com")
    a, b = _project(db_session, u.id), models.Project(name="k174b", slug="k174-b", created_by=u.id)
    db_session.add(b)
    db_session.commit()
    after = _after_last_commit(db_session, lambda: projects.lock_projects(db_session, [b.id, a.id, b.id]))
    assert len(after) == 1 and "ORDER BY projects.id" in after[0], after


def test_volume_capacity_count_is_a_locking_read_that_passes_the_guard(db_session):
    u = _user(db_session, "vol@example.com")
    db_session.add(models.App(owner_id=u.id, name="vol", hostname="vol.example.test", image="x/y:1", port=8080, volume_size_gi=1))
    db_session.commit()
    db_session.execute(select(models.App.id)).all()  # a plain read first, like the route's app lookup
    assert volumes._locked_total_in_use(db_session) == 1


def test_active_admin_count_is_a_locking_read_that_passes_the_guard(db_session):
    _user(db_session, "adm@example.com", role="platform_admin")
    db_session.commit()
    db_session.execute(select(models.User.id)).all()
    assert admin._active_admin_count(db_session) == 1


# --- real MySQL ---------------------------------------------------------------------------------

@pytest.fixture()
def mysql_sessions():
    url = os.environ.get("MYSQL_TEST_ROOT_URL") or os.environ.get("MYSQL_ADMIN_URL")
    if not url:
        pytest.skip("MYSQL_TEST_ROOT_URL/MYSQL_ADMIN_URL not set; skipping real MySQL integration tests")
    p = urlparse(url)
    dbname = "picopaas_k174"
    base = f"mysql+pymysql://{p.username}:{p.password or ''}@{p.hostname}:{p.port or 3306}"
    admin_eng = create_engine(base + "/", isolation_level="AUTOCOMMIT")
    with admin_eng.connect() as c:
        c.execute(text(f"DROP DATABASE IF EXISTS {dbname}"))
        c.execute(text(f"CREATE DATABASE {dbname}"))
    eng = create_engine(f"{base}/{dbname}")
    Base.metadata.create_all(eng)
    yield sessionmaker(bind=eng, expire_on_commit=True)
    eng.dispose()
    with admin_eng.connect() as c:
        c.execute(text(f"DROP DATABASE IF EXISTS {dbname}"))
    admin_eng.dispose()


def _race(first_session, second_fn, first_writes):
    """Request 1 holds the lock; request 2 starts (already holding a read view) and blocks; request 1 commits `first_writes`."""
    out: dict = {}
    started = threading.Event()

    def second():
        started.set()
        try:
            out["value"] = second_fn()
        except Exception as exc:  # surface the real error instead of a KeyError in the test
            out["error"] = repr(exc)

    t = threading.Thread(target=second)
    t.start()
    started.wait(5)
    time.sleep(1.0)  # request 2 is now blocked on its FOR UPDATE
    first_writes()
    first_session.commit()
    t.join(15)
    assert not t.is_alive()
    assert "error" not in out, out.get("error")
    return out["value"]


@pytest.mark.mysql
def test_lock_project_waiter_counts_the_app_the_other_request_committed(mysql_sessions):
    S = mysql_sessions
    seed = S()
    u = _user(seed, "k174p@example.com")
    pid = _project(seed, u.id).id
    uid = u.id
    seed.commit()
    seed.close()
    s1, s2 = S(), S()
    s2.get(models.Project, pid)  # request 2's auth/lookup read opens its read view first
    projects.lock_project(s1, pid)

    def second():
        projects.lock_project(s2, pid)
        return projects.live_app_count(s2, pid)

    def add_app():
        s1.add(models.App(owner_id=uid, project_id=pid, name="a1", hostname="a1.example.test", image="x/y:1", port=8080))

    assert _race(s1, second, add_app) == 1, "the waiting request counted a stale snapshot and missed the committed app"
    s1.close()
    s2.close()


@pytest.mark.mysql
def test_volume_capacity_waiter_counts_the_volume_the_other_request_committed(mysql_sessions):
    S = mysql_sessions
    seed = S()
    u = _user(seed, "k174v@example.com")
    seed.add(models.App(owner_id=u.id, name="v1", hostname="v1.example.test", image="x/y:1", port=8080))
    seed.commit()
    uid = u.id
    seed.close()
    s1, s2 = S(), S()
    s2.execute(select(models.App.id)).all()  # request 2 read the app first, like the route
    assert volumes._locked_total_in_use(s1) == 0

    def second():
        return volumes._locked_total_in_use(s2)

    def enable():
        s1.add(models.App(owner_id=uid, name="v2", hostname="v2.example.test", image="x/y:1", port=8080, volume_size_gi=1))

    assert _race(s1, second, enable) == 1, "the waiting request missed the volume committed by the other request"
    s1.close()
    s2.close()


@pytest.mark.mysql
def test_last_admin_waiter_sees_the_demote_the_other_request_committed(mysql_sessions):
    S = mysql_sessions
    seed = S()
    _user(seed, "k174a@example.com", "platform_admin")
    b = _user(seed, "k174b@example.com", "platform_admin")
    bid = b.id
    seed.commit()
    seed.close()
    s1, s2 = S(), S()
    s2.execute(select(models.User.id)).all()  # request 2's auth read
    assert admin._active_admin_count(s1) == 2

    def second():
        return admin._active_admin_count(s2)

    def demote():
        s1.get(models.User, bid).role = "user"

    assert _race(s1, second, demote) == 1, "the waiting request still counted two admins"
    s1.close()
    s2.close()


# --- production has no guard: the lock state must still reset per transaction (security review) -------------

def test_lock_state_resets_without_the_guard_so_a_long_session_relocks(db_session):
    """A session that outlives a transaction (the Kaisen worker's) must take the lock again after a commit; the reset
    listener is registered whether or not the dev/test guard is installed."""
    from sqlalchemy.orm import Session
    u = _user(db_session, "relock@example.com")
    pid = _project(db_session, u.id).id
    db_session.commit()
    event.remove(Session, "do_orm_execute", db_locking._on_execute)  # production: no guard
    try:
        projects.lock_projects(db_session, [pid])
        db_session.commit()
        after = _after_last_commit(db_session, lambda: projects.lock_projects(db_session, [pid]))
        assert len(after) == 1 and after[0].startswith("SELECT projects.id"), after
    finally:
        event.listen(Session, "do_orm_execute", db_locking._on_execute)


@pytest.mark.mysql
@pytest.mark.parametrize("waits", [True, False])
def test_a_suspension_beats_a_status_written_from_an_older_snapshot(mysql_sessions, waits):
    """K252: request 2 read the app before it was suspended, and writes its status after that (or while it happens)."""
    S = mysql_sessions
    seed = S()
    u = _user(seed, "k252@example.com")
    seed.flush()
    app = models.App(owner_id=u.id, name="a1", hostname="a1.example.test", image="x/y:1", port=8080, status="deploying")
    seed.add(app)
    seed.commit()
    aid = app.id
    seed.close()
    with S() as s1, S() as s2:  # closed on failure too: an open transaction would block the fixture's DROP DATABASE
        stale = s2.get(models.App, aid)
        assert stale.status == "deploying"

        def second():
            stale.status = "running"
            s2.commit()
            return s2.get(models.App, aid).status

        s1.get(models.App, aid).status = "suspended"
        s1.flush()
        if waits:  # not committed yet: request 2 has to wait for it
            got = _race(s1, second, lambda: None)
        else:
            s1.commit()
            got = second()
    assert got == "suspended"
