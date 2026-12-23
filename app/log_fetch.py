"""Bounded, non-hanging log reads for GET /apps/{id}/logs.

Logs are user-driven and always read fresh. What this adds:
- a hard wait limit (config.LOGS_READ_TIMEOUT_S): the Kubernetes read runs on a small thread pool; when it is slow
  the request returns the last good result for the same (namespace, tail, pod) flagged stale (or an empty partial),
  and the read still finishes in the background and refreshes that fallback;
- a bounded in-memory LRU of last good results (entries and bytes capped in config). Per process, never persisted.
Keys are namespaces derived from the app id after the route's permission check; entries are never shared across apps.
"""
import logging
import threading
import time
from collections import OrderedDict
from concurrent.futures import Future, ThreadPoolExecutor, TimeoutError as FutureTimeout
from dataclasses import dataclass
from datetime import datetime, timedelta, timezone
from typing import Optional

from app import config
from app.providers.base import KubeProvider, PodLogs

log = logging.getLogger(__name__)
_pool = ThreadPoolExecutor(max_workers=config.LOGS_READ_WORKERS, thread_name_prefix="logs-read")
_inflight = threading.BoundedSemaphore(config.LOG_FETCH_MAX_INFLIGHT)
_lock = threading.Lock()
_cache: "OrderedDict[tuple, _Entry]" = OrderedDict()
_bytes = 0


@dataclass
class _Entry:
    result: PodLogs
    at: float
    size: int


@dataclass
class LogRead:
    result: Optional[PodLogs]
    stale: bool = False  # result is an older read (Kubernetes was slow or failed)
    partial: bool = False  # nothing usable arrived in time
    as_of: Optional[datetime] = None  # when `result` was read


def _size(r: PodLogs) -> int:
    return sum(len(x) for x in r.lines) + sum(len(x) for s in r.sections for x in s.lines) + 256


def _store(key: tuple, result: PodLogs) -> None:
    global _bytes
    size = _size(result)
    if size > config.LOGS_FALLBACK_MAX_BYTES:
        return
    with _lock:
        old = _cache.pop(key, None)
        if old:
            _bytes -= old.size
        _cache[key] = _Entry(result, time.monotonic(), size)
        _bytes += size
        while _cache and (len(_cache) > config.LOGS_FALLBACK_MAX_ENTRIES or _bytes > config.LOGS_FALLBACK_MAX_BYTES):
            _, ev = _cache.popitem(last=False)
            _bytes -= ev.size


def _fallback(key: tuple) -> Optional[tuple[PodLogs, float]]:
    global _bytes
    with _lock:
        e = _cache.get(key)
        if e is None:
            return None
        age = time.monotonic() - e.at
        if age > config.LOGS_FALLBACK_MAX_AGE_S:
            del _cache[key]
            _bytes -= e.size
            return None
        _cache.move_to_end(key)
        return e.result, age


def clear() -> None:
    global _bytes
    with _lock:
        _cache.clear()
        _bytes = 0


def stats() -> tuple[int, int]:
    with _lock:
        return len(_cache), _bytes


def _read(kube: KubeProvider, namespace: str, tail: int, pod: Optional[str]) -> PodLogs:
    try:
        result = kube.pod_logs(namespace, tail, pod)
        _store((namespace, tail, pod), result)
        return result
    finally:
        _inflight.release()


def read_logs(kube: KubeProvider, namespace: str, tail: int, pod: Optional[str]) -> LogRead:
    """Fresh read when Kubernetes answers in time. LookupError (unknown pod) propagates; any other failure or a
    timeout falls back to the last good result (stale) or None (partial)."""
    key = (namespace, tail, pod)
    fut: Optional[Future] = None
    if _inflight.acquire(blocking=False):
        try:
            fut = _pool.submit(_read, kube, namespace, tail, pod)
        except BaseException:
            _inflight.release()
            raise
    try:
        if fut is None:
            raise RuntimeError("log read queue full")
        return LogRead(fut.result(timeout=config.LOGS_READ_TIMEOUT_S), as_of=datetime.now(timezone.utc))
    except LookupError:
        raise
    except FutureTimeout:
        log.warning("logs read for %s timed out after %ss", namespace, config.LOGS_READ_TIMEOUT_S)
    except Exception as exc:  # noqa: BLE001
        log.warning("logs read for %s failed: %s", namespace, type(exc).__name__)
    fb = _fallback(key)
    if fb is None:
        return LogRead(None, partial=True)
    result, age = fb
    return LogRead(result, stale=True, as_of=datetime.now(timezone.utc) - timedelta(seconds=age))
