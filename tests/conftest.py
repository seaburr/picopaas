"""Shared pytest fixtures.

Tests run against a fresh SQLite in-memory database per test (StaticPool keeps
a single connection alive for the whole test so in-memory data isn't lost
between queries). Auth is exercised through the real HTTP endpoints
(register/login) rather than mocked — see `client` / `make_client` below.
"""
import os
import sys
from datetime import datetime, timezone

os.environ.setdefault("ENVIRONMENT", "dev")
os.environ.setdefault("DATABASE_URL", "sqlite:///:memory:")
os.environ.setdefault("RATE_LIMIT_ENABLED", "0")

import pytest
from fastapi.testclient import TestClient
from sqlalchemy import create_engine, event
from sqlalchemy.orm import sessionmaker
from sqlalchemy.pool import StaticPool

from app.db import Base, get_db
from app.dependencies import get_db_server_checker, get_registry
from app.routers.kaisen import get_push_runner
from app.main import app
from app.providers.fake import FakeDbServerChecker, FakeRegistry

from app import db_locking

db_locking.install_guard()  # K174: a locking read after a plain SELECT in one transaction fails the test (on SQLite too)

DEFAULT_PASSWORD = "correct-horse-battery"

# Comfortably under the 512MB cap, so existing tests that create apps with
# arbitrary image names don't need to know about the registry dependency.
DEFAULT_FAKE_IMAGE_SIZE_BYTES = 10 * 1024 * 1024


def utcnow_naive() -> datetime:
    """The current UTC time without a timezone, as the DB columns store it (datetime.utcnow() is deprecated)."""
    return datetime.now(timezone.utc).replace(tzinfo=None)


@event.listens_for(Base, "before_insert", propagate=True)
@event.listens_for(Base, "before_update", propagate=True)
def _texts_fit_their_columns(mapper, connection, row) -> None:
    """SQLite takes a text of any length; MySQL and PostgreSQL refuse one that is too long for its column."""
    for attr in mapper.column_attrs:
        size, value = getattr(attr.columns[0].type, "length", None), row.__dict__.get(attr.key)
        if size and isinstance(value, str) and len(value) > size:
            raise AssertionError(f"{mapper.local_table}.{attr.key} holds {size} characters, got {len(value)}")


@pytest.fixture(autouse=True)
def _clear_log_fetch_cache():
    from app import config, log_fetch
    log_fetch.clear()
    yield
    # A read that a test left behind stores its result when it ends, and the next test's app has the same id: wait for it.
    n = config.LOG_FETCH_MAX_INFLIGHT
    held = sum(log_fetch._inflight.acquire(timeout=10) for _ in range(n))
    for _ in range(held):
        log_fetch._inflight.release()
    log_fetch.clear()


@pytest.fixture(autouse=True)
def _dispose_foundation_engines(request):
    yield
    # Foundation tests open file-SQLite engines nobody disposes (ResourceWarning at GC). Sweeping every live Engine is
    # slow on a big heap, so only the foundation test modules pay for it.
    if "foundation" in request.module.__name__ and (support := sys.modules.get("tests.foundation_support")):
        support.dispose_foundations()


@pytest.fixture()
def db_session():
    engine = create_engine(
        "sqlite:///:memory:",
        connect_args={"check_same_thread": False},
        poolclass=StaticPool,
    )
    Base.metadata.create_all(bind=engine)
    testing_session_local = sessionmaker(autocommit=False, autoflush=False, bind=engine)
    session = testing_session_local()
    try:
        yield session
    finally:
        session.close()
        engine.dispose()


@pytest.fixture()
def make_client(db_session):
    """Factory for independent TestClients (independent cookie jars) sharing one DB."""

    def _override_get_db():
        # Like production's session.close(): an error response must not leak its open transaction (and row locks) into the
        # next request. Not a try/finally: tests also call next() on this generator and drop it, and a GeneratorExit
        # must not roll back the test's own session.
        try:
            yield db_session
        except Exception:
            db_session.rollback()
            raise
        db_session.rollback()

    app.dependency_overrides[get_db] = _override_get_db
    app.dependency_overrides[get_registry] = lambda: FakeRegistry(
        default_size_bytes=DEFAULT_FAKE_IMAGE_SIZE_BYTES
    )
    app.dependency_overrides[get_db_server_checker] = lambda: FakeDbServerChecker()
    # GitHub pushes run on a thread in production; tests run the job inline on the test session (deterministic).
    app.dependency_overrides[get_push_runner] = lambda: (lambda job: job(db_session))
    clients = []

    def _make() -> TestClient:
        c = TestClient(app)
        clients.append(c)
        return c

    yield _make

    for c in clients:
        c.close()
    app.dependency_overrides.clear()


@pytest.fixture()
def client(make_client):
    return make_client()


def approve_user_directly(email: str) -> None:
    """Test helper: flip a user to 'active' straight in the shared test DB."""
    from app import models

    db = next(app.dependency_overrides[get_db]())
    user = db.query(models.User).filter(models.User.email == email.lower()).one()
    user.status = "active"
    db.commit()


def register_and_login(client: TestClient, email: str, password: str = DEFAULT_PASSWORD, approve: bool = True):
    """Registers a user (which logs them in via the session cookie) and returns the response.

    New non-first users start 'pending'; by default they are approved so ordinary tests can use
    /apps. Pass approve=False to exercise the pending state.
    """
    resp = client.post("/auth/register", json={"email": email, "password": password, "accept_terms": True})
    assert resp.status_code == 201, resp.text
    if approve and resp.json()["status"] == "pending":
        approve_user_directly(email)
    return resp


if os.environ.get("PICOPAAS_GO") == "1":  # run the same tests against the Go server: server/parity/pytest.sh
    sys.path.insert(0, os.path.join(os.path.dirname(__file__), "..", "server", "parity"))
    from pytest_go import _go_settings_cache, client, db_session, make_client, monkeypatch, pytest_runtest_call  # noqa: E402,F401,F811
