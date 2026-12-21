"""Telemetry: request counts, error groups, events and daily active users, all in the app's own database.

Best-effort by design (K194): every write is in its own try block and never fails or slows a request beyond one small
statement; every table has a byte budget enforced on write. Errors keep the exception TYPE and frames (file, line,
function) only: exception text is never stored, because SQL driver messages carry statements and bound parameters.
Known secret env values are removed from everything that is stored, before any length cap.
"""
from __future__ import annotations

import hashlib
import json
import logging
import math
import os
import threading
import time
import traceback
from typing import Any, Mapping

from sqlalchemy import delete, func, select, update
from sqlalchemy.exc import IntegrityError
from starlette.concurrency import run_in_threadpool

from . import config as C
from . import db as D
from .audit import _Budgeted

log = logging.getLogger("foundation")

_LAT_COLS = [f"l{i}" for i in range(len(C.TEL_LATENCY_EDGES_MS) + 1)]
_COUNT_COLS = ["n", "s2", "s3", "s4", "s5", *_LAT_COLS, "ms_sum"]
_LIB_MARKERS = ("site-packages", "/lib/python", "\\lib\\python", "dist-packages")


def lat_bucket(ms: float) -> int:
    for i, edge in enumerate(C.TEL_LATENCY_EDGES_MS):
        if ms <= edge:
            return i
    return len(C.TEL_LATENCY_EDGES_MS)


class Redactor:
    """Removes the values of known secret env vars from text, before any cap is applied."""

    def __init__(self, env: Mapping[str, str]):
        self.env = env

    def values(self) -> list[str]:
        vals = {v for k, v in self.env.items() if C.TEL_REDACT_ENV_RE.match(k) and isinstance(v, str)
                and len(v) >= C.TEL_REDACT_MIN_CHARS}
        return sorted(vals, key=len, reverse=True)

    def __call__(self, text: object, cap: int | None = None) -> str:
        out = str(text)
        for v in self.values():
            if v in out:
                out = out.replace(v, C.TEL_REDACTED)
        return out if cap is None else out[:cap]


class Telemetry:
    """fd.telemetry: track(name, **props), plus the middleware and admin-page data. A no-op when telemetry is off."""

    def __init__(self, fd, enabled: bool = True):
        self.fd = fd
        self.enabled = enabled
        self.redact = Redactor(fd.env)
        self._lock = threading.Lock()
        self._rollup_lock = threading.Lock()
        self._pending: dict[tuple[int, str], list[int]] = {}
        self._routes: set[str] = set()
        self._routes_loaded = False
        self._event_names: set[str] | None = None
        self._dau_seen: set[tuple[int, int]] = set()
        self._dau_pending: set[tuple[int, int]] = set()
        self._flushed_minute = fd.now() // 60
        self._last_rollup = 0
        self._events = _EventsBudget(self)
        self._errors = _ErrorsBudget(self)
        self._days = _DaysBudget(self)
        self._dau_budget = _DauBudget(self)

    # --- requests -------------------------------------------------------------------------------------
    def route_template(self, scope: Mapping[str, Any]) -> str:
        """The route's path template (never the raw path); unmatched requests and overflow become "other"."""
        route = scope.get("route")
        path = getattr(route, "path_format", None) or getattr(route, "path", None)
        if not isinstance(path, str) or not path.startswith("/"):
            return C.TEL_OTHER_ROUTE
        path = self.redact(path, C.TEL_ROUTE_CHARS)
        with self._lock:
            if not self._routes_loaded:
                self._routes_loaded = True
                self._load_routes()
            if path in self._routes:
                return path
            if len(self._routes) >= C.TEL_MAX_ROUTES:
                return C.TEL_OTHER_ROUTE
            self._routes.add(path)
        return path

    def _load_routes(self) -> None:
        try:
            T = D.tel_requests
            with self.fd.db.engine.connect() as conn:
                for (r,) in conn.execute(select(T.c.route).distinct().limit(C.TEL_MAX_ROUTES + 1)):
                    if r != C.TEL_OTHER_ROUTE:
                        self._routes.add(r)
        except Exception:
            log.warning("foundation: telemetry route load failed", exc_info=True)

    def count_request(self, route: str, status: int, ms: float, user_id: int | None = None) -> None:
        try:
            now = self.fd.now()
            minute = now // 60 * 60
            idx = [0] * len(_COUNT_COLS)
            idx[0] = 1
            cls = status // 100
            if cls in (2, 3, 4, 5):
                idx[cls - 1] = 1  # s2..s5 sit at positions 1..4
            idx[5 + lat_bucket(ms)] = 1
            idx[-1] = int(ms)
            with self._lock:
                row = self._pending.get((minute, route))
                if row is None:
                    self._pending[(minute, route)] = idx
                else:
                    for i, v in enumerate(idx):
                        row[i] += v
                if user_id is not None:
                    key = (now // 86400, int(user_id))
                    if key not in self._dau_seen:
                        self._dau_pending.add(key)
        except Exception:
            log.warning("foundation: telemetry count failed", exc_info=True)

    def due(self) -> bool:
        return self.fd.now() // 60 != self._flushed_minute

    def flush(self, everything: bool = True) -> None:
        """Write the pending aggregates (older minutes only unless everything). Best-effort."""
        try:
            now = self.fd.now()
            cur = now // 60 * 60
            with self._lock:
                self._flushed_minute = now // 60
                keys = [k for k in self._pending if everything or k[0] < cur]
                batch = {k: self._pending.pop(k) for k in keys}
                dau = set(self._dau_pending)
                self._dau_pending.clear()
            if batch:
                self._write_requests(batch)
            if dau:
                self._write_dau(dau)
            if now - self._last_rollup > C.TEL_ROLLUP_EVERY_S or batch:
                self.prune_requests()
        except Exception:
            log.warning("foundation: telemetry flush failed", exc_info=True)

    def _write_requests(self, batch: dict[tuple[int, str], list[int]]) -> None:
        T = D.tel_requests
        for (minute, route), vals in batch.items():
            pk = (T.c.bucket == minute, T.c.route == route, T.c.span == 60)
            inc = {c: T.c[c] + v for c, v in zip(_COUNT_COLS, vals)}
            with self.fd.db.engine.begin() as conn:
                if conn.execute(update(T).where(*pk).values(**inc)).rowcount:
                    continue
            try:
                with self.fd.db.engine.begin() as conn:
                    conn.execute(T.insert().values(bucket=minute, route=route, span=60, **dict(zip(_COUNT_COLS, vals))))
            except IntegrityError:  # another replica inserted the same minute first
                with self.fd.db.engine.begin() as conn:
                    conn.execute(update(T).where(*pk).values(**inc))

    def _write_dau(self, dau: set[tuple[int, int]]) -> None:
        T = D.tel_dau
        added = 0
        for day, uid in dau:
            try:
                with self.fd.db.engine.begin() as conn:
                    conn.execute(T.insert().values(day=day, user_id=uid))
                added += 1
            except IntegrityError:
                pass
            with self._lock:
                self._dau_seen.add((day, uid))
        with self._lock:
            if len(self._dau_seen) > 5000:  # bounded memory: the table's primary key stays the source of truth
                self._dau_seen = {k for k in self._dau_seen if k[0] >= self.fd.now() // 86400}
        for _ in range(added):
            self._dau_budget._note_new_row()

    def prune_requests(self) -> None:
        now = self.fd.now()
        T = D.tel_requests
        with self._rollup_lock, self.fd.db.engine.begin() as conn:
            self._last_rollup = now
            conn.execute(delete(T).where(T.c.bucket < now - C.TEL_REQUESTS_RETENTION_S))
            cut = now // 3600 * 3600 - C.TEL_ROLLUP_AFTER_S
            candidates = list(conn.execute(select(T).where(T.c.span == 60, T.c.bucket < cut)))
            old = []
            for r in candidates:  # a row only counts if THIS run deleted it, so overlapping runs can't merge it twice
                if conn.execute(delete(T).where(T.c.bucket == r.bucket, T.c.route == r.route, T.c.span == 60)).rowcount:
                    old.append(r)
            merged: dict[tuple[int, str], list[int]] = {}
            for r in old:
                key = (r.bucket // 3600 * 3600, r.route)
                acc = merged.setdefault(key, [0] * len(_COUNT_COLS))
                for i, c in enumerate(_COUNT_COLS):
                    acc[i] += int(getattr(r, c))
            for (hour, route), vals in merged.items():
                pk = (T.c.bucket == hour, T.c.route == route, T.c.span == 3600)
                inc = {c: T.c[c] + v for c, v in zip(_COUNT_COLS, vals)}
                if not conn.execute(update(T).where(*pk).values(**inc)).rowcount:
                    conn.execute(T.insert().values(bucket=hour, route=route, span=3600, **dict(zip(_COUNT_COLS, vals))))
            max_rows = C.TEL_REQUESTS_BUDGET_BYTES // C.TEL_REQUESTS_ROW_BYTES
            total = conn.execute(select(func.count()).select_from(T)).scalar() or 0
            if total > max_rows:
                keep = int(max_rows * 0.8)
                cutoff = conn.execute(select(T.c.bucket).order_by(T.c.bucket.desc()).offset(keep).limit(1)).scalar()
                if cutoff is not None:
                    conn.execute(delete(T).where(T.c.bucket <= cutoff))

    # --- errors ---------------------------------------------------------------------------------------
    @staticmethod
    def _relative(fn: str, cwd: str) -> str:
        """Paths relative to the app root; library files lose their install prefix; other absolute paths keep 2 segments."""
        norm = fn.replace("\\", "/")
        for marker in ("/site-packages/", "/dist-packages/"):
            if marker in norm:
                return norm.split(marker, 1)[1]
        if "/lib/python" in norm:
            tail = norm.split("/lib/python", 1)[1]
            return "stdlib/" + tail.split("/", 1)[1] if "/" in tail else tail
        if fn.startswith(cwd):
            return fn[len(cwd):]
        if norm.startswith("/") or (len(norm) > 1 and norm[1] == ":"):
            return "/".join(norm.rstrip("/").split("/")[-2:])
        return fn

    def frames_of(self, exc: BaseException) -> list[list[Any]]:
        """(file, line, function) for the app's frames, plus the deepest library frame; no locals, no source, no message."""
        raw = traceback.extract_tb(exc.__traceback__)
        cwd = os.getcwd().rstrip("/\\") + os.sep
        out: list[list[Any]] = []
        for fr in raw:
            fn = fr.filename or ""
            lib = any(m in fn for m in _LIB_MARKERS)
            fn = self._relative(fn, cwd)
            out.append([self.redact(fn)[-C.TEL_FRAME_FILE_CHARS:], int(fr.lineno or 0),
                        self.redact(fr.name or "", C.TEL_FRAME_FUNC_CHARS), lib])
        app_frames = [f for f in out if not f[3]]
        keep = app_frames[-C.TEL_ERROR_FRAMES:]
        if out and out[-1][3]:  # raised inside a library: keep that frame as the last line
            keep = keep[-(C.TEL_ERROR_FRAMES - 1):] + [out[-1]]
        if not keep:
            keep = out[-C.TEL_ERROR_FRAMES:]
        return [f[:3] for f in keep]

    def record_error(self, exc: BaseException, route: str) -> None:
        """Group an unhandled exception by type, route and frames. Never stores str(exc). Best-effort."""
        try:
            if not self.enabled:
                return
            etype = self.redact(f"{type(exc).__module__}.{type(exc).__qualname__}", C.TEL_ERROR_TYPE_CHARS)
            route = self.redact(route, C.TEL_ROUTE_CHARS)
            frames = self.frames_of(exc)
            gh = hashlib.sha256(json.dumps([etype, route, frames]).encode()).hexdigest()[:32]
            text = json.dumps(frames, separators=(",", ":"))
            size = C.TEL_ERRORS_ROW_BYTES + len(text)
            now = self.fd.now()
            T = D.tel_errors
            with self.fd.db.engine.begin() as conn:
                if conn.execute(update(T).where(T.c.hash == gh).values(n=T.c.n + 1, last_seen=now)).rowcount:
                    return
            try:
                with self.fd.db.engine.begin() as conn:
                    conn.execute(T.insert().values(hash=gh, etype=etype, route=route, frames=text, first_seen=now,
                                                   last_seen=now, n=1, size=size))
            except IntegrityError:
                with self.fd.db.engine.begin() as conn:
                    conn.execute(update(T).where(T.c.hash == gh).values(n=T.c.n + 1, last_seen=now))
                return
            self._errors._note_new_row()
        except Exception:
            log.warning("foundation: telemetry error record failed", exc_info=True)

    # --- events ---------------------------------------------------------------------------------------
    def track(self, name: str, **props: Any) -> None:
        """Count a product event. Raises ValueError for a bad name or properties (a code bug); the write itself is
        best-effort. Properties may hold personal data: keep them minimal. Raw events are kept 7 days, counts 90."""
        clean = self.validate_event(name, props)
        if not self.enabled:
            return
        try:
            now = self.fd.now()
            name = self.redact(name)
            props_text = self.redact(json.dumps(clean, separators=(",", ":"), sort_keys=True))
            if len(props_text) > 4 * C.TEL_EVENT_MAX_PROPS * C.TEL_EVENT_PROP_CHARS:
                props_text = "{}"
            counted = self._event_name_for_count(name)
            day = now // 86400
            T = D.tel_event_days
            cond = (T.c.day == day, T.c.name == counted)
            with self.fd.db.engine.begin() as conn:
                updated = conn.execute(update(T).where(*cond).values(n=T.c.n + 1)).rowcount
            if not updated:
                try:
                    with self.fd.db.engine.begin() as conn:
                        conn.execute(T.insert().values(day=day, name=counted, n=1))
                    self._days._note_new_row()
                except IntegrityError:
                    with self.fd.db.engine.begin() as conn:
                        conn.execute(update(T).where(*cond).values(n=T.c.n + 1))
            with self.fd.db.engine.begin() as conn:
                conn.execute(D.tel_events.insert().values(ts=now, name=name, props=props_text,
                                                          size=C.TEL_EVENTS_ROW_BYTES + len(name) + len(props_text)))
            self._events._note_new_row()
        except Exception:
            log.warning("foundation: telemetry track failed", exc_info=True)

    @staticmethod
    def validate_event(name: object, props: Mapping[str, Any]) -> dict[str, Any]:
        if not isinstance(name, str) or not C.TEL_EVENT_NAME_RE.match(name):
            raise ValueError("event names are 1 to 64 characters of a-z, 0-9, _ and .")
        if len(props) > C.TEL_EVENT_MAX_PROPS:
            raise ValueError(f"an event takes at most {C.TEL_EVENT_MAX_PROPS} properties")
        clean: dict[str, Any] = {}
        for k, v in props.items():
            if not C.TEL_EVENT_PROP_RE.match(k):
                raise ValueError("property names start with a letter and use a-z, 0-9 and _ (max 32)")
            if isinstance(v, bool) or not isinstance(v, (str, int, float)):
                raise ValueError("property values are strings or numbers")
            if isinstance(v, float) and not math.isfinite(v):
                raise ValueError("property numbers must be finite")
            if isinstance(v, int) and abs(v) >= 2 ** 63:
                raise ValueError("property numbers are limited to 64 bits")
            clean[k] = v[:C.TEL_EVENT_PROP_CHARS] if isinstance(v, str) else v
        return clean

    def _event_name_for_count(self, name: str) -> str:
        if self._event_names is None:
            T = D.tel_event_days
            with self.fd.db.engine.connect() as conn:
                self._event_names = {r[0] for r in conn.execute(select(T.c.name).distinct().limit(C.TEL_MAX_EVENT_NAMES + 1))}
        if name in self._event_names:
            return name
        if len(self._event_names) >= C.TEL_MAX_EVENT_NAMES:
            return C.TEL_OTHER_ROUTE
        self._event_names.add(name)
        return name

    # --- shutdown -------------------------------------------------------------------------------------
    def shutdown(self) -> None:
        if self.enabled:
            self.flush(everything=True)


def _trim_by_size(fd, T, order_col, max_bytes: int, size_col=None, row_bytes: int = 0) -> None:
    """Delete the oldest rows (by order_col) until the table is back at 80% of its byte budget."""
    with fd.db.engine.begin() as conn:
        if size_col is not None:
            total = conn.execute(select(func.coalesce(func.sum(size_col), 0))).scalar() or 0
            rows = conn.execute(select(func.count()).select_from(T)).scalar() or 0
            if total <= max_bytes or rows == 0:
                return
            avg = max(1, total // rows)
            drop = -(-(total - int(max_bytes * 0.8)) // avg)
        else:
            rows = conn.execute(select(func.count()).select_from(T)).scalar() or 0
            max_rows = max_bytes // row_bytes
            if rows <= max_rows:
                return
            drop = rows - int(max_rows * 0.8)
        cut = conn.execute(select(order_col).order_by(order_col.asc()).offset(max(0, drop - 1)).limit(1)).scalar()
        if cut is not None:
            conn.execute(delete(T).where(order_col <= cut))


class _EventsBudget(_Budgeted):
    def __init__(self, tel):
        super().__init__(tel.fd)

    def prune(self) -> None:
        T = D.tel_events
        with self.fd.db.engine.begin() as conn:
            conn.execute(delete(T).where(T.c.ts < self.fd.now() - C.TEL_EVENT_RAW_RETENTION_S))
        _trim_by_size(self.fd, T, T.c.id, C.TEL_EVENTS_BUDGET_BYTES, size_col=T.c.size)


class _ErrorsBudget(_Budgeted):
    def __init__(self, tel):
        super().__init__(tel.fd)

    def prune(self) -> None:
        T = D.tel_errors
        with self.fd.db.engine.begin() as conn:
            conn.execute(delete(T).where(T.c.last_seen < self.fd.now() - C.TEL_ERROR_RETENTION_S))
            total = conn.execute(select(func.count()).select_from(T)).scalar() or 0
            if total > C.TEL_MAX_ERROR_GROUPS:
                cut = conn.execute(select(T.c.last_seen, T.c.id).order_by(T.c.last_seen.desc(), T.c.id.desc())
                                   .offset(C.TEL_MAX_ERROR_GROUPS - 1).limit(1)).first()
                if cut is not None:
                    conn.execute(delete(T).where((T.c.last_seen < cut[0]) | ((T.c.last_seen == cut[0]) & (T.c.id < cut[1]))))
        _trim_by_size(self.fd, T, T.c.last_seen, C.TEL_ERRORS_BUDGET_BYTES, size_col=T.c.size)


class _DaysBudget(_Budgeted):
    def __init__(self, tel):
        super().__init__(tel.fd)

    def prune(self) -> None:
        T = D.tel_event_days
        with self.fd.db.engine.begin() as conn:
            conn.execute(delete(T).where(T.c.day < (self.fd.now() - C.TEL_EVENT_DAYS_RETENTION_S) // 86400))
        _trim_by_size(self.fd, T, T.c.day, C.TEL_EVENT_DAYS_BUDGET_BYTES, row_bytes=C.TEL_EVENT_DAYS_ROW_BYTES)


class _DauBudget(_Budgeted):
    def __init__(self, tel):
        super().__init__(tel.fd)

    def prune(self) -> None:
        T = D.tel_dau
        with self.fd.db.engine.begin() as conn:
            conn.execute(delete(T).where(T.c.day < (self.fd.now() - C.TEL_DAU_RETENTION_S) // 86400))
        _trim_by_size(self.fd, T, T.c.day, C.TEL_DAU_BUDGET_BYTES, row_bytes=C.TEL_DAU_ROW_BYTES)


class TelemetryMiddleware:
    """Pure ASGI middleware, added outermost so it also sees the CSRF 403s and unhandled exceptions."""

    def __init__(self, app, tel: Telemetry):
        self.app = app
        self.tel = tel

    async def __call__(self, scope, receive, send):
        if scope["type"] != "http" or scope["path"].startswith("/__foundation/"):
            return await self.app(scope, receive, send)
        started = time.perf_counter()
        status = [0]

        async def send_wrapper(message):
            if message["type"] == "http.response.start":
                status[0] = message["status"]
            await send(message)

        failure: Exception | None = None
        try:
            await self.app(scope, receive, send_wrapper)
        except Exception as exc:
            failure = exc
            raise
        finally:
            await self._after(scope, status[0], (time.perf_counter() - started) * 1000, failure)

    async def _after(self, scope, status: int, ms: float, failure: Exception | None) -> None:
        tel = self.tel
        if failure is None and not status:
            return  # the client went away before any response: nothing to count
        try:
            route = tel.route_template(scope)
            user = (scope.get("state") or {}).get("_fd_user")
            uid = getattr(user, "id", None)
            tel.count_request(route, 500 if failure is not None else (status or 500), ms, uid)
            if failure is not None:
                await run_in_threadpool(tel.record_error, failure, route)
            if tel.due() or tel._dau_pending:
                await run_in_threadpool(tel.flush, False)
        except Exception:
            log.warning("foundation: telemetry middleware failed", exc_info=True)
