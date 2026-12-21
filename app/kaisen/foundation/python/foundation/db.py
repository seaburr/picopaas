"""Engine construction, the foundation's tables (all prefixed fd_) and numbered migrations under a DB lock."""
from __future__ import annotations

import atexit
import os
import ssl
import tempfile
import time
from typing import Any, Callable, Mapping

from sqlalchemy import (
    BigInteger,
    Boolean,
    Column,
    Index,
    Integer,
    MetaData,
    String,
    Table,
    Text,
    create_engine,
    event,
    select,
    text,
)
from sqlalchemy.engine import URL, Connection, Engine, make_url
from sqlalchemy.pool import StaticPool

from .config import FoundationConfig, FoundationConfigError

TABLE_PREFIX = "fd_"
metadata = MetaData()

schema_table = Table(
    "fd_foundation_schema", metadata,
    Column("version", Integer, primary_key=True, autoincrement=False),
    Column("applied_at", BigInteger, nullable=False),
)
users = Table(
    "fd_users", metadata,
    Column("id", Integer, primary_key=True),
    Column("username", String(64), nullable=False, unique=True),
    Column("pw_hash", String(255), nullable=False),
    Column("role", String(32), nullable=False),
    Column("disabled", Boolean, nullable=False, default=False),
    Column("must_change", Boolean, nullable=False, default=False),
    Column("is_test", Boolean, nullable=False, default=False),
    Column("created_at", BigInteger, nullable=False),
    Column("last_login_at", BigInteger),
)
sessions = Table(
    "fd_sessions", metadata,
    Column("id", Integer, primary_key=True),
    Column("token_hash", String(64), nullable=False, unique=True),
    Column("user_id", Integer, nullable=False, index=True),
    Column("csrf", String(64), nullable=False),
    Column("created_at", BigInteger, nullable=False),
    Column("last_seen", BigInteger, nullable=False),
)
tokens = Table(
    "fd_tokens", metadata,
    Column("id", Integer, primary_key=True),
    Column("kind", String(8), nullable=False),  # invite | reset
    Column("token_hash", String(64), nullable=False, unique=True),
    Column("user_id", Integer),
    Column("role", String(32)),
    Column("created_by", String(64)),
    Column("created_at", BigInteger, nullable=False),
    Column("expires_at", BigInteger, nullable=False),
    Column("used_at", BigInteger),
)
audit = Table(
    "fd_audit", metadata,
    Column("id", Integer, primary_key=True),
    Column("ts", BigInteger, nullable=False),  # start of the minute the rows were aggregated into
    Column("action", String(32), nullable=False),
    Column("actor", String(64), nullable=False, default=""),
    Column("target", String(64), nullable=False, default=""),
    Column("addr", String(64), nullable=False, default=""),
    Column("n", Integer, nullable=False, default=1),
    Index("ix_fd_audit_ts", "ts"),
)
throttle = Table(
    "fd_throttle", metadata,
    Column("scope", String(8), primary_key=True),  # acct | addr | signup
    Column("ident", String(64), primary_key=True),
    Column("bucket", BigInteger, primary_key=True),  # minute number
    Column("n", Integer, nullable=False, default=1),
)
meta = Table(
    "fd_meta", metadata,
    Column("name", String(32), primary_key=True),
    Column("value", String(255), nullable=False),
    Column("set_at", BigInteger, nullable=False),
)

# Telemetry (F3); migration 2 creates them for databases that already ran version 1.
tel_requests = Table(
    "fd_tel_requests", metadata,
    Column("bucket", BigInteger, primary_key=True),  # start of the minute (span 60) or hour (span 3600)
    Column("route", String(200), primary_key=True),
    Column("span", Integer, primary_key=True, autoincrement=False),
    Column("n", Integer, nullable=False, default=0),
    Column("s2", Integer, nullable=False, default=0),
    Column("s3", Integer, nullable=False, default=0),
    Column("s4", Integer, nullable=False, default=0),
    Column("s5", Integer, nullable=False, default=0),
    *[Column(f"l{i}", Integer, nullable=False, default=0) for i in range(8)],
    Column("ms_sum", BigInteger, nullable=False, default=0),
)
tel_errors = Table(
    "fd_tel_errors", metadata,
    Column("id", Integer, primary_key=True),
    Column("hash", String(32), nullable=False, unique=True),
    Column("etype", String(128), nullable=False),
    Column("route", String(200), nullable=False),
    Column("frames", Text, nullable=False),  # JSON [[file, line, function], ...]; never exception text
    Column("first_seen", BigInteger, nullable=False),
    Column("last_seen", BigInteger, nullable=False, index=True),
    Column("n", Integer, nullable=False, default=1),
    Column("size", Integer, nullable=False, default=0),
)
tel_events = Table(
    "fd_tel_events", metadata,
    Column("id", Integer, primary_key=True),
    Column("ts", BigInteger, nullable=False, index=True),
    Column("name", String(64), nullable=False),
    Column("props", Text, nullable=False),
    Column("size", Integer, nullable=False, default=0),
)
tel_event_days = Table(
    "fd_tel_event_days", metadata,
    Column("day", BigInteger, primary_key=True),
    Column("name", String(64), primary_key=True),
    Column("n", Integer, nullable=False, default=0),
)
tel_dau = Table(
    "fd_tel_dau", metadata,
    Column("day", BigInteger, primary_key=True),
    Column("user_id", Integer, primary_key=True, autoincrement=False),
)

Migration = Callable[[Connection], None]


def _m1_create_tables(conn: Connection) -> None:
    metadata.create_all(conn)  # checkfirst; later migrations must be idempotent too


MIGRATIONS: dict[int, Migration] = {1: _m1_create_tables, 2: _m1_create_tables}  # 2: the fd_tel_* tables
EXTENSION_MIGRATION_MIN = 100  # F3 (telemetry, data browser) registers numbers >= 100


def register_migration(version: int, fn: Migration) -> None:
    """Extension point: add a migration (version >= 100) before Foundation() is constructed."""
    if version < EXTENSION_MIGRATION_MIN or version in MIGRATIONS:
        raise ValueError("extension migrations use unused version numbers >= 100")
    MIGRATIONS[version] = fn


def _normalise_url(raw: str) -> URL:
    url = make_url(raw)
    name = url.drivername.split("+")[0]
    if name == "mysql":
        return url.set(drivername="mysql+pymysql")
    if name in ("postgres", "postgresql"):
        return url.set(drivername="postgresql+psycopg")
    if name == "sqlite":
        return url
    raise FoundationConfigError("DATABASE_URL must be mysql://, postgres:// or sqlite://")


def _remove(path: str) -> None:
    try:
        os.unlink(path)
    except OSError:
        pass


def _url_from_env(env: Mapping[str, str], engine: str | None = None) -> str | None:
    """DATABASE_URL, or DB_* parts with an explicit engine ("mysql" | "postgres"); never guessed from DB_TLS."""
    if env.get("DATABASE_URL"):
        return env["DATABASE_URL"]
    if env.get("DB_HOST"):
        if engine not in ("mysql", "postgres"):
            raise FoundationConfigError("DB_* needs DATABASE_URL or config database_engine = mysql | postgres")
        port = int(env.get("DB_PORT") or (5432 if engine == "postgres" else 3306))
        scheme = "postgresql" if engine == "postgres" else "mysql"
        return str(URL.create(scheme, username=env.get("DB_USER"), password=env.get("DB_PASSWORD"),
                              host=env["DB_HOST"], port=port, database=env.get("DB_NAME")).render_as_string(hide_password=False))
    return None


def build_engine(cfg: FoundationConfig, env: Mapping[str, str]) -> Engine:
    raw = cfg.database_url or _url_from_env(env, cfg.database_engine)
    if raw is None and cfg.sqlite_path:
        raw = f"sqlite:///{cfg.sqlite_path}"
    if raw is None:
        raise FoundationConfigError("no database: set DATABASE_URL / DB_*, or a volume path as sqlite_path")
    url = _normalise_url(raw)
    ca = env.get("DB_CA_CERT") or None
    if url.get_backend_name() == "sqlite":
        kw: dict[str, Any] = {}
        if url.database in (None, "", ":memory:"):
            kw = {"poolclass": StaticPool, "connect_args": {"check_same_thread": False}}
        engine = create_engine(url, **kw)

        @event.listens_for(engine, "connect")
        def _pragmas(dbapi, _rec):  # pragma: no cover - trivial
            cur = dbapi.cursor()
            cur.execute("PRAGMA busy_timeout=5000")
            if url.database not in (None, "", ":memory:"):
                cur.execute("PRAGMA journal_mode=WAL")
            cur.close()
        return engine
    connect_args: dict[str, Any] = {}
    # url query params like sslmode are replaced by the explicit TLS settings below
    url = url.set(query={})
    if url.get_backend_name() == "mysql":
        ctx = ssl.create_default_context(cadata=ca) if ca else ssl.create_default_context()
        ctx.verify_flags &= ~getattr(ssl, "VERIFY_X509_STRICT", 0)  # managed server CA; hostname checks stay on
        connect_args["ssl"] = ctx
    else:
        if env.get("DB_TLS") != "off":
            if ca:
                fd, path = tempfile.mkstemp(prefix="fd-ca-", suffix=".pem")
                with os.fdopen(fd, "w") as fh:
                    fh.write(ca)
                connect_args.update(sslmode="verify-full", sslrootcert=path)
                atexit.register(_remove, path)
            else:
                connect_args["sslmode"] = "require"
    return create_engine(url, connect_args=connect_args, pool_pre_ping=True, pool_size=3, max_overflow=2, pool_recycle=1800)


class Db:
    def __init__(self, cfg: FoundationConfig, env: Mapping[str, str], engine: Engine | None = None):
        self.engine = engine or build_engine(cfg, env)
        self.dialect = self.engine.dialect.name

    def table(self, name: str) -> Table:
        """Reflect one of the app's own tables. The foundation's tables are refused."""
        if name.lower().startswith(TABLE_PREFIX):
            raise ValueError(f"table names starting with {TABLE_PREFIX!r} are reserved by the foundation")
        return Table(name, MetaData(), autoload_with=self.engine)

    def migrate(self) -> None:
        if self.dialect == "mysql":
            self._locked(lambda c: bool(c.execute(text("SELECT GET_LOCK('fd_foundation_migrate', 60)")).scalar()),
                         lambda c: c.execute(text("SELECT RELEASE_LOCK('fd_foundation_migrate')")))
        elif self.dialect == "postgresql":
            self._locked(lambda c: c.execute(text("SELECT pg_advisory_lock(:k)"), {"k": 7_302_419}) is not None,
                         lambda c: c.execute(text("SELECT pg_advisory_unlock(:k)"), {"k": 7_302_419}))
        else:
            self._run()

    def _locked(self, acquire, release) -> None:
        with self.engine.connect() as lock_conn:
            if not acquire(lock_conn):
                raise RuntimeError("could not get the foundation migration lock")
            lock_conn.commit()
            try:
                self._run()
            finally:
                try:
                    release(lock_conn)
                    lock_conn.commit()
                except Exception:  # connection loss releases session locks anyway
                    pass

    def _run(self) -> None:
        with self.engine.begin() as conn:
            schema_table.create(conn, checkfirst=True)
        with self.engine.connect() as conn:
            done = {r[0] for r in conn.execute(select(schema_table.c.version))}
        for version in sorted(MIGRATIONS):
            if version in done:
                continue
            with self.engine.begin() as conn:
                MIGRATIONS[version](conn)
                conn.execute(schema_table.insert().values(version=version, applied_at=int(time.time())))
