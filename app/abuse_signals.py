"""Abuse signals for platform admins: proxy/VPN/Tor images, proxy-like traffic, CPU pinned at the limit (mining).

ADMIN ALERTS ONLY. Nothing here suspends, stops or touches an app. Each rule returns `security_alerts.Finding`s that
`security_alerts.run` upserts (same merge/acknowledge behaviour as the identity rules). Evidence holds counts, ids and
windows, never content, third-party IPs or emails. Thresholds: app/config.py (ABUSE_*).

Rules: image_denylist (medium), proxy_traffic (medium), high_throughput (low), cpu_pinned (medium).
Not implemented: a "rx and tx both large but few requests" rule (no cheap per-app request counts), and a scheduled-job
timeout rule. Jobs run the app's own image (image rule) and the app's per-pod CPU limit, and cpu_pinned looks at the
busiest single pod per sample, so a miner running as a long job or cron pod beside an idle web pod is covered (a one-off
pod that lives under the window cannot trip a multi-hour rule, by design).
"""
from __future__ import annotations

import json
import logging
import re
from collections import defaultdict
from datetime import datetime, timedelta
from typing import Optional

from sqlalchemy import delete, select
from sqlalchemy.orm import Session

from app import config, models, resources
from app.image_check import image_repo
from app.providers.base import KubeProvider
from app.security_alerts import Finding

log = logging.getLogger(__name__)

GIB = 1024 ** 3

# Token sequences (split on - _ .) that must appear contiguously in ONE repository path segment. Whole tokens, never
# substrings: "monitor", "editor", "vector" and "vectorize" do not contain the token `tor`.
_DENY = {
    "xray": ("xray",), "v2ray": ("v2ray",), "v2fly": ("v2fly",), "sing-box": ("sing", "box"),
    "shadowsocks": ("shadowsocks",), "ss-server": ("ss", "server"), "trojan-go": ("trojan", "go"),
    "gost": ("gost",), "hysteria": ("hysteria",), "hysteria2": ("hysteria2",), "brook": ("brook",),
    "3proxy": ("3proxy",), "squid": ("squid",), "tinyproxy": ("tinyproxy",), "wireguard": ("wireguard",),
    "wg-easy": ("wg", "easy"), "openvpn": ("openvpn",),
    "tor-relay": ("tor", "relay"), "tor-exit": ("tor", "exit"),
    "torproxy": ("torproxy",), "tor-proxy": ("tor", "proxy"),
}
_SPLIT = re.compile(r"[-_.]+")


def _has_seq(tokens: list[str], seq: tuple[str, ...]) -> bool:
    n = len(seq)
    return any(tuple(tokens[i:i + n]) == seq for i in range(len(tokens) - n + 1))


def denylisted_tool(image: str) -> Optional[str]:
    """The proxy/anonymizer tool an image repository names, or None. The registry host and the tag are ignored."""
    segs = [s for s in image_repo((image or "").lower()).split("/") if s]
    if len(segs) > 1 and ("." in segs[0] or ":" in segs[0] or segs[0] == "localhost"):
        segs = segs[1:]  # registry host
    for seg in segs:
        if seg == "tor":  # Tor itself: exactly `tor` (or a path ending in /tor), never a substring or a bare token
            return "tor"
        tokens = [t for t in _SPLIT.split(seg) if t]
        for name, seq in _DENY.items():
            if _has_seq(tokens, seq):
                return name
    return None


def rule_image_denylist(db: Session, now: datetime) -> list[Finding]:
    out = []
    for app_id, image, created in db.execute(
            select(models.App.id, models.App.image, models.App.created_at).where(models.App.deleted_at.is_(None))):
        tool = denylisted_tool(image)
        if tool:
            out.append(Finding(
                "image_denylist", "medium", f"image_denylist:app:{app_id}:{tool}",
                f"App image matches the proxy/anonymizer list ({tool}).",
                created, created, "app", str(app_id), {"match": tool}))
    return out


def purge_deleted_app_samples(db: Session) -> int:
    """Delete metric and traffic samples of soft-deleted apps (the FK cascade only fires on a hard delete)."""
    gone = select(models.App.id).where(models.App.deleted_at.is_not(None))
    n = 0
    for model in (models.AppMetricSample, models.AppTrafficSample):
        n += db.execute(delete(model).where(model.app_id.in_(gone))).rowcount or 0
    db.commit()
    return n


def deleted_app_ids(db: Session, ids) -> set[int]:
    """Subset of `ids` that are soft-deleted apps."""
    ids = list(ids)
    if not ids:
        return set()
    return set(db.scalars(select(models.App.id).where(models.App.id.in_(ids), models.App.deleted_at.is_not(None))))


# Traffic ---------------------------------------------------------------------------------------------------------
def sample_traffic(db: Session, kube: KubeProvider, now: datetime) -> int:
    """Store one cumulative rx/tx row per live app from the kubelet counters, then prune old rows. A failed read (any
    node unreachable) stores nothing, so a partial sum never produces a fake delta. Returns rows inserted."""
    totals = kube.pod_network_totals()
    live = {app_id for (app_id,) in db.execute(select(models.App.id).where(
        models.App.deleted_at.is_(None), models.App.status.notin_(("suspended", "sleeping"))))}
    n = 0
    for ns, (rx, tx) in totals.items():
        try:
            app_id = int(ns.removeprefix("app-"))
        except ValueError:
            continue
        if app_id in live:
            db.add(models.AppTrafficSample(app_id=app_id, ts=now, rx_bytes=int(rx), tx_bytes=int(tx)))
            n += 1
    db.execute(delete(models.AppTrafficSample).where(
        models.AppTrafficSample.ts < now - timedelta(hours=config.ABUSE_TRAFFIC_RETENTION_H)))
    db.commit()
    return n


def window_deltas(samples: list[tuple[datetime, int, int]]) -> tuple[int, int, Optional[datetime]]:
    """(rx, tx, ts of the newest interval that moved bytes) from time-ordered cumulative samples. A negative delta means
    a pod restarted and its counter reset: that interval is dropped, not counted."""
    rx = tx = 0
    last = None
    for (_, r0, t0), (ts, r1, t1) in zip(samples, samples[1:]):
        dr, dt = r1 - r0, t1 - t0
        if dr < 0 or dt < 0:
            continue
        rx += dr
        tx += dt
        if dr or dt:
            last = ts
    return rx, tx, last


def rules_traffic(db: Session, now: datetime) -> list[Finding]:
    window = timedelta(hours=config.ABUSE_PROXY_WINDOW_H)
    by: dict[int, list] = defaultdict(list)
    for app_id, ts, rx, tx in db.execute(
            select(models.AppTrafficSample.app_id, models.AppTrafficSample.ts, models.AppTrafficSample.rx_bytes,
                   models.AppTrafficSample.tx_bytes)
            .join(models.App, models.App.id == models.AppTrafficSample.app_id)
            .where(models.AppTrafficSample.ts >= now - window, models.App.deleted_at.is_(None))
            .order_by(models.AppTrafficSample.app_id, models.AppTrafficSample.ts)):
        by[app_id].append((ts, rx, tx))
    out = []
    hours = config.ABUSE_PROXY_WINDOW_H
    for app_id, samples in by.items():
        rx, tx, last = window_deltas(samples)
        if last is None:
            continue
        ev = {"window_hours": hours, "rx_mib": rx // 2 ** 20, "tx_mib": tx // 2 ** 20}
        if tx >= config.ABUSE_PROXY_MIN_TX_GIB * GIB and tx >= config.ABUSE_PROXY_RATIO * max(rx, 1):
            out.append(Finding(
                "proxy_traffic", "medium", f"proxy_traffic:app:{app_id}",
                f"Outbound traffic is at least {config.ABUSE_PROXY_RATIO:g}x inbound over {hours} hours "
                f"({tx // GIB} GiB out).", samples[0][0], last, "app", str(app_id), ev))
        if rx + tx >= config.ABUSE_HIGH_THROUGHPUT_GIB * GIB:
            out.append(Finding(
                "high_throughput", "low", f"high_throughput:app:{app_id}",
                f"{(rx + tx) // GIB} GiB moved in {hours} hours (in + out).", samples[0][0], last, "app", str(app_id), ev))
    return out


# CPU pinned (mining) ---------------------------------------------------------------------------------------------
def _busiest_pod_cpu(per_pod: Optional[str]) -> Optional[int]:
    """Highest per-pod CPU (millicores) in a sample's `per_pod` JSON, or None when the row has none (old rows)."""
    if not per_pod:
        return None
    try:
        vals = [int(v[0]) for v in json.loads(per_pod).values() if v and v[0] is not None]
    except (ValueError, TypeError, AttributeError, IndexError):
        return None
    return max(vals) if vals else None


def rule_cpu_pinned(db: Session, now: datetime) -> list[Finding]:
    """One bounded query over the metric samples inside the window; only apps with enough, mostly busy samples are
    loaded (one more query) to look up the effective CPU limit.

    A sample is pinned when ANY single pod is at or above ABUSE_CPU_PINNED_FRACTION of the per-pod CPU limit (web, cron
    and job pods all run with the app's limit). The pinned pod may differ between samples: a cron that re-launches the
    miner still counts as continuous, but the busy share must hold across the whole window, so a pod that lives under
    the window only trips the rule when something else is pinned right after it. Old rows without `per_pod` fall back to
    the sum over pods compared with limit x pods (a mean per pod)."""
    hours = config.ABUSE_CPU_PINNED_HOURS
    step = config.METRICS_SAMPLE_SECONDS
    start = now - timedelta(hours=hours)
    by: dict[int, list] = defaultdict(list)
    for app_id, ts, cpu, pods, per_pod in db.execute(
            select(models.AppMetricSample.app_id, models.AppMetricSample.ts, models.AppMetricSample.cpu_m,
                   models.AppMetricSample.pods, models.AppMetricSample.per_pod)
            .join(models.App, models.App.id == models.AppMetricSample.app_id)
            .where(models.AppMetricSample.ts >= start, models.App.deleted_at.is_(None))
            .order_by(models.AppMetricSample.app_id, models.AppMetricSample.ts)):
        busiest = _busiest_pod_cpu(per_pod)
        by[app_id].append((ts, busiest if busiest is not None else cpu / max(pods, 1)))  # (ts, CPU of the pod that counts)
    need = int(hours * 3600 / step * config.ABUSE_CPU_MIN_COVERAGE)
    floor = config.ABUSE_CPU_PINNED_FRACTION * config.OWNER_CPU_MIN_M  # no app can be pinned below this per pod
    edge = start + timedelta(seconds=config.ABUSE_CPU_EDGE_SLACK_SAMPLES * step)
    cand = {a: s for a, s in by.items()
            if len(s) >= need and s[0][0] <= edge and sum(1 for _, c in s if c >= floor) >= len(s) * config.ABUSE_CPU_PINNED_SHARE}
    if not cand:
        return []
    out = []
    for app_ in db.scalars(select(models.App).where(models.App.id.in_(list(cand)), models.App.deleted_at.is_(None))):
        limit = resources.effective(app_, db)["cpu_limit_m"]
        samples = cand[app_.id]
        pinned = sum(1 for _, c in samples if c >= config.ABUSE_CPU_PINNED_FRACTION * limit)
        if pinned >= len(samples) * config.ABUSE_CPU_PINNED_SHARE:
            out.append(Finding(
                "cpu_pinned", "medium", f"cpu_pinned:app:{app_.id}",
                f"A pod was pinned at {int(config.ABUSE_CPU_PINNED_FRACTION * 100)}% or more of its CPU limit for {hours} hours.",
                samples[0][0], samples[-1][0], "app", str(app_.id),
                {"window_hours": hours, "samples": len(samples), "pinned_samples": pinned, "cpu_limit_m": limit}))
    return out


RULES = (rule_image_denylist, rules_traffic, rule_cpu_pinned)
