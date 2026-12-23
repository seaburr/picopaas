"""Picks which `DbServer` a new `AppDatabase` lands on (ARCHITECTURE.md "Scaling").

Pure SQLAlchemy — no provider/network calls — so it's unit-testable against
plain SQLite, same as the rest of the model layer.
"""
from __future__ import annotations

from sqlalchemy import func, select
from sqlalchemy.orm import Session

from app.models import AppDatabase, DbServer


class NoDbCapacity(Exception):
    """Raised when no 'active' DbServer has a free slot."""


def choose_server(session: Session, engine: str = "mysql") -> DbServer:
    """Return the 'active' DbServer of the requested `engine` ('mysql' | 'pg') with the most free slots
    (`max_databases` minus its current `AppDatabase` count), tie-broken by
    the lowest id. Raises `NoDbCapacity` if no active server qualifies."""
    counts = dict(
        session.execute(
            select(AppDatabase.db_server_id, func.count(AppDatabase.id)).group_by(
                AppDatabase.db_server_id
            )
        ).all()
    )

    active_servers = (
        session.execute(select(DbServer).where(DbServer.status == "active", DbServer.engine == engine)).scalars().all()
    )

    best: DbServer | None = None
    best_free = -1
    for server in active_servers:
        free = server.max_databases - counts.get(server.id, 0)
        if free <= 0:
            continue
        if free > best_free or (free == best_free and (best is None or server.id < best.id)):
            best = server
            best_free = free

    if best is None:
        raise NoDbCapacity("no active DbServer has a free slot")
    return best


def engines_with_capacity(session: Session) -> list[str]:
    """Engines ('mysql', 'pg', in that order) with an active DbServer that has a free slot: the same answer as calling
    choose_server per engine, from one placement count and one server listing instead of two of each."""
    counts = dict(session.execute(select(AppDatabase.db_server_id, func.count(AppDatabase.id))
                                  .group_by(AppDatabase.db_server_id)).all())
    free = {e: False for e in ("mysql", "pg")}
    for server in session.execute(select(DbServer).where(DbServer.status == "active")).scalars().all():
        if server.engine in free and server.max_databases - counts.get(server.id, 0) > 0:
            free[server.engine] = True
    return [e for e in ("mysql", "pg") if free[e]]


PG_UNAVAILABLE_MSG = "PostgreSQL is not available. Contact your platform administrator."


def engine_has_server(session: Session, engine: str) -> bool:
    """True when any DbServer of `engine` exists, in any status (full or draining servers still count)."""
    return session.execute(select(DbServer.id).where(DbServer.engine == engine).limit(1)).first() is not None


def engines_with_server(session: Session) -> tuple[str, ...]:
    """The engines ('mysql', 'pg', in that order) that have any DbServer, in any status. What Kaisen's builder prompt offers."""
    return tuple(e for e in ("mysql", "pg") if engine_has_server(session, e))


def require_engine_server(session: Session, want_db: bool, engine: str) -> None:
    """Fail up front (422) when a new database wants PostgreSQL and no PG server exists at all. MySQL is never
    checked here (the reconciler reports db_capacity as before)."""
    if want_db and engine == "pg" and not engine_has_server(session, "pg"):
        from fastapi import HTTPException
        raise HTTPException(status_code=422, detail=PG_UNAVAILABLE_MSG)
