"""Outbound abuse detection from tenant pods (admin alerts only, never an automatic suspend).

`run(db, source)` pulls recent egress flows (new connections to the internet, and flows dropped by policy) from the
FlowSource (Hubble relay), counts per app namespace and upserts `SecurityAlert` rows through app/security_alerts.py
(same dedupe, acknowledge and purge behaviour). Evidence is counts, ports, the window and the app id: destination
addresses are counted in memory and never stored. Thresholds: app/config.py (ABUSE_*).

Kinds: outbound_host_scan (high), outbound_port_scan (high), outbound_brute_force (medium), outbound_blocked_ports (low).
A relay that is down logs once per outage and raises no alert (the job must never break the security-alerts job).
"""
from __future__ import annotations

import logging
import re
from collections import defaultdict
from datetime import datetime, timedelta
from typing import Optional

from sqlalchemy.orm import Session

from app import config
from app.providers.base import FlowRecord, FlowSource, FlowSourceError
from app.security_alerts import Finding, _now, upsert

log = logging.getLogger(__name__)
_NS = re.compile(r"^app-(\d+)$")
_relay_down = False  # per process: log the outage once, and the recovery


def _top_ports(counts: dict[int, int]) -> list[int]:
    return [p for p, _ in sorted(counts.items(), key=lambda kv: (-kv[1], kv[0]))[:config.ABUSE_EVIDENCE_TOP_PORTS]]


def evaluate(flows: list[FlowRecord], window_minutes: int) -> list[Finding]:
    by_ns: dict[str, list[FlowRecord]] = defaultdict(list)
    for f in flows:
        if _NS.match(f.namespace):
            by_ns[f.namespace].append(f)
    out: list[Finding] = []
    for ns, rows in by_ns.items():
        app_id = _NS.match(ns).group(1)
        conns = [r for r in rows if r.verdict == "forwarded" and r.new_connection]
        dropped = [r for r in rows if r.verdict == "dropped"]

        def finding(kind, sev, msg, used, extra):
            ev = {"app_id": int(app_id), "window_minutes": window_minutes, **extra}
            return Finding(kind, sev, f"{kind}:app:{app_id}", msg, min(r.at for r in used), max(r.at for r in used),
                           "app", app_id, ev)

        if conns:
            dsts = {r.dst for r in conns}
            ports = {r.dst_port for r in conns}
            port_counts: dict[int, int] = defaultdict(int)
            for r in conns:
                port_counts[r.dst_port] += 1
            base = {"new_connections": len(conns), "distinct_destinations": len(dsts), "distinct_ports": len(ports),
                    "top_ports": _top_ports(port_counts)}
            if len(dsts) >= config.ABUSE_SCAN_DISTINCT_DSTS:
                out.append(finding(
                    "outbound_host_scan", "high",
                    f"An app opened connections to {len(dsts)} distinct internet hosts in {window_minutes} minutes "
                    "(host scan pattern).", conns, base))
            if len(ports) >= config.ABUSE_SCAN_DISTINCT_PORTS and len(dsts) <= config.ABUSE_SCAN_PORT_MAX_HOSTS:
                out.append(finding(
                    "outbound_port_scan", "high",
                    f"An app opened connections to {len(ports)} distinct ports on {len(dsts)} internet hosts in "
                    f"{window_minutes} minutes (port scan pattern).", conns, base))
            brute = {}
            for p in config.ABUSE_BRUTE_PORTS:
                hosts = {r.dst for r in conns if r.dst_port == p}
                if len(hosts) >= config.ABUSE_BRUTE_DISTINCT_DSTS:
                    brute[p] = hosts
            if brute:
                used = [r for r in conns if r.dst_port in brute]
                worst = max(len(h) for h in brute.values())
                out.append(finding(
                    "outbound_brute_force", "medium",
                    f"An app opened connections to up to {worst} distinct internet hosts on login ports "
                    f"{', '.join(str(p) for p in sorted(brute))} in {window_minutes} minutes (brute-force fan-out).",
                    used, {**base, "brute_ports": sorted(brute), "brute_max_destinations": worst}))
        if len(dropped) >= config.ABUSE_DROPPED_MIN:
            pc: dict[int, int] = defaultdict(int)
            for r in dropped:
                pc[r.dst_port] += 1
            out.append(finding(
                "outbound_blocked_ports", "low",
                f"An app repeatedly tried blocked outbound ports ({len(dropped)} dropped connections in "
                f"{window_minutes} minutes).", dropped, {"dropped": len(dropped), "top_ports": _top_ports(pc)}))
    return out


def run(db: Session, source: FlowSource, now: Optional[datetime] = None) -> int:
    """Evaluate one window. Returns the number of alerts opened or merged; 0 when disabled or the relay is down."""
    global _relay_down
    if not config.ABUSE_FLOWS_ENABLED:
        return 0
    now = now or _now()
    since = now - timedelta(minutes=config.ABUSE_FLOWS_WINDOW_MINUTES)
    try:
        flows = source.recent_flows(since, config.ABUSE_FLOWS_MAX_FLOWS)
    except FlowSourceError as e:
        if not _relay_down:
            log.warning("abuse flows: relay unavailable, skipping until it recovers: %s", e)
        _relay_down = True
        return 0
    if _relay_down:
        log.info("abuse flows: relay reachable again")
        _relay_down = False
    changed = 0
    try:
        for f in evaluate(flows, config.ABUSE_FLOWS_WINDOW_MINUTES):
            if upsert(db, f) is not None:
                changed += 1
        db.commit()
    except Exception:
        db.rollback()
        log.exception("abuse flows: evaluating failed")
        return 0
    return changed
