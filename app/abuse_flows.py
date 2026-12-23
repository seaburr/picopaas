"""Outbound abuse detection from tenant pods (admin alerts only, never an automatic suspend).

Design: the Hubble relay's ring buffer holds only ~90 s of flows on a busy node, so polling "the last 10 minutes" loses
scans. Instead ONE background thread (own asyncio loop), running only on the leader replica, FOLLOWS the relay's flow
stream (new outbound TCP connections to the internet, and flows dropped by policy) and folds each flow into
`FlowAggregator`: per app namespace, a rolling window (ABUSE_FLOWS_WINDOW_MINUTES) of distinct destination hosts, ports,
brute-force-port fan-out sets and dropped counts. Memory is bounded (distinct sets stop growing at
ABUSE_FLOWS_CAP_FACTOR x their alert threshold; at most ABUSE_FLOWS_MAX_NAMESPACES namespaces). The scheduler job
`run(db)` only evaluates the aggregates and upserts `SecurityAlert` rows through app/security_alerts.py (same dedupe,
acknowledge and purge behaviour). Evidence is counts, ports, the window and the app id: destination addresses are
counted in memory and never stored. Thresholds: app/config.py (ABUSE_*).

Kinds: outbound_host_scan (high), outbound_port_scan (high), outbound_brute_force (medium), outbound_blocked_ports (low).
A relay that is down logs once per outage and raises no alert (nothing here may break the security-alerts job).
Aggregates and stream status are per process; only the leader streams, so a non-leader replica shows the stream down.
"""
from __future__ import annotations

import asyncio
import logging
import random
import re
import threading
from collections import deque
from datetime import datetime, timedelta
from typing import Callable, Optional

from sqlalchemy.orm import Session

from app import config
from app.abuse_signals import deleted_app_ids
from app.providers.base import FlowRecord, FlowSource, FlowSourceError
from app.security_alerts import Finding, _now, upsert

log = logging.getLogger(__name__)
_NS = re.compile(r"^app-(\d+)$")
_PRUNE_EVERY = timedelta(seconds=5)  # minimum flow-time gap between full-set prunes forced by a full set


def _top_ports(counts: dict[int, int]) -> list[int]:
    return [p for p, _ in sorted(counts.items(), key=lambda kv: (-kv[1], kv[0]))[:config.ABUSE_EVIDENCE_TOP_PORTS]]


def _cap(threshold: int) -> int:
    return max(1, int(threshold * config.ABUSE_FLOWS_CAP_FACTOR))


class _NsAgg:
    """Rolling-window state of one namespace. Dicts map a distinct item to the time it was last seen."""

    __slots__ = ("dsts", "ports", "brute", "dropped", "conn_minutes", "pruned_to")

    def __init__(self) -> None:
        self.dsts: dict[str, datetime] = {}
        self.ports: dict[int, list] = {}  # port -> [new connections, last seen]
        self.brute: dict[int, dict[str, datetime]] = {}
        self.dropped: deque = deque()  # (at, port), newest last
        self.conn_minutes: dict[int, int] = {}  # minute bucket -> new connections (bounded by the window)
        self.pruned_to: Optional[datetime] = None

    def prune(self, cutoff: datetime) -> None:
        self.pruned_to = cutoff
        self.dsts = {k: v for k, v in self.dsts.items() if v >= cutoff}
        self.ports = {k: v for k, v in self.ports.items() if v[1] >= cutoff}
        for p in list(self.brute):
            self.brute[p] = {k: v for k, v in self.brute[p].items() if v >= cutoff}
            if not self.brute[p]:
                del self.brute[p]
        while self.dropped and self.dropped[0][0] < cutoff:
            self.dropped.popleft()
        floor = int(cutoff.timestamp() // 60)
        self.conn_minutes = {k: v for k, v in self.conn_minutes.items() if k >= floor}

    def prune_at_cap(self, cutoff: datetime) -> None:
        """Prune because a set is full, at most once per _PRUNE_EVERY of flow time: a tenant flooding new items must not
        make every flow pay an O(n) rebuild under the lock (CPU amplification on the API pod)."""
        if self.pruned_to is None or cutoff - self.pruned_to >= _PRUNE_EVERY:
            self.prune(cutoff)

    def empty(self) -> bool:
        return not (self.dsts or self.ports or self.brute or self.dropped or self.conn_minutes)


class FlowAggregator:
    """Thread-safe in-memory aggregate fed by the stream thread and read by the evaluation job."""

    def __init__(self) -> None:
        self._lock = threading.Lock()
        self._ns: dict[str, _NsAgg] = {}
        self.flows_seen = 0
        self.last_flow_at: Optional[datetime] = None  # wall clock when the last flow arrived
        self._seen_at_last_run = 0
        self._ns_pruned_to: Optional[datetime] = None

    # -- feed -----------------------------------------------------------------------------------------------------
    def add(self, f: FlowRecord) -> None:
        if not _NS.match(f.namespace):
            return
        window = timedelta(minutes=config.ABUSE_FLOWS_WINDOW_MINUTES)
        with self._lock:
            self.flows_seen += 1
            self.last_flow_at = _now()
            agg = self._ns.get(f.namespace)
            if agg is None:
                if len(self._ns) >= config.ABUSE_FLOWS_MAX_NAMESPACES:
                    if self._ns_pruned_to is None or f.at - self._ns_pruned_to >= _PRUNE_EVERY:
                        self._ns_pruned_to = f.at
                        self._prune_locked(f.at - window)
                    if len(self._ns) >= config.ABUSE_FLOWS_MAX_NAMESPACES:
                        return  # bounded: a flood of namespaces cannot grow memory
                agg = self._ns[f.namespace] = _NsAgg()
            cutoff = f.at - window
            if f.verdict == "dropped":
                if len(agg.dropped) >= _cap(config.ABUSE_DROPPED_MIN):
                    agg.prune_at_cap(cutoff)
                if len(agg.dropped) < _cap(config.ABUSE_DROPPED_MIN):
                    agg.dropped.append((f.at, f.dst_port))
                return
            if not f.new_connection:
                return
            self._add_to(agg.dsts, f.dst, f.at, _cap(config.ABUSE_SCAN_DISTINCT_DSTS), agg, cutoff)
            slot = agg.ports.get(f.dst_port)
            if slot is not None:
                slot[0] += 1
                slot[1] = max(slot[1], f.at)
            else:
                if len(agg.ports) >= _cap(config.ABUSE_SCAN_DISTINCT_PORTS):
                    agg.prune_at_cap(cutoff)
                if len(agg.ports) < _cap(config.ABUSE_SCAN_DISTINCT_PORTS):
                    agg.ports[f.dst_port] = [1, f.at]
            if f.dst_port in config.ABUSE_BRUTE_PORTS:
                self._add_to(agg.brute.setdefault(f.dst_port, {}), f.dst, f.at, _cap(config.ABUSE_BRUTE_DISTINCT_DSTS),
                             agg, cutoff)
            m = int(f.at.timestamp() // 60)
            agg.conn_minutes[m] = agg.conn_minutes.get(m, 0) + 1

    @staticmethod
    def _add_to(d: dict, key, at: datetime, cap: int, agg: _NsAgg, cutoff: datetime) -> None:
        if key in d:
            d[key] = max(d[key], at)
            return
        if len(d) >= cap:
            agg.prune_at_cap(cutoff)
        if len(d) < cap:
            d[key] = at

    def _prune_locked(self, cutoff: datetime) -> None:
        for ns in list(self._ns):
            self._ns[ns].prune(cutoff)
            if self._ns[ns].empty():
                del self._ns[ns]

    # -- read -----------------------------------------------------------------------------------------------------
    def namespaces(self) -> int:
        with self._lock:
            return len(self._ns)

    def seen_since_last_run(self) -> int:
        with self._lock:
            n = self.flows_seen - self._seen_at_last_run
            self._seen_at_last_run = self.flows_seen
            return n

    def evaluate(self, now: datetime) -> list[Finding]:
        window = config.ABUSE_FLOWS_WINDOW_MINUTES
        with self._lock:
            self._prune_locked(now - timedelta(minutes=window))
            out: list[Finding] = []
            for ns, agg in self._ns.items():
                out += self._evaluate_ns(int(_NS.match(ns).group(1)), agg, window)
            return out

    @staticmethod
    def _evaluate_ns(app_id: int, agg: _NsAgg, window: int) -> list[Finding]:
        out: list[Finding] = []

        def finding(kind, sev, msg, first, last, extra):
            ev = {"app_id": app_id, "window_minutes": window, **extra}
            return Finding(kind, sev, f"{kind}:app:{app_id}", msg, first, last, "app", str(app_id), ev)

        if agg.dsts or agg.ports:
            dsts, ports = len(agg.dsts), len(agg.ports)
            stamps = list(agg.dsts.values()) + [v[1] for v in agg.ports.values()]
            first, last = min(stamps), max(stamps)
            port_counts = {p: v[0] for p, v in agg.ports.items()}
            base = {"new_connections": sum(agg.conn_minutes.values()), "distinct_destinations": dsts,
                    "distinct_ports": ports, "top_ports": _top_ports(port_counts)}
            if dsts >= config.ABUSE_SCAN_DISTINCT_DSTS:
                out.append(finding(
                    "outbound_host_scan", "high",
                    f"An app opened connections to {dsts} distinct internet hosts in {window} minutes "
                    "(host scan pattern).", first, last, base))
            if ports >= config.ABUSE_SCAN_DISTINCT_PORTS and dsts <= config.ABUSE_SCAN_PORT_MAX_HOSTS:
                out.append(finding(
                    "outbound_port_scan", "high",
                    f"An app opened connections to {ports} distinct ports on {dsts} internet hosts in "
                    f"{window} minutes (port scan pattern).", first, last, base))
            brute = {p: h for p, h in agg.brute.items() if len(h) >= config.ABUSE_BRUTE_DISTINCT_DSTS}
            if brute:
                worst = max(len(h) for h in brute.values())
                stamps = [t for h in brute.values() for t in h.values()]
                out.append(finding(
                    "outbound_brute_force", "medium",
                    f"An app opened connections to up to {worst} distinct internet hosts on login ports "
                    f"{', '.join(str(p) for p in sorted(brute))} in {window} minutes (brute-force fan-out).",
                    min(stamps), max(stamps),
                    {**base, "brute_ports": sorted(brute), "brute_max_destinations": worst}))
        if len(agg.dropped) >= config.ABUSE_DROPPED_MIN:
            pc: dict[int, int] = {}
            for _, port in agg.dropped:
                pc[port] = pc.get(port, 0) + 1
            out.append(finding(
                "outbound_blocked_ports", "low",
                f"An app repeatedly tried blocked outbound ports ({len(agg.dropped)} dropped connections in "
                f"{window} minutes).", agg.dropped[0][0], agg.dropped[-1][0],
                {"dropped": len(agg.dropped), "top_ports": _top_ports(pc)}))
        return out


class FlowStreamer:
    """One daemon thread with its own event loop that follows `source.stream()` into `agg`, only while `is_leader()`
    is true (re-checked every ABUSE_FLOWS_LEADER_RECHECK_S). Errors reconnect with capped exponential backoff and
    jitter; one warning per outage, one line on recovery."""

    def __init__(self, source: FlowSource, agg: FlowAggregator, is_leader: Callable[[], bool]) -> None:
        self.source, self.agg, self.is_leader = source, agg, is_leader
        self.up = False
        self.outage = False
        self.errors = 0
        self._thread: Optional[threading.Thread] = None
        self._loop: Optional[asyncio.AbstractEventLoop] = None
        self._task: Optional[asyncio.Task] = None
        self._stop = threading.Event()

    # -- lifecycle ------------------------------------------------------------------------------------------------
    def start(self) -> None:
        if self._thread is not None:
            return
        self._thread = threading.Thread(target=self._run, name="abuse-flow-stream", daemon=True)
        self._thread.start()

    def stop(self, timeout: float = 5.0) -> None:
        self._stop.set()
        loop, task = self._loop, self._task
        if loop is not None and task is not None and not loop.is_closed():
            try:
                loop.call_soon_threadsafe(task.cancel)
            except RuntimeError:
                pass
        if self._thread is not None:
            self._thread.join(timeout)
        self.up = False

    @property
    def running(self) -> bool:
        return self._thread is not None and self._thread.is_alive()

    def _run(self) -> None:
        loop = asyncio.new_event_loop()
        self._loop = loop
        try:
            self._task = loop.create_task(self._main())
            loop.run_until_complete(self._task)
        except asyncio.CancelledError:
            pass
        except Exception:
            log.exception("abuse flows: stream thread crashed")
        finally:
            self.up = False
            try:
                loop.run_until_complete(loop.shutdown_asyncgens())
            finally:
                loop.close()

    # -- loop -----------------------------------------------------------------------------------------------------
    async def _leader(self) -> bool:
        try:
            return bool(await asyncio.get_running_loop().run_in_executor(None, self.is_leader))
        except Exception:
            log.exception("abuse flows: leader check failed")
            return False

    async def _sleep(self, seconds: float) -> None:
        end = asyncio.get_running_loop().time() + seconds
        while not self._stop.is_set() and (left := end - asyncio.get_running_loop().time()) > 0:
            await asyncio.sleep(min(left, 0.2))

    async def _main(self) -> None:
        backoff = config.ABUSE_FLOWS_BACKOFF_MIN_S
        while not self._stop.is_set():
            if not await self._leader():
                self.up = False
                await self._sleep(config.ABUSE_FLOWS_LEADER_RECHECK_S)
                continue
            try:
                await self._follow()
            except Exception as e:  # anything else (a bug on hostile input) must not end the stream
                self.up = False
                self.errors += 1
                if not self.outage:
                    log.warning("abuse flows: stream unavailable, retrying until it recovers: %s", e)
                self.outage = True
                await self._sleep(backoff * random.uniform(0.5, 1.0))
                backoff = min(backoff * 2, config.ABUSE_FLOWS_BACKOFF_MAX_S)
            else:  # left because leadership was lost
                self.up = False
                backoff = config.ABUSE_FLOWS_BACKOFF_MIN_S

    async def _follow(self) -> None:
        """Consume the stream until it fails (FlowSourceError) or leadership is lost (returns)."""
        consumer = asyncio.ensure_future(self._consume())
        try:
            while True:
                done, _ = await asyncio.wait({consumer}, timeout=config.ABUSE_FLOWS_LEADER_RECHECK_S)
                if done:
                    consumer.result()
                    raise FlowSourceError("stream ended")
                if self._stop.is_set() or not await self._leader():
                    return
        finally:
            if not consumer.done():
                consumer.cancel()
                try:
                    await consumer
                except (asyncio.CancelledError, FlowSourceError):
                    pass

    async def _consume(self) -> None:
        stream = self.source.stream()
        try:
            async for item in stream:
                if not self.up:
                    self.up = True
                    if self.outage:
                        log.info("abuse flows: stream reachable again")
                        self.outage = False
                if item is not None:
                    self.agg.add(item)
        finally:
            aclose = getattr(stream, "aclose", None)
            if aclose is not None:
                await aclose()

    def status(self) -> dict:
        return {"enabled": config.ABUSE_FLOWS_ENABLED, "running": self.running, "up": self.up,
                "last_flow_at": self.agg.last_flow_at, "flows_seen": self.agg.flows_seen,
                "namespaces": self.agg.namespaces()}


# Process-wide instances (the stream is started from the app lifespan on the leader; tests build their own).
aggregator = FlowAggregator()
streamer: Optional[FlowStreamer] = None


def start_stream() -> Optional[FlowStreamer]:
    """Start the background stream (lifespan: RECONCILER_ENABLED and ABUSE_FLOWS_ENABLED)."""
    global streamer
    if not config.ABUSE_FLOWS_ENABLED or streamer is not None:
        return streamer
    from app.dependencies import get_flow_source
    from app.scheduler import try_acquire_leader

    streamer = FlowStreamer(get_flow_source(), aggregator, try_acquire_leader)
    streamer.start()
    return streamer


def stop_stream() -> None:
    global streamer
    if streamer is not None:
        streamer.stop()
        streamer = None


def status() -> dict:
    """Stream status for the admin views (this process only: just the leader replica streams)."""
    if streamer is not None:
        return streamer.status()
    return {"enabled": config.ABUSE_FLOWS_ENABLED, "running": False, "up": False,
            "last_flow_at": aggregator.last_flow_at, "flows_seen": aggregator.flows_seen,
            "namespaces": aggregator.namespaces()}


def run(db: Session, now: Optional[datetime] = None, agg: Optional[FlowAggregator] = None,
        up: Optional[bool] = None) -> int:
    """Evaluate the aggregates and upsert alerts. Returns the number opened or merged; 0 when disabled. No network call."""
    if not config.ABUSE_FLOWS_ENABLED:
        return 0
    agg = agg or aggregator
    if up is None:
        up = bool(streamer and streamer.up)
    now = now or _now()
    changed = 0
    try:
        findings = agg.evaluate(now)
        gone = deleted_app_ids(db, {int(f.subject_id) for f in findings})  # a deleted app's namespace must not alert
        for f in findings:
            if int(f.subject_id) in gone:
                continue
            if upsert(db, f) is not None:
                changed += 1
        db.commit()
    except Exception:
        db.rollback()
        log.exception("abuse flows: evaluating failed")
        return 0
    log.info("abuse flows: stream up=%s, %d flows seen since last run, %d namespaces, %d alerts",
             up, agg.seen_since_last_run(), agg.namespaces(), changed)
    return changed
