"""Locking and caps (K174): how to take a row lock without reading a stale snapshot.

The trap. On MySQL (InnoDB, REPEATABLE READ) a transaction's consistent read view is fixed at its FIRST plain
(non-locking) SELECT. Code that reads, then takes `SELECT ... FOR UPDATE`, then counts or checks with plain reads sees
the data as of that first read, not what the request that held the lock just committed. Two concurrent requests both
pass the same cap. A route that authenticates (a plain read) and then calls a lock helper is exactly this shape.

The rule. Either
  1. the lock is the first statement of the transaction: call `lock_first()` (or a helper built on it, such as
     `projects.lock_project`), which ends the open read transaction first; capture ids BEFORE the call, because the
     commit expires loaded objects and touching one afterwards runs a plain SELECT before the lock; or
  2. every check after the lock re-reads with LOCKING reads (`with_for_update()`), which InnoDB answers from the latest
     committed data. The locked read itself may be the count (volumes capacity, last-admin count). Mark such a
     statement with `locked_read(stmt, "reason")`, an explicit opt-out of the guard below.

The guard. (The per-transaction state reset is always registered, guard or not.) `install_guard()` (on in the test suite via tests/conftest.py, in dev with K174_GUARD=1, never in
production) raises `LockOrderViolation` when a locking read runs in a transaction that already ran a plain SELECT, unless
the statement carries the `k174_ok` execution option set by `locked_read`. SQLite ignores FOR UPDATE, so the guard
reads the intent from the statement (`Select._for_update_arg`) in the ORM execute hook and works on every dialect.
See docs/DEVELOPMENT.md ("Locking and caps (K174)")."""
from sqlalchemy import event, inspect, select
from sqlalchemy.orm import Session
from sqlalchemy.orm.attributes import set_committed_value

_PLAIN = "k174_plain_select"   # session.info flags, reset when the outermost transaction ends
_LOCKED = "k174_lock_held"
_HELD = "k174_rows_held"       # (kind, id) pairs this transaction already row-locked via lock_first(..., keys=...)
_INSTALLED = False


class LockOrderViolation(AssertionError):
    """A locking read ran after a plain SELECT in the same transaction (see module docstring)."""


def locked_read(stmt, reason: str):
    """Opt a locking SELECT out of the guard. `reason` is mandatory: say why the statement is correct after earlier plain
    reads (normally: the locked read IS the check, and locking reads see the latest committed rows)."""
    if not reason or not reason.strip():
        raise ValueError("locked_read needs a reason")
    return stmt.execution_options(k174_ok=reason)


def already_held(session: Session, keys) -> bool:
    """True when this transaction already holds the lock on every key (re-locking is a no-op, and committing to re-lock
    would release the locks it holds)."""
    return bool(keys) and set(keys) <= session.info.get(_HELD, set())


def lock_first(session: Session, stmt, keys=()):
    """Run the locking SELECT `stmt` as the first statement of a fresh transaction and return the result.

    Ends the open transaction first (commit, so earlier writes are kept) unless this transaction already holds a lock
    from a previous `lock_first`; in that case committing would release it, so the statement just runs (the guard then
    flags it if plain reads happened in between: lock every row you need in ONE call, in a fixed order)."""
    if not session.info.get(_LOCKED):
        session.commit()
    result = session.execute(stmt)
    session.info[_LOCKED] = True
    session.info.setdefault(_HELD, set()).update(keys)
    return result


def _is_locking(stmt) -> bool:
    return getattr(stmt, "_for_update_arg", None) is not None


def _on_execute(state) -> None:
    if not state.is_select:
        return
    info = state.session.info
    if not _is_locking(state.statement):
        info[_PLAIN] = True
        return
    reason = state.execution_options.get("k174_ok") or getattr(state.statement, "_execution_options", {}).get("k174_ok")
    if info.get(_PLAIN) and not reason:
        raise LockOrderViolation(
            "K174: a locking read (FOR UPDATE/SHARE) ran after a plain SELECT in the same transaction, so on MySQL the "
            "checks after it read a stale snapshot. Lock first (app.db_locking.lock_first) or mark the statement with "
            "app.db_locking.locked_read(stmt, reason).")
    info[_LOCKED] = True


def _on_end(session, transaction) -> None:
    if transaction.parent is None:
        session.info.pop(_PLAIN, None)
        session.info.pop(_LOCKED, None)
        session.info.pop(_HELD, None)


def install_guard() -> None:
    """Idempotent. Test and dev only: callers check the environment (see app/main.py)."""
    global _INSTALLED
    if _INSTALLED:
        return
    event.listen(Session, "do_orm_execute", _on_execute)
    _INSTALLED = True


# Always on, in production too: `lock_first` / `already_held` keep per-transaction state in session.info, and a session
# that outlives one transaction (the Kaisen worker's, across several deploys) must forget it when the transaction ends.
# Without this, the second `lock_projects` of such a session saw its keys as held and took no lock at all.
event.listen(Session, "after_transaction_end", _on_end)


def _suspension_wins(session, _context, _instances) -> None:
    """K252: an administrator's suspension beats a status that is about to be written from an older read of the row.

    Routes and the scheduler load an app, wait for something outside (a registry, DNS, Kubernetes) and then set its
    status. If the app was suspended in between, that write would start it again. So the row is read once more, under
    its lock, right before the UPDATE. Lifting a suspension is not affected: there the loaded status is 'suspended'."""
    from app import models
    for app in sorted((o for o in session.dirty if isinstance(o, models.App)), key=lambda a: a.id):  # one lock order for everyone
        change = inspect(app).attrs.status.history
        if not change.added or "suspended" in (change.deleted or ()) or app.status == "suspended":
            continue
        # On the connection, not the session: this is no lock for the caller's own checks to build on.
        now = session.connection().execute(locked_read(
            select(models.App.status).where(models.App.id == app.id).with_for_update(), "the locked read is the check")).scalar()
        if now == "suspended":
            set_committed_value(app, "status", "suspended")


event.listen(Session, "before_flush", _suspension_wins)
