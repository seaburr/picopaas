"""GET /apps/{id}/wiring: one read-only aggregate for the App health page's wiring diagram.

Everything comes from rows the platform already keeps (cached DB/bucket/volume sizes, backup config, metric samples,
events): no cluster, database-server or object-store call on the request path.

References: the data model has no first-class app-to-app link (`${{ ref }}` values only point at the app's own database,
bucket and URL). A `references` edge is therefore derived: a non-secret env var whose value contains another app's
hostname (`<hostname>.<APP_DOMAIN>`, or the platform host). Only apps the caller can see become nodes; others are omitted.
"""
import re
from datetime import datetime
from typing import Any, Dict, List, Literal, Optional

from fastapi import APIRouter, Depends
from pydantic import BaseModel, Field
from sqlalchemy import or_
from sqlalchemy.orm import Session, selectinload

from app import backups, config, crypto, models, projects, resources
from app.config import APP_DOMAIN
from app.db import get_db
from app.dependencies import get_active_user
from app.routers.apps import _volume_usage
from app.routers.app_ops import _get_app_or_404

router = APIRouter(prefix="/apps", tags=["wiring"])

_HOST_RE = re.compile(r"([a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?)\." + re.escape(APP_DOMAIN).lower(), re.I)
MAX_REFERENCE_LABELS = 200  # hostnames looked up per request, whatever the env holds
RESTART_KINDS = ("oom", "crashed", "evicted", "disk")
HEALTH = {"running": "healthy", "error": "unhealthy", "suspended": "suspended"}


class WiringApp(BaseModel):
    id: int
    name: str
    status: str
    health: Literal["healthy", "unhealthy", "suspended", "starting"]
    image: str
    url: str
    replicas: int
    cpu_m_limit: int  # per pod
    memory_mb_limit: int  # per pod
    last_deploy_at: Optional[datetime] = None  # when the app last reached running on a new image (null if it never has)
    latest_cpu_m: Optional[int] = None  # newest sample, summed over pods (null with no samples yet)
    latest_memory_mb: Optional[int] = None
    series: List[Dict[str, Any]] = []  # oldest first: {ts, cpu_m, memory_mb, pods}
    restarts: int = 0  # restart events kept for the app (disk, OOM, crash, eviction)


class WiringLink(BaseModel):
    page: Literal["settings", "health", "backups"]
    anchor: Optional[str] = None
    app_id: int


class WiringNode(BaseModel):
    id: str  # db | bucket | volume | backups | domain:<host> | app:<id>
    kind: Literal["db", "bucket", "volume", "backups", "domain", "app"]
    label: str
    status: str
    detail: Dict[str, Any] = {}
    link: WiringLink


class WiringEdge(BaseModel):
    # The app itself is `app:<its id>` in edges (it is described by `app`, not listed in `nodes`).
    from_: str = Field(serialization_alias="from")
    to: str
    kind: Literal["uses", "backs_up", "routes", "references"]
    label: str = ""


class WiringOut(BaseModel):
    app: WiringApp
    nodes: List[WiringNode]
    edges: List[WiringEdge]


def _usage_detail(size: int, limit: int, over: bool) -> dict:
    return {"used_bytes": size, "cap_bytes": limit, "over_quota": over}


def _referenced_apps(db: Session, user: models.User, app: models.App) -> list[tuple[models.App, str]]:
    """(visible other app, env var key) pairs found in this app's non-secret env values."""
    labels: dict[str, str] = {}
    for ev in app.env_vars:
        if ev.is_secret:
            continue
        plain = crypto.try_decrypt(ev.value_encrypted)
        for m in _HOST_RE.finditer(plain or ""):
            if len(labels) < MAX_REFERENCE_LABELS:
                labels.setdefault(m.group(1).lower(), ev.key)
    if not labels:
        return []
    q = db.query(models.App).filter(
        models.App.deleted_at.is_(None), models.App.id != app.id,
        or_(models.App.hostname.in_(labels), models.App.platform_subdomain.in_(labels)))
    if not user.is_platform_admin:
        q = q.filter(projects.member_app_filter(db, user))
    out = []
    for other in q.order_by(models.App.id).all():
        key = labels.get(other.hostname) or labels.get(other.platform_subdomain or "")
        out.append((other, key or ""))
    return out


@router.get("/{app_id}/wiring", response_model=WiringOut)
def app_wiring(app_id: int, db: Session = Depends(get_db), user: models.User = Depends(get_active_user)):
    """The app, what it is wired to and how it is doing, for the diagram. Read-only; any project member (or an admin)."""
    app = _get_app_or_404(db, app_id, user)
    app = (db.query(models.App).options(
        selectinload(models.App.env_vars), selectinload(models.App.database), selectinload(models.App.storage),
        selectinload(models.App.events), selectinload(models.App.image_history)).filter(models.App.id == app.id).one())
    eff = resources.effective(app, db)
    me = f"app:{app.id}"
    nodes: list[WiringNode] = []
    edges: list[WiringEdge] = []

    def edge(frm: str, to: str, kind: str, label: str = "") -> None:
        edges.append(WiringEdge(from_=frm, to=to, kind=kind, label=label))

    if app.database is not None:
        d = app.database
        limit = resources.db_quota_bytes(app)
        engine = "postgres" if app.db_engine == "pg" else "mysql"
        nodes.append(WiringNode(id="db", kind="db", label="Database", status="over_quota" if d.over_quota else "ok",
                                detail={"engine": engine, **_usage_detail(d.size_bytes, limit, d.over_quota)},
                                link=WiringLink(page="settings", anchor="database", app_id=app.id)))
        edge(me, "db", "uses", engine)
    if app.storage is not None:
        s = app.storage
        limit = resources.storage_quota_bytes(app)
        nodes.append(WiringNode(id="bucket", kind="bucket", label="Object storage", status="over_quota" if s.over_quota else "ok",
                                detail=_usage_detail(s.size_bytes, limit, s.over_quota),
                                link=WiringLink(page="settings", anchor="storage", app_id=app.id)))
        edge(me, "bucket", "uses")
    if app.volume_size_gi:
        vu = _volume_usage(app)
        nodes.append(WiringNode(
            id="volume", kind="volume", label="Volume", status=("over_quota" if vu and vu.over_quota else (app.volume_phase or "pending")),
            detail={"size_gi": app.volume_size_gi, "mount_path": app.volume_mount_path or config.VOLUME_DEFAULT_MOUNT_PATH,
                    "phase": app.volume_phase, "used_bytes": vu.size_bytes if vu else None,
                    "cap_bytes": app.volume_size_gi * 1024**3},
            link=WiringLink(page="settings", anchor="volume", app_id=app.id)))
        edge(me, "volume", "uses", f"{app.volume_size_gi} GiB")

    kinds = backups.eligible_kinds(app)
    if backups.enabled() and kinds:
        cfg = db.get(models.AppBackupConfig, app.id)
        locked = bool(cfg and cfg.admin_disabled)
        on = (cfg.enabled if cfg is not None else (backups.default_enabled(app, db) and backups.enabled())) and not locked
        per_kind = {}
        for kind in kinds:
            p = backups.prefix(kind)
            per_kind[kind] = {"last_backup_at": getattr(cfg, f"{p}_last_backup_at", None),
                              "last_status": getattr(cfg, f"{p}_last_status", None)}
        nodes.append(WiringNode(
            id="backups", kind="backups", label="Backups", status=backups.app_state(cfg) if cfg is not None else ("pending" if on else "disabled"),
            detail={"enabled": on, "admin_disabled": locked, "schedule": cfg.schedule if cfg else "daily",
                    "next_backup_at": cfg.next_backup_at if cfg else None, "last_success_at": cfg.last_success_at if cfg else None,
                    "kinds": per_kind, "used_bytes": backups.repo_bytes(cfg), "cap_bytes": backups.app_cap_bytes(db, cfg)},
            link=WiringLink(page="backups", anchor=None, app_id=app.id)))
        for target, kind in (("db", "db"), ("bucket", "bucket"), ("volume", "volume")):
            if kind in kinds:
                edge("backups", target, "backs_up")

    default_host = f"{app.hostname}.{APP_DOMAIN}"
    hosts = [(default_host, "ok", {"default": True, "url": f"https://{default_host}"})]
    if app.platform_subdomain:
        h = f"{app.platform_subdomain}.{APP_DOMAIN}"
        hosts.append((h, "ok", {"platform": True, "url": f"https://{h}"}))
    if app.custom_domain:
        hosts.append((app.custom_domain, app.custom_domain_status or "pending",
                      {"custom": True, "url": f"https://{app.custom_domain}", "verified_at": app.custom_domain_verified_at,
                       "error": app.custom_domain_error}))
    for host, status, detail in hosts:
        nodes.append(WiringNode(id=f"domain:{host}", kind="domain", label=host, status=status, detail=detail,
                                link=WiringLink(page="settings", anchor="domains", app_id=app.id)))
        edge(f"domain:{host}", me, "routes")

    for other, key in _referenced_apps(db, user, app):
        nodes.append(WiringNode(id=f"app:{other.id}", kind="app", label=other.name, status=other.status,
                                detail={"url": f"https://{other.hostname}.{APP_DOMAIN}"},
                                link=WiringLink(page="health", anchor=None, app_id=other.id)))
        edge(me, f"app:{other.id}", "references", key)

    rows = (db.query(models.AppMetricSample).filter(models.AppMetricSample.app_id == app.id)
            .order_by(models.AppMetricSample.id.desc()).limit(config.WIRING_SERIES_POINTS).all())
    series = [{"ts": r.ts, "cpu_m": r.cpu_m, "memory_mb": r.mem_mi, "pods": max(1, r.pods or 1)} for r in reversed(rows)]
    return WiringOut(
        app=WiringApp(
            id=app.id, name=app.name, status=app.status, health=HEALTH.get(app.status, "starting"), image=app.image,
            url=f"https://{app.platform_subdomain + '.' + APP_DOMAIN if app.platform_subdomain else default_host}",
            replicas=max(1, app.replicas or 1), cpu_m_limit=eff["cpu_limit_m"], memory_mb_limit=eff["mem_limit_mi"],
            last_deploy_at=app.image_history[0].created_at if app.image_history else None,
            latest_cpu_m=rows[0].cpu_m if rows else None, latest_memory_mb=rows[0].mem_mi if rows else None, series=series,
            restarts=sum(1 for e in app.events if e.kind in RESTART_KINDS)),
        nodes=nodes, edges=edges)
