"""Package-level checks: Python 3.11 syntax, no platform imports, pinned deps, byte budgets, live-DB paths."""
import ast
import os
import re
from pathlib import Path

import pytest
from sqlalchemy import func, select

from tests.foundation_support import ADMIN_PW, FOUNDATION_SRC, client, make_app, sign_in
from foundation import config as C  # noqa: E402
from foundation import db as D  # noqa: E402

PKG = FOUNDATION_SRC / "foundation"
ROOT = Path(__file__).resolve().parent.parent


def py_files():
    return sorted(PKG.glob("*.py"))


@pytest.mark.parametrize("path", py_files(), ids=lambda p: p.name)
def test_compiles_as_python_311(path):
    ast.parse(path.read_text(), filename=str(path), feature_version=(3, 11))


def test_no_python_312_stdlib_apis():
    banned = ("itertools.batched", "typing.override", "Path.walk", ".walk(", "datetime.UTC", "from datetime import UTC")
    for p in py_files():
        text = p.read_text()
        for b in banned:
            assert b not in text, f"{p.name} uses {b}"


def test_package_is_self_contained():
    for p in py_files():
        for node in ast.walk(ast.parse(p.read_text())):
            mods = []
            if isinstance(node, ast.Import):
                mods = [a.name for a in node.names]
            elif isinstance(node, ast.ImportFrom) and node.level == 0:
                mods = [node.module or ""]
            for m in mods:
                assert m.split(".")[0] != "app", f"{p.name} imports {m}"


def test_requirements_match_platform_pins():
    platform = {re.split(r"[=<>]", ln.split("#")[0].strip())[0].lower(): ln.split("#")[0].strip()
                for ln in (ROOT / "requirements.txt").read_text().splitlines() if ln.strip() and not ln.startswith("#")}
    for ln in (PKG / "requirements.txt").read_text().splitlines():
        if ln.strip():
            assert platform[re.split(r"[=<>]", ln)[0].lower()] == ln.strip()


def test_all_table_names_carry_reserved_prefix():
    assert D.metadata.tables and all(n.startswith("fd_") for n in D.metadata.tables)


def test_readme_documents_limits():
    text = (PKG / "README.md").read_text()
    for needle in ("does NOT protect", "track(", "personal data", "trusted_proxies", "KAISEN_FOUNDATION_TEST_PASSWORD"):
        assert needle in text


# byte budgets -----------------------------------------------------------------------------------------------
def count(fd, table):
    with fd.db.engine.connect() as c:
        return c.execute(select(func.count()).select_from(table)).scalar()


def test_audit_budget_prunes_oldest_when_over(tmp_path, monkeypatch):
    monkeypatch.setattr(C, "PRUNE_CHECK_EVERY", 5)
    app, fd = make_app(tmp_path)
    fd.audit.max_rows = 20
    for i in range(60):
        fd.audit.record("probe", actor=f"user{i}")
    assert count(fd, D.audit) <= 20 + 5
    newest = [a.actor for a in fd.audit.page(0)]
    assert "user59" in newest and "user0" not in newest


def test_audit_aggregates_per_minute_not_per_attempt(tmp_path):
    app, fd = make_app(tmp_path)
    before = count(fd, D.audit)
    for _ in range(50):
        fd.audit.record("probe", actor="same", addr="1.2.3.4")
    assert count(fd, D.audit) == before + 1
    assert [a.n for a in fd.audit.page(0) if a.action == "probe"] == [50]
    base = fd.now()
    fd.now = lambda: base + 120
    fd.audit.record("probe", actor="same", addr="1.2.3.4")
    assert count(fd, D.audit) == before + 2


def test_throttle_budget_prunes(tmp_path, monkeypatch):
    monkeypatch.setattr(C, "PRUNE_CHECK_EVERY", 5)
    app, fd = make_app(tmp_path)
    fd.throttle.max_rows = 15
    for i in range(50):
        fd.throttle.hit("addr", f"10.0.0.{i}")
    assert count(fd, D.throttle) <= 15 + 5


def test_retention_failed_signins_14_days_others_90(tmp_path):
    app, fd = make_app(tmp_path)
    start = fd.now()
    fd.audit.record("signin_failed", addr="1.1.1.1")
    fd.audit.record("signin_ok", actor="alice")
    fd.now = lambda: start + 20 * 86400
    fd.audit.prune()
    assert {a.action for a in fd.audit.page(0)} >= {"signin_ok"} and "signin_failed" not in {a.action for a in fd.audit.page(0)}
    fd.now = lambda: start + 100 * 86400
    fd.audit.prune()
    assert "signin_ok" not in {a.action for a in fd.audit.page(0)}


def test_audit_write_failure_never_fails_the_request(tmp_path):
    app, fd = make_app(tmp_path)
    with fd.db.engine.begin() as conn:
        conn.exec_driver_sql("DROP TABLE fd_audit")
    c = client(app)
    assert sign_in(c, "admin", ADMIN_PW).status_code == 303  # audit is best-effort


def test_audit_page_shows_events_to_admin(tmp_path):
    from tests.foundation_support import admin_client
    app, _ = make_app(tmp_path)
    a = admin_client(app)
    text = a.get("/admin/audit").text
    assert "signin_ok" in text and "password_changed" in text


def test_budget_prune_evicts_failed_signins_before_admin_actions(tmp_path, monkeypatch):
    monkeypatch.setattr(C, "PRUNE_CHECK_EVERY", 5)
    app, fd = make_app(tmp_path)
    fd.audit.max_rows = 30
    fd.audit.record("user_created", actor="boss", target="keepme")
    for i in range(80):  # distributed flood of failed sign-ins
        fd.audit.record("signin_failed", addr=f"10.0.{i}.1")
    actions = [(a.action, a.target) for a in fd.audit.page(0, 500)]
    assert ("user_created", "keepme") in actions
    assert count(fd, D.audit) <= 30 + 5


def test_throttle_rows_survive_audit_flood(tmp_path, monkeypatch):
    monkeypatch.setattr(C, "PRUNE_CHECK_EVERY", 5)
    app, fd = make_app(tmp_path)
    fd.audit.max_rows = 10
    fd.throttle.hit("acct", "victim")
    for i in range(60):
        fd.audit.record("signin_failed", addr=f"10.0.{i}.1")
    assert fd.throttle.count("acct", "victim") == 1


# live databases (skipped unless a server is configured) -----------------------------------------------------------
@pytest.mark.postgres
def test_postgres_migrations_and_signin(tmp_path):
    root = os.environ.get("POSTGRES_TEST_ROOT_URL")
    ca_file = os.environ.get("POSTGRES_TEST_CA_FILE")
    if not (root and ca_file):
        pytest.skip("POSTGRES_TEST_ROOT_URL / POSTGRES_TEST_CA_FILE not set")
    from sqlalchemy import create_engine, text
    from sqlalchemy.engine import make_url
    u = make_url(root).set(drivername="postgresql+psycopg", database="postgres")
    admin = create_engine(u, isolation_level="AUTOCOMMIT", connect_args={"sslmode": "require"})
    with admin.connect() as c:
        c.execute(text("DROP DATABASE IF EXISTS fd_test"))
        c.execute(text("CREATE DATABASE fd_test"))
    # like a real app: DB_* variables and the CA text, so the verify-full path (K199) is the one exercised
    env = {"DB_HOST": u.host, "DB_PORT": str(u.port), "DB_NAME": "fd_test", "DB_USER": u.username, "DB_PASSWORD": u.password,
           "DB_CA_CERT": open(ca_file).read()}
    app, fd = make_app(tmp_path, config={"database_engine": "postgres"}, env=env)
    assert sign_in(client(app), "admin", ADMIN_PW).status_code == 303
    assert fd.db.dialect == "postgresql"


@pytest.mark.mysql
def test_mysql_migrations_and_signin(tmp_path):
    url = os.environ.get("MYSQL_TEST_ROOT_URL") or os.environ.get("MYSQL_ADMIN_URL")
    if not url:
        pytest.skip("MYSQL_ADMIN_URL not set")
    import ssl
    from sqlalchemy import create_engine, text
    from sqlalchemy.engine import make_url
    u = make_url(url).set(drivername="mysql+pymysql")
    admin = create_engine(u)
    with admin.begin() as c:
        c.execute(text("DROP DATABASE IF EXISTS fd_test"))
        c.execute(text("CREATE DATABASE fd_test"))
    # the service container's cert is self-signed with no CA on the host: the test supplies its own engine and owns TLS
    # (the documented `engine=` option); the library itself has no switch to turn verification off
    ctx = ssl.create_default_context()
    ctx.check_hostname, ctx.verify_mode = False, ssl.CERT_NONE
    engine = create_engine(u.set(database="fd_test"), connect_args={"ssl": ctx})
    app, fd = make_app(tmp_path, engine=engine)
    assert sign_in(client(app), "admin", ADMIN_PW).status_code == 303
