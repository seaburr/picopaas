"""Audit log and sign-in throttle: aggregated per minute, byte-budgeted, best-effort."""
from __future__ import annotations

import logging
import threading

from sqlalchemy import delete, func, select, update
from sqlalchemy.exc import IntegrityError

from . import config as C
from . import db as D

log = logging.getLogger("foundation")

FAILED_ACTIONS = ("signin_failed", "stepup_failed", "signin_blocked", "signup_blocked")


class _Budgeted:
    """Counts new rows; when a table may be over budget (or a day passed) prunes it."""

    def __init__(self, fd):
        self.fd = fd
        self._new = 0
        self._last_prune = 0
        self._lock = threading.Lock()

    def _note_new_row(self) -> None:
        with self._lock:
            self._new += 1
            due = self._new >= C.PRUNE_CHECK_EVERY or self.fd.now() - self._last_prune > C.PRUNE_DAILY_S
            if due:
                self._new = 0
                self._last_prune = self.fd.now()
        if due:
            try:
                self.prune()
            except Exception:
                log.warning("foundation: prune failed", exc_info=True)

    def prune(self) -> None:  # pragma: no cover - overridden
        raise NotImplementedError


class Audit(_Budgeted):
    max_rows = C.AUDIT_BUDGET_BYTES // C.AUDIT_ROW_BYTES

    def record(self, action: str, actor: str = "", target: str = "", addr: str = "") -> None:
        """Best-effort: never raises, never fails a request."""
        try:
            ts = self.fd.now() // 60 * 60
            vals = {"ts": ts, "action": action[:32], "actor": (actor or "")[:64], "target": (target or "")[:64],
                    "addr": (addr or "")[:64]}
            T = D.audit
            cond = [T.c[k] == v for k, v in vals.items()]
            with self.fd.db.engine.begin() as conn:
                r = conn.execute(update(T).where(*cond).values(n=T.c.n + 1))
                if r.rowcount:
                    return
            try:
                with self.fd.db.engine.begin() as conn:
                    conn.execute(T.insert().values(n=1, **vals))
            except IntegrityError:  # pragma: no cover - no unique key; defensive
                return
            self._note_new_row()
        except Exception:
            log.warning("foundation: audit write failed", exc_info=True)

    def prune(self) -> None:
        T = D.audit
        now = self.fd.now()
        with self.fd.db.engine.begin() as conn:
            conn.execute(delete(T).where(T.c.action.in_(FAILED_ACTIONS), T.c.ts < now - C.AUDIT_FAILED_RETENTION_S))
            conn.execute(delete(T).where(T.c.ts < now - C.AUDIT_RETENTION_S))
            total = conn.execute(select(func.count()).select_from(T)).scalar() or 0
            if total > self.max_rows:
                keep = int(self.max_rows * 0.8)
                # failed sign-ins go first, so a distributed flood can't push out admin actions
                excess = total - keep
                ids = [r[0] for r in conn.execute(select(T.c.id).where(T.c.action.in_(FAILED_ACTIONS)).order_by(T.c.id).limit(excess))]
                if ids:
                    conn.execute(delete(T).where(T.c.action.in_(FAILED_ACTIONS), T.c.id <= ids[-1]))
                total = conn.execute(select(func.count()).select_from(T)).scalar() or 0
            if total > self.max_rows:
                keep = int(self.max_rows * 0.8)
                cut = conn.execute(select(T.c.id).order_by(T.c.id.desc()).offset(keep).limit(1)).scalar()
                if cut is not None:
                    conn.execute(delete(T).where(T.c.id <= cut))

    def page(self, page: int, size: int = C.AUDIT_PAGE_SIZE):
        T = D.audit
        with self.fd.db.engine.connect() as conn:
            return list(conn.execute(select(T).order_by(T.c.ts.desc(), T.c.id.desc()).offset(page * size).limit(size)))


class Throttle(_Budgeted):
    max_rows = C.THROTTLE_BUDGET_BYTES // C.THROTTLE_ROW_BYTES

    def _bucket(self) -> int:
        return self.fd.now() // 60

    def hit(self, scope: str, ident: str) -> "int | None":
        """Count one attempt in the current minute bucket; returns the bucket so an undo hits the same one.
        None when the write failed: the attempt is not counted, so callers that limit on it must fail closed (K219)."""
        b = self._bucket()
        try:
            T = D.throttle
            cond = (T.c.scope == scope, T.c.ident == ident, T.c.bucket == b)
            with self.fd.db.engine.begin() as conn:
                if conn.execute(update(T).where(*cond).values(n=T.c.n + 1)).rowcount:
                    return b
            try:
                with self.fd.db.engine.begin() as conn:
                    conn.execute(T.insert().values(scope=scope, ident=ident, bucket=b, n=1))
            except IntegrityError:
                with self.fd.db.engine.begin() as conn:
                    conn.execute(update(T).where(*cond).values(n=T.c.n + 1))
                return b
            self._note_new_row()
        except Exception:
            log.warning("foundation: throttle write failed; treating the attempt as over the limit", exc_info=True)
            return None
        return b

    def unhit(self, scope: str, ident: str, bucket: "int | None") -> None:
        """Undo one attempt in the bucket `hit`/`reserve` returned (not the current one: the minute may have rolled)."""
        if bucket is None:
            return
        try:
            T = D.throttle
            with self.fd.db.engine.begin() as conn:
                conn.execute(update(T).where(T.c.scope == scope, T.c.ident == ident, T.c.bucket == bucket,
                                             T.c.n > 0).values(n=T.c.n - 1))
        except Exception:
            log.warning("foundation: throttle undo failed", exc_info=True)

    def reserve(self, scope: str, ident: str, limit: int) -> "int | None":
        """Count this attempt first, then compare: parallel bursts can't all pass a check made before any is recorded.
        Returns the bucket holding the attempt (pass it to `unhit`), or None when over the limit."""
        b = self.hit(scope, ident)
        if b is None:  # K219: a failed write must not leave guessing unlimited
            return None
        if self.count(scope, ident) > limit:
            self.unhit(scope, ident, b)
            return None
        return b

    def count(self, scope: str, ident: str) -> int:
        T = D.throttle
        oldest = (self.fd.now() - C.THROTTLE_WINDOW_S) // 60
        with self.fd.db.engine.connect() as conn:
            return int(conn.execute(select(func.coalesce(func.sum(T.c.n), 0)).where(
                T.c.scope == scope, T.c.ident == ident, T.c.bucket >= oldest)).scalar() or 0)

    def clear(self, scope: str, ident: str) -> None:
        try:
            with self.fd.db.engine.begin() as conn:
                conn.execute(delete(D.throttle).where(D.throttle.c.scope == scope, D.throttle.c.ident == ident))
        except Exception:
            log.warning("foundation: throttle clear failed", exc_info=True)

    def prune(self) -> None:
        T = D.throttle
        oldest = (self.fd.now() - C.THROTTLE_WINDOW_S) // 60
        with self.fd.db.engine.begin() as conn:
            conn.execute(delete(T).where(T.c.bucket < oldest))
            total = conn.execute(select(func.count()).select_from(T)).scalar() or 0
            if total > self.max_rows:
                keep = int(self.max_rows * 0.8)
                cut = conn.execute(select(T.c.bucket).order_by(T.c.bucket.desc()).offset(keep).limit(1)).scalar()
                if cut is not None:
                    conn.execute(delete(T).where(T.c.bucket <= cut))
