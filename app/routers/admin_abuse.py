"""Admin > Abuse: one view over the abuse alerts (app/abuse_signals.py, app/abuse_flows.py). Web login only.

Reads group the existing `SecurityAlert` rows (subject_type "app") per app; nothing here detects or acts on its own.
Suspending an app or its owner uses the existing /admin/apps and /admin/users endpoints. Evidence is counts and ids only
(no third-party IPs), the same as in the alert rows."""
from __future__ import annotations

from collections import defaultdict
from datetime import datetime, timedelta
from typing import Any, Literal

from fastapi import APIRouter, Depends, HTTPException, Query
from sqlalchemy import distinct, func, select
from sqlalchemy.orm import Session

from app import abuse_flows, audit, config, models, resources, security_alerts
from app.abuse_signals import denylisted_tool
from app.db import get_db
from app.dependencies import require_admin_action, require_admin_session, require_platform_admin

router = APIRouter(prefix="/admin/abuse", tags=["admin"], dependencies=[Depends(require_platform_admin)])

ABUSE_KINDS = ("image_denylist", "cpu_pinned", "proxy_traffic", "high_throughput",
               "outbound_host_scan", "outbound_port_scan", "outbound_brute_force", "outbound_blocked_ports")
_SEV_RANK = {"high": 3, "medium": 2, "low": 1}
ROWS_MAX = 200            # flagged apps one list returns
ALERTS_PER_APP_MAX = 50   # alerts one app's detail returns
SERIES_MAX = 1500         # points per series in the detail
CPU_WINDOW_H = 3
TRAFFIC_WINDOW_H = 24


def _alert_out(a: models.SecurityAlert) -> dict[str, Any]:
    return {"id": a.id, "kind": a.kind, "severity": a.severity, "message": a.message, "evidence": a.evidence or {},
            "first_seen": a.first_seen, "last_seen": a.last_seen, "count": a.count,
            "acknowledged_at": a.acknowledged_at, "acknowledged_by": a.acknowledged_by}


def _abuse_alerts(status: str):
    q = select(models.SecurityAlert).where(models.SecurityAlert.subject_type == "app",
                                           models.SecurityAlert.kind.in_(ABUSE_KINDS))
    if status == "open":
        q = q.where(models.SecurityAlert.acknowledged_at.is_(None))
    return q


@router.get("/summary", dependencies=[Depends(require_admin_session)])
def summary(db: Session = Depends(get_db)):
    now = security_alerts._now()
    open_ = (models.SecurityAlert.subject_type == "app", models.SecurityAlert.kind.in_(ABUSE_KINDS),
             models.SecurityAlert.acknowledged_at.is_(None))
    by_kind: dict[str, dict[str, int]] = {k: {"high": 0, "medium": 0, "low": 0, "total": 0} for k in ABUSE_KINDS}
    for kind, sev, n in db.execute(select(models.SecurityAlert.kind, models.SecurityAlert.severity, func.count())
                                   .where(*open_).group_by(models.SecurityAlert.kind, models.SecurityAlert.severity)):
        row = by_kind[kind]
        row[sev] = row.get(sev, 0) + n
        row["total"] += n
    by_sev = {s: sum(r.get(s, 0) for r in by_kind.values()) for s in _SEV_RANK}

    def flagged(hours: int) -> int:
        return db.scalar(select(func.count(distinct(models.SecurityAlert.subject_id))).where(
            models.SecurityAlert.subject_type == "app", models.SecurityAlert.kind.in_(ABUSE_KINDS),
            models.SecurityAlert.last_seen >= now - timedelta(hours=hours))) or 0

    return {"open": sum(r["total"] for r in by_kind.values()), "by_kind": by_kind, "by_severity": by_sev,
            "apps_flagged_24h": flagged(24), "apps_flagged_7d": flagged(24 * 7),
            "flow_stream": abuse_flows.status()}  # this replica only: just the leader streams


@router.get("/apps", dependencies=[Depends(require_admin_session)])
def flagged_apps(status: Literal["open", "all"] = Query("open"), db: Session = Depends(get_db)):
    """One row per flagged app. Three queries however many apps: the alerts, then the apps with owner and project."""
    alerts = db.scalars(_abuse_alerts(status).order_by(models.SecurityAlert.last_seen.desc(), models.SecurityAlert.id.desc())
                        .limit(config.SECURITY_ALERT_LIST_MAX * 5)).all()
    by_app: dict[int, list[models.SecurityAlert]] = defaultdict(list)
    for a in alerts:
        try:
            by_app[int(a.subject_id)].append(a)
        except (TypeError, ValueError):
            continue
    if not by_app:
        return []
    rows = db.execute(
        select(models.App, models.User, models.Project.name)
        .join(models.User, models.User.id == models.App.owner_id)
        .outerjoin(models.Project, models.Project.id == models.App.project_id)
        .where(models.App.id.in_(list(by_app)))).all()  # deleted apps stay listed: the summary counts their alerts
    out = []
    for app_, owner, project_name in rows:
        al = by_app[app_.id]
        open_al = [a for a in al if a.acknowledged_at is None]
        kinds: dict[str, str] = {}
        for a in open_al:
            if _SEV_RANK[a.severity] > _SEV_RANK.get(kinds.get(a.kind, ""), 0):
                kinds[a.kind] = a.severity
        out.append({
            "app_id": app_.id, "name": app_.name, "hostname": f"{app_.hostname}.{config.APP_DOMAIN}", "image": app_.image,
            "owner_id": owner.id, "owner_email": owner.email, "owner_status": owner.status,
            "project_id": app_.project_id, "project": project_name, "status": app_.status,
            "deleted": app_.deleted_at is not None,
            "open_kinds": [{"kind": k, "severity": s} for k, s in sorted(kinds.items(), key=lambda kv: -_SEV_RANK[kv[1]])],
            "max_severity": max((a.severity for a in open_al), key=_SEV_RANK.get, default=None),
            "open_alerts": len(open_al), "first_seen": min(a.first_seen for a in al), "last_seen": max(a.last_seen for a in al),
            "alerts": [_alert_out(a) for a in al[:10]],
        })
    out.sort(key=lambda r: r["last_seen"], reverse=True)
    return out[:ROWS_MAX]


def _traffic_series(samples: list[tuple[datetime, int, int]]) -> list[dict[str, Any]]:
    """Per-interval rx/tx deltas from cumulative counters; an interval where a counter went backwards (pod restart) is skipped."""
    out = []
    for (_, r0, t0), (ts, r1, t1) in zip(samples, samples[1:]):
        if r1 < r0 or t1 < t0:
            continue
        out.append({"ts": ts, "rx_bytes": r1 - r0, "tx_bytes": t1 - t0})
    return out


@router.get("/apps/{app_id}", dependencies=[Depends(require_admin_session)])
def app_detail(app_id: int, db: Session = Depends(get_db)):
    row = db.execute(
        select(models.App, models.User, models.Project.name)
        .join(models.User, models.User.id == models.App.owner_id)
        .outerjoin(models.Project, models.Project.id == models.App.project_id)
        .where(models.App.id == app_id)).first()  # read-only for a deleted app
    if row is None:
        raise HTTPException(status_code=404, detail="App not found.")
    app_, owner, project_name = row
    now = security_alerts._now()
    alerts = db.scalars(_abuse_alerts("all").where(models.SecurityAlert.subject_id == str(app_id))
                        .order_by(models.SecurityAlert.last_seen.desc(), models.SecurityAlert.id.desc())
                        .limit(ALERTS_PER_APP_MAX)).all()
    deleted = app_.deleted_at is not None
    cpu_limit = resources.effective(app_, db)["cpu_limit_m"]
    cpu = [] if deleted else [{"ts": ts, "cpu_m": c, "pods": p, "limit_m": cpu_limit * max(p, 1)} for ts, c, p in db.execute(
        select(models.AppMetricSample.ts, models.AppMetricSample.cpu_m, models.AppMetricSample.pods)
        .where(models.AppMetricSample.app_id == app_id, models.AppMetricSample.ts >= now - timedelta(hours=CPU_WINDOW_H))
        .order_by(models.AppMetricSample.ts).limit(SERIES_MAX))]
    traffic = [] if deleted else _traffic_series([tuple(r) for r in db.execute(
        select(models.AppTrafficSample.ts, models.AppTrafficSample.rx_bytes, models.AppTrafficSample.tx_bytes)
        .where(models.AppTrafficSample.app_id == app_id,
               models.AppTrafficSample.ts >= now - timedelta(hours=TRAFFIC_WINDOW_H))
        .order_by(models.AppTrafficSample.ts).limit(SERIES_MAX))])
    return {
        "app_id": app_.id, "name": app_.name, "hostname": f"{app_.hostname}.{config.APP_DOMAIN}", "image": app_.image,
        "denylist_match": denylisted_tool(app_.image), "status": app_.status, "deleted": deleted, "suspended_via": app_.suspended_via,
        "suspended_reason": app_.suspended_reason,
        "owner_id": owner.id, "owner_email": owner.email, "owner_status": owner.status, "owner_is_admin": owner.role == "platform_admin",
        "project_id": app_.project_id, "project": project_name,
        "alerts": [_alert_out(a) for a in alerts],
        "cpu_limit_m": cpu_limit, "cpu_window_hours": CPU_WINDOW_H, "cpu": cpu,
        "traffic_sampling_enabled": config.ABUSE_TRAFFIC_ENABLED, "traffic_window_hours": TRAFFIC_WINDOW_H,
        "traffic": traffic,
    }


@router.post("/apps/{app_id}/acknowledge-all")
def acknowledge_all(app_id: int, db: Session = Depends(get_db), admin: models.User = Depends(require_admin_action)):
    """Acknowledge every open abuse alert of one app. Audited once with the count. Acknowledging changes nothing else."""
    target = db.get(models.App, app_id)
    if target is None:
        raise HTTPException(status_code=404, detail="App not found.")
    open_ = db.scalars(_abuse_alerts("open").where(models.SecurityAlert.subject_id == str(app_id))
                       .limit(ALERTS_PER_APP_MAX)).all()
    for a in open_:
        security_alerts.acknowledge(db, a, admin)
    audit.record(db, admin, "abuse.acknowledge_all", "app", app_id, f"alerts={len(open_)}")
    return {"acknowledged": len(open_)}
