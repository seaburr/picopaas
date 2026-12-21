"""Admin page /admin/telemetry: requests, error rate, slowest routes, error groups, events, daily active users."""
from __future__ import annotations

import json
from datetime import datetime, timezone

from fastapi import APIRouter, HTTPException, Request
from sqlalchemy import select

from . import config as C
from . import db as D
from .auth import endpoint, require_role
from .pages import Safe, bar_chart, table, tag

require_admin = require_role("admin")
_EDGE_TEXT = [f"<= {e} ms" for e in C.TEL_LATENCY_EDGES_MS] + [f"> {C.TEL_LATENCY_EDGES_MS[-1]} ms"]


def stamp(ts: int) -> str:
    return datetime.fromtimestamp(int(ts), timezone.utc).strftime("%Y-%m-%d %H:%M UTC")


def p95_text(hist: list[int]) -> str:
    total = sum(hist)
    if not total:
        return ""
    seen = 0
    for i, c in enumerate(hist):
        seen += c
        if seen >= 0.95 * total:
            return _EDGE_TEXT[i]
    return _EDGE_TEXT[-1]


def build_router(fd) -> APIRouter:
    r = APIRouter(prefix="/admin")

    def overview(request: Request):
        require_admin(request)
        if not fd.telemetry.enabled:
            raise HTTPException(status_code=404)
        fd.telemetry.flush(everything=True)  # the page shows the minute in progress too
        now = fd.now()
        hour0 = now // 3600 * 3600
        T = D.tel_requests
        with fd.db.engine.connect() as conn:
            rows = list(conn.execute(select(T).where(T.c.bucket >= now - C.TEL_REQUESTS_RETENTION_S)))
            errs = list(conn.execute(select(D.tel_errors).order_by(D.tel_errors.c.last_seen.desc()).limit(50)))
            days = list(conn.execute(select(D.tel_event_days).where(
                D.tel_event_days.c.day >= (now - C.TEL_EVENT_DAYS_RETENTION_S) // 86400)))
            dau = list(conn.execute(select(D.tel_dau.c.day, D.tel_dau.c.user_id)))

        def agg(rs):
            n = sum(x.n for x in rs)
            e5 = sum(x.s5 for x in rs)
            return n, sum(x.s4 for x in rs), e5, (f"{100 * e5 / n:.2f} %" if n else "n/a")

        last24 = [x for x in rows if x.bucket >= now - 86400]
        summary = table(["Window", "Requests", "4xx", "5xx (errors)", "Error rate"],
                        [[name, *agg(rs)] for name, rs in (("Last 24 hours", last24), ("Last 7 days", rows))])

        hours = [hour0 - i * 3600 for i in range(23, -1, -1)]
        by_hour = {h: [0, 0] for h in hours}
        for x in last24:
            h = x.bucket // 3600 * 3600
            if h in by_hour:
                by_hour[h][0] += x.n
                by_hour[h][1] += x.s5
        hour_chart = bar_chart("Requests per hour, last 24 hours (red: errors)",
                               [(datetime.fromtimestamp(h, timezone.utc).strftime("%H:00"), by_hour[h][0]) for h in hours],
                               [by_hour[h][1] for h in hours])
        day0 = now // 86400
        d7 = [day0 - i for i in range(6, -1, -1)]
        by_day = {d: [0, 0] for d in d7}
        for x in rows:
            d = x.bucket // 86400
            if d in by_day:
                by_day[d][0] += x.n
                by_day[d][1] += x.s5
        day_chart = bar_chart("Requests per day, last 7 days (red: errors)",
                              [(stamp(d * 86400)[:10], by_day[d][0]) for d in d7], [by_day[d][1] for d in d7])

        per_route: dict[str, list[int]] = {}
        for x in rows:
            acc = per_route.setdefault(x.route, [0, 0])
            acc[0] += x.n
            acc[1] += x.ms_sum
        hist: dict[str, list[int]] = {}
        for x in rows:
            h = hist.setdefault(x.route, [0] * (len(C.TEL_LATENCY_EDGES_MS) + 1))
            for i in range(len(h)):
                h[i] += getattr(x, f"l{i}")
        slow = sorted(((k, v[0], v[1] / v[0]) for k, v in per_route.items() if v[0]), key=lambda t: t[2], reverse=True)[:10]
        slowest = table(["Route", "Requests", "Mean ms", "95% under"],
                        [[k, n, f"{mean:.0f}", p95_text(hist[k])] for k, n, mean in slow])

        groups = [[tag("details", tag("summary", g.etype), tag("pre", "\n".join(
            f"{f[0]}:{f[1]} in {f[2]}" for f in json.loads(g.frames)))), g.route, g.n, stamp(g.first_seen), stamp(g.last_seen)]
            for g in errs]
        error_table = table(["Error type (frames inside)", "Route", "Count", "First seen", "Last seen"], groups)

        ev_total: dict[str, list[int]] = {}
        per_day_total = {d: 0 for d in [day0 - i for i in range(C.TEL_CHART_DAYS - 1, -1, -1)]}
        for x in days:
            acc = ev_total.setdefault(x.name, [0, 0, 0])
            acc[2] += x.n
            if x.day >= day0 - 6:
                acc[1] += x.n
            if x.day == day0:
                acc[0] += x.n
            if x.day in per_day_total:
                per_day_total[x.day] += x.n
        events = table(["Event", "Today", "7 days", "90 days"],
                       [[k, *v] for k, v in sorted(ev_total.items(), key=lambda kv: -kv[1][2])[:50]])
        event_chart = bar_chart(f"Events per day, last {C.TEL_CHART_DAYS} days",
                                [(stamp(d * 86400)[:10], c) for d, c in per_day_total.items()])
        per_dau = {d: 0 for d in per_day_total}
        for d, _uid in dau:
            if d in per_dau:
                per_dau[d] += 1
        dau_chart = bar_chart(f"Daily active signed-in users, last {C.TEL_CHART_DAYS} days",
                              [(stamp(d * 86400)[:10], c) for d, c in per_dau.items()])

        body = tag("div",
                   summary, hour_chart, day_chart,
                   tag("h2", "Slowest routes (7 days)"), slowest,
                   tag("h2", "Errors"), error_table,
                   tag("p", "Errors keep the type and the code frames only, never the message, request data or variables. "
                            "Grouped by type, route and frames.", class_="fd-muted"),
                   tag("h2", "Events"), events, event_chart,
                   tag("h2", "Daily active users"), dau_chart,
                   tag("p", "Counts accounts that were signed in on a request, by account id only. "
                            f"Requests: minute rows for a few hours, then hourly rows, kept 7 days. Raw events 7 days, "
                            f"event counts 90, active users {C.TEL_DAU_RETENTION_S // 86400}. All tables have size limits; "
                            "the oldest rows go first.", class_="fd-muted"))
        return fd.page("Telemetry", body if isinstance(body, Safe) else tag("div", body), nav=fd.portal_nav(), no_referrer=True)

    r.add_api_route("/telemetry", endpoint(overview), methods=["GET"], include_in_schema=False)
    return r
