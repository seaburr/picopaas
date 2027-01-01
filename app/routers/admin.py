import csv
import io
import json
import logging
import secrets
import unicodedata
from datetime import datetime, timedelta, timezone
from typing import List, Literal, Optional

from fastapi import APIRouter, Depends, HTTPException, Query, Request, Response
from fastapi.responses import StreamingResponse
from cryptography import x509
from pydantic import BaseModel, ConfigDict, Field, field_validator
from sqlalchemy import func, or_
from sqlalchemy.exc import IntegrityError
from sqlalchemy.orm import Session, joinedload

from app import audit, backups, config, crypto, db_locking, health, models, naming, platform_backup, platform_settings, projects, quota, ratelimit, resources, schemas, security_alerts, volumes
from app.config import APP_DOMAIN
from app.db import get_db
from app.dependencies import get_db_server_checker, get_kube, require_admin_action, require_admin_session, require_admin_stop, require_platform_admin
from app.providers.db_flavor import DEFAULT_FLAVOR, FLAVOR_NAMES
from app.providers.dbcheck import DbServerCheckError
from app.schemas import ResourcesOut
from app.providers.backup import BackupRunner, BackupRunnerError
from app.routers.apps import get_mysql_admin_factory, get_object_store
from app.routers.auth import set_session_cookie
from app.routers.backups import get_backup_runner
from app.security import hash_password, verify_password

router = APIRouter(prefix="/admin", tags=["admin"], dependencies=[Depends(require_platform_admin)])

log = logging.getLogger(__name__)

WARN_PCT = 80.0


class AdminUserOut(BaseModel):
    id: int
    email: str
    role: str
    app_limit: int
    app_limit_effective: int
    app_count: int
    api_key_count: int = 0  # active (non-revoked) API keys
    status: str
    created_at: datetime
    terms_accepted_at: Optional[datetime] = None
    suspended_reason: Optional[str] = None
    suspended_at: Optional[datetime] = None


class AdminAppOut(BaseModel):
    id: int
    name: str
    hostname: str
    status: str
    owner_id: int
    owner_email: str
    image: str
    created_at: datetime
    resources: Optional[ResourcesOut] = None
    exceeds_platform_caps: Optional[bool] = None  # only set on the PATCH /resources response
    replicas: int = 1
    volume: Optional[schemas.VolumeOut] = None
    want_db: bool = False
    want_storage: bool = False
    db_engine: Optional[str] = None  # null when the app has no database
    platform_host: Optional[str] = None
    custom_domain: Optional[str] = None
    restarts_app: Optional[bool] = None  # only set on the PATCH /resources response
    suspended_via: Optional[str] = None  # user | project | admin, while status == "suspended"
    suspended_reason: Optional[str] = None
    suspended_at: Optional[datetime] = None


class AuditOut(BaseModel):
    model_config = ConfigDict(from_attributes=True)

    id: int
    at: datetime
    actor_email: Optional[str]
    action: str
    target_type: Optional[str]
    target_id: Optional[str]
    detail: Optional[str]


class AdminUserPatch(BaseModel):
    model_config = ConfigDict(extra="forbid")  # unknown fields are rejected, never passed through (PENTEST #12)
    app_limit: int = Field(ge=0)


class DbServerOut(BaseModel):
    id: int
    name: str
    host: str
    port: int
    status: str
    engine: str = "mysql"
    flavor: str = "do-managed"  # read-only here; set on create/update
    max_databases: int
    used: int
    pct: float
    warn: bool


def _validate_ca_pem(v: Optional[str]) -> Optional[str]:
    if v is None or v.strip() == "":
        return None
    try:
        x509.load_pem_x509_certificate(v.encode())
    except Exception:
        raise ValueError("CA certificate must be PEM text starting with -----BEGIN CERTIFICATE-----.")
    return v


class DbServerCreate(BaseModel):
    model_config = ConfigDict(extra="forbid")  # unknown fields are rejected, never passed through (PENTEST #12)
    name: str = Field(min_length=1, max_length=255)
    host: str = Field(min_length=1, max_length=255)
    port: int = Field(default=3306, gt=0, le=65535)
    engine: Literal["mysql", "pg"] = "mysql"
    flavor: Literal[FLAVOR_NAMES] = DEFAULT_FLAVOR
    admin_user: str = Field(min_length=1, max_length=255)
    admin_password: str = Field(min_length=1)
    max_databases: int = Field(gt=0)
    ca_cert: Optional[str] = Field(default=None, max_length=20000)

    _check_ca = field_validator("ca_cert")(_validate_ca_pem)


class DbServerPatch(BaseModel):
    model_config = ConfigDict(extra="forbid")  # unknown fields are rejected, never passed through (PENTEST #12)
    status: Optional[Literal["active", "draining", "full"]] = None
    flavor: Optional[Literal[FLAVOR_NAMES]] = None
    max_databases: Optional[int] = Field(default=None, gt=0)
    ca_cert: Optional[str] = Field(default=None, max_length=20000)  # "" clears it
    admin_password: Optional[str] = Field(default=None, min_length=1)  # write-only; verified before it is stored

    _check_ca = field_validator("ca_cert")(_validate_ca_pem)


def _user_out(db: Session, user: models.User) -> dict:
    count = len(_live_apps(db, user.id))
    key_count = (
        db.query(models.ApiKey)
        .filter(models.ApiKey.user_id == user.id, models.ApiKey.revoked_at.is_(None))
        .count()
    )
    return dict(id=user.id, email=user.email, role=user.role, app_limit=user.app_limit, api_key_count=key_count,
                app_limit_effective=resources.effective_app_limit(user),
                app_count=count, status=user.status, created_at=user.created_at,
                terms_accepted_at=user.terms_accepted_at,
                suspended_reason=user.suspended_reason, suspended_at=user.suspended_at)


def _server_out(db: Session, s: models.DbServer) -> DbServerOut:
    used = db.query(func.count(models.AppDatabase.id)).filter(models.AppDatabase.db_server_id == s.id).scalar()
    pct = round(used * 100.0 / s.max_databases, 1) if s.max_databases else 100.0
    return DbServerOut(id=s.id, name=s.name, host=s.host, port=s.port, status=s.status, engine=s.engine, flavor=s.flavor,
                       max_databases=s.max_databases, used=used, pct=pct, warn=pct >= WARN_PCT)


@router.get("/users", response_model=List[AdminUserOut], dependencies=[Depends(require_admin_session)])
def list_users(db: Session = Depends(get_db)):
    return [
        _user_out(db, u)
        for u in db.query(models.User).filter(models.User.status != "deleted").order_by(models.User.id).all()
    ]


def _get_user_or_404(db: Session, user_id: int) -> models.User:
    user = db.get(models.User, user_id)
    if user is None or user.status == "deleted":
        raise HTTPException(status_code=404, detail="We can't find that user. They may have been deleted. Refresh the list.")
    return user


def _active_admin_count(db: Session) -> int:
    # FOR UPDATE on the admin rows serialises concurrent demotes on MySQL (no-op on SQLite), so two admins
    # demoting each other at once can't both pass the "not the last admin" check.
    # K174 option 2: auth already read in this transaction, but the locked read IS the count and InnoDB answers locking
    # reads from the latest committed rows (not the REPEATABLE READ snapshot), so the waiter sees the other demote.
    # Callers act on this number only; they commit nothing before it (no commit-first: the user row may be half-edited).
    return len(db_locking.locked_read(db.query(models.User.id)
               .filter(models.User.role == "platform_admin", models.User.status == "active")
               .with_for_update(), "the locked read is the count").all())


def _protect_platform_admin(user: models.User, db: Optional[Session] = None) -> None:
    if user.is_platform_admin:
        if db is not None and user.status == "active" and _active_admin_count(db) <= 1:
            raise HTTPException(status_code=409, detail="This is the last active administrator. Promote another user first.")
        raise HTTPException(status_code=400, detail="The main administrator account can't be suspended or deleted.")


def _via(request: Request) -> str:
    """How the admin authenticated, for the audit trail: 'session' (web login) or 'api_key'."""
    return "session" if getattr(request.state, "auth_via", None) == "cookie" else "api_key"


def _via_detail(request: Request) -> str:
    """`via=session`, or `via=api_key key=<id>` so the per-key stop cap can count from the audit log (K188)."""
    if _via(request) == "session":
        return "via=session"
    return f"via=api_key key={getattr(request.state, 'api_key_id', 0)}"


KEY_STOP_ACTIONS = ("user.suspend", "user.suspend_all", "project.suspend", "app.suspend", "apikey.disable")


def _key_stop_gate(request: Request, db: Session, admin: models.User, what: str) -> None:
    """K188: a stop made with an admin API key raises a security alert and counts against a low hourly cap per key
    (setting admin_key_stop_actions_per_hour; 0 turns key stops off). Web logins pass untouched. Counts the audit log, so
    there's no counter to lock: two simultaneous calls can overshoot by one at most."""
    if _via(request) == "session":
        return
    key_id = getattr(request.state, "api_key_id", 0)
    cap = platform_settings.get(db, "admin_key_stop_actions_per_hour")
    now = datetime.now(timezone.utc).replace(tzinfo=None)
    done = (db.query(models.AuditLog).filter(
        models.AuditLog.action.in_(KEY_STOP_ACTIONS), models.AuditLog.at >= now - timedelta(hours=1),
        or_(models.AuditLog.detail.like(f"via=api_key key={key_id} %"), models.AuditLog.detail == f"via=api_key key={key_id}")).count())
    if cap <= 0 or done >= cap:
        detail = ("Stopping with an admin API key is turned off. Use a web login." if cap <= 0 else
                  f"This admin API key has already made {done} stop actions in the last hour (the limit is {cap}). "
                  "Use a web login, or wait.")
        db.rollback()
        _key_stop_alert(db, admin, key_id, done + 1, blocked=True)
        raise HTTPException(status_code=429, detail=detail)
    _key_stop_alert(db, admin, key_id, done + 1, blocked=False)


def _key_stop_alert(db: Session, admin: models.User, key_id: int, n: int, blocked: bool) -> None:
    now = datetime.now(timezone.utc).replace(tzinfo=None)
    msg = (f"An admin API key tried to stop more than its hourly limit ({n} stop actions in the last hour)." if blocked else
           f"An admin API key was used to stop things ({n} stop action(s) in the last hour).")
    try:
        security_alerts.upsert(db, security_alerts.Finding(
            "admin_key_stop", "high", f"admin_key_stop:{key_id}", msg, now, now, "api_key", str(key_id),
            {"stop_actions_last_hour": n, "admin_id": admin.id, "blocked": blocked}))
        db.commit()
    except Exception:  # noqa: BLE001 - an alert failure must never block the audit or the stop itself
        db.rollback()


def _admin_owned_project(db: Session, project: Optional[models.Project]) -> bool:
    """True when a platform admin owns or co-owns the project (owner role member), so a key can't stop it."""
    if project is None:
        return False
    return db.query(models.ProjectMember.id).join(models.User, models.User.id == models.ProjectMember.user_id).filter(
        models.ProjectMember.project_id == project.id, models.ProjectMember.role == "owner",
        models.User.role == "platform_admin").first() is not None


def _refuse_admin_owned(request: Request, db: Session, project: Optional[models.Project], app_owner: Optional[models.User] = None) -> None:
    if _via(request) == "api_key" and (_admin_owned_project(db, project) or (app_owner is not None and app_owner.is_platform_admin)):
        raise HTTPException(status_code=409, detail="This is owned or co-owned by a platform admin, so stopping it needs a web login, not an API key.")


def _web_only_for_admin_target(request: Request, admin: models.User, target: Optional[models.User], *,
                               self_check: bool = True) -> None:
    """Kill-switch guard (docs/design/suspensions.md): stopping with an API key never reaches the caller or any platform
    admin (or their keys), so a leaked admin key can't lock the admins out. Web logins are only refused self-targeting
    here; the existing last-admin / main-admin protections cover the rest."""
    if target is None:
        return
    if self_check and target.id == admin.id:  # users and keys only; an admin may still stop their own project or app
        raise HTTPException(status_code=403, detail="You can't suspend or disable yourself.")
    if _via(request) == "api_key" and target.is_platform_admin:
        raise HTTPException(status_code=403, detail="Stopping an administrator needs a web login, not an API key.")


def _guard_user_stop(request: Request, db: Session, admin: models.User, user: models.User) -> None:
    """Suspending a user: on the web the existing main-admin / last-admin protection answers first (400/409, as before);
    with an API key the caller/admin guard answers (403), then the same protection."""
    if _via(request) == "session":
        _protect_platform_admin(user, db)
    _web_only_for_admin_target(request, admin, user)
    _protect_platform_admin(user, db)


def _project_personal_owner(db: Session, project: Optional[models.Project]) -> Optional[models.User]:
    return db.get(models.User, project.created_by) if project is not None and project.is_personal else None


def _live_apps(db: Session, user_id: int) -> list:
    """The user's own apps: those in their personal project (legacy rows without a project: created by them). Apps in
    shared projects belong to the team and are unaffected by suspending or deleting one member."""
    personal = db.query(models.Project.id).filter(models.Project.slug == projects.personal_slug(user_id)).scalar_subquery()
    return (db.query(models.App).filter(
        models.App.deleted_at.is_(None),
        or_(models.App.project_id == personal, (models.App.project_id.is_(None)) & (models.App.owner_id == user_id))).all())


def _shared_memberships(db: Session, user_id: int) -> list:
    return (db.query(models.ProjectMember).join(models.Project, models.Project.id == models.ProjectMember.project_id)
            .filter(models.ProjectMember.user_id == user_id, models.Project.is_personal.is_(False),
                    models.Project.deleted_at.is_(None)).all())


class AdminProjectOut(BaseModel):
    id: int
    name: str
    slug: str
    is_personal: bool
    app_count: int
    member_count: int
    owner_emails: List[str]
    app_limit: Optional[int]
    app_limit_effective: int
    status: str = "active"  # active | suspended
    suspended_reason: Optional[str] = None
    suspended_at: Optional[datetime] = None
    suspended_by_email: Optional[str] = None
    kaisen_uploads_enabled: bool = False  # PUT /admin/projects/{id}/features changes it
    kaisen_web_search_enabled: bool = True  # ditto
    kaisen_browser_errors_enabled: bool = False  # ditto


def _clean_reason(v: str) -> str:
    """One line of plain text: whitespace (including newlines) collapses to single spaces, and control or format
    characters (terminal escapes, bidi overrides, zero-width) are refused. The reason goes into the audit log, the
    owner banner, a 403 message and the CLI."""
    v = " ".join(v.split())
    if any(unicodedata.category(ch) in ("Cc", "Cf", "Cs", "Co", "Zl", "Zp") for ch in v):
        raise ValueError("The reason can only contain plain printable text.")
    return v


class SuspendIn(BaseModel):
    """Reason is required (shown to the project's members and kept in the audit log)."""
    model_config = ConfigDict(extra="forbid")
    reason: str = Field(min_length=1, max_length=config.SUSPEND_REASON_MAX)

    @field_validator("reason")
    @classmethod
    def _strip(cls, v: str) -> str:
        v = _clean_reason(v)
        if not v:
            raise ValueError("Give a reason.")
        return v


class OptionalSuspendIn(BaseModel):
    model_config = ConfigDict(extra="forbid")
    reason: Optional[str] = Field(default=None, max_length=config.SUSPEND_REASON_MAX)

    @field_validator("reason")
    @classmethod
    def _strip(cls, v: Optional[str]) -> Optional[str]:
        return _clean_reason(v or "") or None


class AdminProjectPatch(BaseModel):
    model_config = ConfigDict(extra="forbid")
    app_limit: Optional[int] = Field(default=None, ge=0)  # null = back to the platform default


def _email_of(db: Session, user_id: Optional[int]) -> Optional[str]:
    u = db.get(models.User, user_id) if user_id else None
    return u.email if u is not None else None


def _admin_project_out(db: Session, p: models.Project) -> AdminProjectOut:
    return AdminProjectOut(
        id=p.id, name=p.name, slug=p.slug, is_personal=p.is_personal, app_count=projects.live_app_count(db, p.id),
        member_count=db.query(models.ProjectMember).filter_by(project_id=p.id).count(),
        owner_emails=projects.owner_emails_map(db, [p.id]).get(p.id, []), app_limit=p.app_limit,
        app_limit_effective=projects.effective_project_app_limit(db, p), status=p.status,
        suspended_reason=p.suspended_reason, suspended_at=p.suspended_at, suspended_by_email=_email_of(db, p.suspended_by),
        kaisen_uploads_enabled=bool(p.kaisen_uploads_enabled),
        kaisen_web_search_enabled=bool(p.kaisen_web_search_enabled),
        kaisen_browser_errors_enabled=bool(p.kaisen_browser_errors_enabled))


@router.get("/projects", dependencies=[Depends(require_admin_session)])
def list_projects(response: Response, q: Optional[str] = Query(None, max_length=100),
                  limit: Optional[int] = Query(None, ge=1, le=config.ADMIN_PROJECTS_PAGE_MAX), offset: Optional[int] = Query(None, ge=0),
                  include_personal: Optional[bool] = Query(None), db: Session = Depends(get_db)):
    """Without any query parameter: the shared projects as a plain list (the original call). With q, limit, offset or
    include_personal: `{items, total, limit, offset}`; q is a case-insensitive substring of the project name or an owner's
    email, include_personal=true adds personal projects. X-Total-Count carries the total in both forms."""
    paged = any(v is not None for v in (q, limit, offset, include_personal))
    query = db.query(models.Project).filter(models.Project.deleted_at.is_(None))
    if not include_personal:
        query = query.filter(models.Project.is_personal.is_(False))
    needle = (q or "").strip().lower()
    if needle:
        like = "%" + needle.replace("\\", "\\\\").replace("%", "\\%").replace("_", "\\_") + "%"
        owner_ids = (db.query(models.ProjectMember.project_id).join(models.User, models.User.id == models.ProjectMember.user_id)
                     .filter(models.ProjectMember.role == "owner", func.lower(models.User.email).like(like, escape="\\")))
        query = query.filter(or_(func.lower(models.Project.name).like(like, escape="\\"), models.Project.id.in_(owner_ids)))
    total = query.count()
    query = query.order_by(models.Project.id)
    lim = limit or config.ADMIN_PROJECTS_PAGE_DEFAULT
    rows = query.offset(offset or 0).limit(lim).all() if paged else query.all()
    response.headers["X-Total-Count"] = str(total)
    items = [_admin_project_out(db, p) for p in rows]
    if not paged:
        return items
    return {"items": items, "total": total, "limit": lim, "offset": offset or 0}


class FeaturesIn(BaseModel):
    """Both optional: omitted flags are left as they are."""
    model_config = ConfigDict(extra="forbid")
    kaisen_web_search: Optional[bool] = None
    kaisen_uploads: Optional[bool] = None
    kaisen_browser_errors: Optional[bool] = None


def _features(p: models.Project) -> dict:
    return {"project_id": p.id, "name": p.name, "kaisen_web_search": bool(p.kaisen_web_search_enabled),
            "kaisen_uploads": bool(p.kaisen_uploads_enabled),
            "kaisen_browser_errors": bool(p.kaisen_browser_errors_enabled)}


@router.get("/projects/{project_id}/features")
def get_project_features(project_id: int, db: Session = Depends(get_db)):
    p = projects.live_project(db, project_id)
    if p is None:
        raise HTTPException(status_code=404, detail="We can't find that project.")
    return _features(p)


@router.put("/projects/{project_id}/features")
def set_project_features(project_id: int, payload: FeaturesIn, db: Session = Depends(get_db),
                         admin: models.User = Depends(require_admin_action)):
    """Turn per-project Kaisen features on or off. Audit: kaisen.uploads_flag / kaisen.web_search_flag / kaisen.browser_errors_flag."""
    p = projects.live_project(db, project_id)
    if p is None:
        raise HTTPException(status_code=404, detail="We can't find that project.")
    if payload.kaisen_uploads is not None:
        p.kaisen_uploads_enabled = payload.kaisen_uploads
    if payload.kaisen_browser_errors is not None:
        p.kaisen_browser_errors_enabled = payload.kaisen_browser_errors
    if payload.kaisen_web_search is not None:
        p.kaisen_web_search_enabled = payload.kaisen_web_search
    db.commit()
    if payload.kaisen_uploads is not None:
        audit.record(db, admin, "kaisen.uploads_flag", "project", p.id, f"project={p.id} enabled={payload.kaisen_uploads}")
    if payload.kaisen_browser_errors is not None:
        audit.record(db, admin, "kaisen.browser_errors_flag", "project", p.id, f"project={p.id} enabled={payload.kaisen_browser_errors}")
    if payload.kaisen_web_search is not None:
        audit.record(db, admin, "kaisen.web_search_flag", "project", p.id, f"project={p.id} enabled={payload.kaisen_web_search}")
    return _features(p)


@router.patch("/projects/{project_id}", response_model=AdminProjectOut)
def patch_project(project_id: int, payload: AdminProjectPatch, db: Session = Depends(get_db),
                  admin: models.User = Depends(require_admin_action)):
    """Override a shared project's active-app limit (capped at the per-account ceiling). Personal projects follow the
    user's own limit (PATCH /admin/users/{id})."""
    project = projects.live_project(db, project_id)
    if project is None:
        raise HTTPException(status_code=404, detail="We can't find that project.")
    if project.is_personal:
        raise HTTPException(status_code=409, detail="A personal project follows its owner's app limit. Change it on the user.")
    if payload.app_limit is not None and payload.app_limit > platform_settings.get(db, "max_apps_per_user"):
        raise HTTPException(status_code=422, detail="That's above the platform's per-account app limit.")
    project.app_limit = payload.app_limit
    db.commit()
    audit.record(db, admin, "project.update", "project", project.id, f"project={project.id} app_limit={payload.app_limit}")
    return _admin_project_out(db, project)


def _project_or_404(db: Session, project_id: int) -> models.Project:
    project = projects.live_project(db, project_id)
    if project is None:
        raise HTTPException(status_code=404, detail="We can't find that project.")
    return project


@router.post("/projects/{project_id}/suspend", response_model=AdminProjectOut)
def suspend_project(project_id: int, payload: SuspendIn, request: Request, db: Session = Depends(get_db),
                    admin: models.User = Depends(require_admin_stop)):
    """Suspend a project (shared or personal): every live app goes to 0 replicas with the 503 page, members keep
    read access, writes return 403, Kaisen runs in it stop. Apps already suspended keep their own reason."""
    project = _project_or_404(db, project_id)
    _web_only_for_admin_target(request, admin, _project_personal_owner(db, project), self_check=False)
    _refuse_admin_owned(request, db, project)
    if project.status == "suspended" and not project.suspended_by_user:
        raise HTTPException(status_code=409, detail="This project is already suspended. Refresh the list.")
    _key_stop_gate(request, db, admin, "project")
    if project.status == "suspended":
        # Suspended only because its owner was: take it over as a project suspension, so unsuspending the user
        # no longer lifts it. Its apps (tagged 'user') become 'project' apps.
        for a in projects.live_project_apps(db, project.id):
            if a.status == "suspended" and a.suspended_via == "user":
                a.suspended_via, a.suspended_reason = "project", payload.reason
    n = projects.suspend_project(db, project, admin, payload.reason)
    db.commit()
    audit.record(db, admin, "project.suspend", "project", project.id,
                 f"{_via_detail(request)} project={project.id} apps={n} reason={payload.reason}")
    return _admin_project_out(db, project)


@router.post("/projects/{project_id}/unsuspend", response_model=AdminProjectOut)
def unsuspend_project(project_id: int, db: Session = Depends(get_db), admin: models.User = Depends(require_admin_action)):
    """Lift the suspension and restore only the apps this project suspension put to sleep (via='project')."""
    project = _project_or_404(db, project_id)
    if project.status != "suspended":
        raise HTTPException(status_code=409, detail="This project isn't suspended. Refresh the list.")
    if project.suspended_by_user:
        raise HTTPException(status_code=409, detail="This project is suspended because its owner's account is. Unsuspend the user instead.")
    owner = db.get(models.User, project.created_by) if project.is_personal else None
    if owner is not None and owner.status == "suspended":
        # The account is still suspended (the project suspension took over, or came first): keep the user's hold on
        # the personal project and its apps instead of restarting them under a suspended account.
        project.suspended_by_user = True
        project.suspended_reason = owner.suspended_reason
        project.suspended_by = owner.suspended_by
        project.suspended_at = owner.suspended_at
        for a in projects.live_project_apps(db, project.id):
            if a.status == "suspended" and a.suspended_via == "project":
                a.suspended_via, a.suspended_reason = "user", owner.suspended_reason
        db.commit()
        audit.record(db, admin, "project.unsuspend", "project", project.id, f"project={project.id} apps=0 (owner still suspended)")
        return _admin_project_out(db, project)
    n = projects.unsuspend_project(db, project)
    db.commit()
    audit.record(db, admin, "project.unsuspend", "project", project.id, f"project={project.id} apps={n}")
    return _admin_project_out(db, project)


class SuspensionOut(BaseModel):
    type: Literal["user", "project", "app", "api_key"]
    id: int
    name: str  # user: email; project/app: its name
    owner_email: Optional[str] = None  # project: first owner; app: the creator
    project_id: Optional[int] = None  # app: the project it lives in
    project_name: Optional[str] = None
    reason: Optional[str] = None
    suspended_at: Optional[datetime] = None
    suspended_by_id: Optional[int] = None
    suspended_by_email: Optional[str] = None
    cause_type: Optional[Literal["user", "project"]] = None  # app: what suspended it (null when suspended on its own)
    cause_id: Optional[int] = None  # app: id of that user / project, so the UI can nest apps under their cause
    app_count: Optional[int] = None  # project: live apps in it
    via: Optional[str] = None  # app: user | project | admin
    is_personal: Optional[bool] = None  # project
    user_id: Optional[int] = None  # api_key: the key's owner (id is the key id; name is its prefix, owner_email the owner)
    key_name: Optional[str] = None  # api_key
    key_scope: Optional[str] = None  # api_key
    suspend_all: Optional[bool] = None  # user: "suspend everything" left something POST .../restore-all would lift (shared project or key)


@router.get("/suspensions", response_model=List[SuspensionOut], dependencies=[Depends(require_admin_session)])
def list_suspensions(db: Session = Depends(get_db)):
    """Everything an admin has suspended: users, projects (a personal project suspended only because its owner is
    appears as the user, not twice), apps (all of them, with `via`) and disabled API keys (type 'api_key'; `via` is
    'admin' or 'user' when "suspend everything" disabled it), newest first."""
    out: List[SuspensionOut] = []
    emails: dict = {}

    def email(uid):
        if uid not in emails:
            emails[uid] = _email_of(db, uid)
        return emails[uid]

    kill_projects = {uid for (uid,) in db.query(models.Project.suspended_kill_user_id).filter(
        models.Project.suspended_kill_user_id.is_not(None), models.Project.status == "suspended",
        models.Project.deleted_at.is_(None)).distinct()}
    kill_keys = {uid for (uid,) in db.query(models.ApiKey.user_id).filter(
        models.ApiKey.disabled_via == "user", models.ApiKey.disabled_at.is_not(None),
        models.ApiKey.revoked_at.is_(None)).distinct()}
    for u in db.query(models.User).filter(models.User.status == "suspended").all():
        out.append(SuspensionOut(type="user", id=u.id, name=u.email, reason=u.suspended_reason,
                                 suspended_at=u.suspended_at, suspended_by_id=u.suspended_by, suspended_by_email=email(u.suspended_by),
                                 app_count=len(_live_apps(db, u.id)), suspend_all=u.id in kill_projects or u.id in kill_keys))
    pq = db.query(models.Project).filter(models.Project.deleted_at.is_(None), models.Project.status == "suspended",
                                         models.Project.suspended_by_user.is_(False))
    for p in pq.all():
        owners = projects.owner_emails_map(db, [p.id]).get(p.id, [])
        out.append(SuspensionOut(type="project", id=p.id, name=p.name, owner_email=owners[0] if owners else None,
                                 reason=p.suspended_reason, suspended_at=p.suspended_at,
                                 suspended_by_id=p.suspended_by, suspended_by_email=email(p.suspended_by), app_count=projects.live_app_count(db, p.id),
                                 is_personal=p.is_personal))
    aq = (db.query(models.App).options(joinedload(models.App.owner))
          .filter(models.App.deleted_at.is_(None), models.App.status == "suspended"))
    names: dict = {}
    for a in aq.all():
        if a.project_id is not None and a.project_id not in names:
            pr = db.get(models.Project, a.project_id)
            names[a.project_id] = pr.name if pr is not None else None
        cause_type = cause_id = None
        if a.suspended_via == "project":
            cause_type, cause_id = "project", a.project_id
        elif a.suspended_via == "user":
            pr = db.get(models.Project, a.project_id) if a.project_id else None
            cause_type, cause_id = "user", (pr.created_by if pr is not None and pr.is_personal else a.owner_id)
        out.append(SuspensionOut(type="app", id=a.id, name=a.name, owner_email=a.owner.email, project_id=a.project_id,
                                 cause_type=cause_type, cause_id=cause_id, suspended_by_id=a.suspended_by,
                                 project_name=names.get(a.project_id), reason=a.suspended_reason,
                                 suspended_at=a.suspended_at, suspended_by_email=email(a.suspended_by),
                                 via=a.suspended_via))
    for k in (db.query(models.ApiKey).options(joinedload(models.ApiKey.user))
              .filter(models.ApiKey.disabled_at.is_not(None), models.ApiKey.revoked_at.is_(None)).all()):
        out.append(SuspensionOut(type="api_key", id=k.id, name=k.prefix, owner_email=k.user.email, user_id=k.user_id,
                                 key_name=k.name, key_scope=k.scope, reason=k.disabled_reason, suspended_at=k.disabled_at,
                                 suspended_by_id=k.disabled_by, suspended_by_email=email(k.disabled_by), via=k.disabled_via))
    out.sort(key=lambda r: r.suspended_at or datetime.min, reverse=True)
    return out


@router.post("/users/{user_id}/approve", response_model=AdminUserOut)
def approve_user(user_id: int, db: Session = Depends(get_db), admin: models.User = Depends(require_admin_action)):
    user = _get_user_or_404(db, user_id)
    if user.status not in ("pending", "rejected"):
        if user.status == "active":
            msg = "This user was already approved. Refresh the list."
        else:
            msg = f"This user isn't waiting for approval (their status is {user.status}). Refresh the list."
        raise HTTPException(status_code=409, detail=msg)
    was = user.status
    if was == "rejected":
        projects.restore_personal_project(db, user)  # reject soft-deleted it; revoked API keys stay revoked
    user.status = "active"
    db.commit()
    audit.record(db, admin, "user.approve", "user", user.id, "from=rejected" if was == "rejected" else None)
    return _user_out(db, user)


def _apply_user_suspend(db: Session, user: models.User, admin: models.User, reason: str) -> None:
    """Suspend the account, its personal project and legacy project-less apps. Caller commits."""
    if user.status != "suspended":  # a re-suspend (new reason) keeps the status from before the first one
        user.suspended_from = user.status
    user.status = "suspended"
    user.suspended_reason, user.suspended_at, user.suspended_by = reason, datetime.now(timezone.utc).replace(tzinfo=None), admin.id
    personal = projects.get_personal_project(db, user)
    if personal.status != "suspended":  # one already suspended on its own keeps its reason and stays after unsuspend
        projects.suspend_project(db, personal, admin, reason, by_user=True)
    for a in _live_apps(db, user.id):  # legacy apps without a project
        if a.status != "suspended":  # already suspended apps stay individually suspended
            projects.suspend_app_row(a, "user", admin, reason)


@router.post("/users/{user_id}/suspend", response_model=AdminUserOut)
def suspend_user(user_id: int, payload: SuspendIn, request: Request, db: Session = Depends(get_db),
                 admin: models.User = Depends(require_admin_stop)):
    """Block login, suspend the personal project (and so its apps) unless it is already suspended on its own, and
    (via the Kaisen worker's checks) stop every Kaisen run this person started. Shared projects keep running.
    Web login or a full-scope admin API key (never against an admin or yourself); restoring is web login only."""
    user = _get_user_or_404(db, user_id)
    _guard_user_stop(request, db, admin, user)
    if user.status == "rejected":
        raise HTTPException(status_code=409, detail="This signup was rejected. Approve it first if you want to give them access.")
    _key_stop_gate(request, db, admin, "user")
    reason = payload.reason
    _apply_user_suspend(db, user, admin, reason)
    db.commit()
    audit.record(db, admin, "user.suspend", "user", user.id, f"{_via_detail(request)} reason={reason}")
    return _user_out(db, user)


@router.post("/users/{user_id}/unsuspend", response_model=AdminUserOut)
def unsuspend_user(user_id: int, request: Request, db: Session = Depends(get_db),
                   admin: models.User = Depends(require_admin_action)):
    """Restore only what suspending the user did: apps tagged via='user', and the personal project when its
    suspension came from the user's. A project or app an admin suspended on its own stays suspended."""
    user = _get_user_or_404(db, user_id)
    if user.status != "suspended":
        raise HTTPException(status_code=409, detail="This user isn't suspended. Refresh the list.")
    _apply_user_unsuspend(db, user)
    db.commit()
    audit.record(db, admin, "user.unsuspend", "user", user.id, f"{_via_detail(request)}")
    return _user_out(db, user)


def _apply_user_unsuspend(db: Session, user: models.User) -> int:
    """Lift the account suspension and what it did to the personal project and legacy apps. Returns apps restored."""
    # back to what they were: a signup suspended before approval returns to pending, never straight to active
    user.status = user.suspended_from if user.suspended_from in ("pending", "active") else "active"
    user.suspended_reason = user.suspended_at = user.suspended_by = user.suspended_from = None
    n = 0
    personal = projects.get_personal_project(db, user)
    if personal.status == "suspended" and personal.suspended_by_user:
        n += projects.unsuspend_project(db, personal, vias=("user",))
    for a in _live_apps(db, user.id):
        if a.status == "suspended" and a.suspended_via == "user":
            projects.restore_app_row(a)
            n += 1
    return n


class KillProjectOut(BaseModel):
    id: int
    name: str
    is_personal: bool
    app_count: int  # live apps in it
    member_count: int  # co-members are stopped too (team projects)
    already_suspended: bool = False  # left alone: it keeps its own reason and stays suspended after a restore


class KillAppOut(BaseModel):
    id: int
    name: str
    project_id: Optional[int] = None


class KillKeyOut(BaseModel):
    id: int
    prefix: str
    name: Optional[str] = None
    scope: str


class SuspendAllOut(BaseModel):
    dry_run: bool  # true: nothing changed, the lists and counts are what would be stopped
    user_id: int
    email: str
    projects: List[KillProjectOut]
    apps: List[KillAppOut]  # live apps this stops (not those already suspended)
    keys: List[KillKeyOut]  # active API keys it disables
    projects_suspended: int
    apps_stopped: int
    keys_disabled: int
    kaisen_runs_signalled: int  # queued/running runs in those projects or started by the user; they stop at the worker's next check
    skipped_projects: List[KillProjectOut] = []  # an admin API key leaves projects a platform admin owns or co-owns alone; they stay running


def _kill_plan(db: Session, user: models.User, skip_admin_owned: bool = False):
    """What suspend-all would touch: the personal project plus every live project where the user is an owner, the live
    apps in them (and legacy project-less apps), their active keys that aren't already disabled."""
    personal = projects.get_personal_project(db, user)
    owned = (db.query(models.Project).join(models.ProjectMember, models.ProjectMember.project_id == models.Project.id)
             .filter(models.ProjectMember.user_id == user.id, models.ProjectMember.role == "owner",
                     models.Project.deleted_at.is_(None)).all())
    plist = {personal.id: personal}
    for p in owned:
        plist.setdefault(p.id, p)
    plist = [plist[i] for i in sorted(plist)]
    skipped: list = []
    if skip_admin_owned:  # K188: a key never stops a project a platform admin owns or co-owns
        skipped = [p for p in plist if p.id != personal.id and _admin_owned_project(db, p)]
        plist = [p for p in plist if p not in skipped]
    apps: list = []
    for p in plist:
        if p.status != "suspended":
            apps += [a for a in projects.live_project_apps(db, p.id) if a.status != "suspended"]
    apps += [a for a in _live_apps(db, user.id) if a.status != "suspended" and a.project_id is None]
    keys = (db.query(models.ApiKey).filter(models.ApiKey.user_id == user.id, models.ApiKey.revoked_at.is_(None),
                                           models.ApiKey.disabled_at.is_(None)).order_by(models.ApiKey.id).all())
    return plist, apps, keys, skipped


def _kaisen_runs_active(db: Session, user_id: int, project_ids: List[int]) -> int:
    from app.kaisen.models import KaisenBuild, KaisenRun
    q = (db.query(KaisenRun).join(KaisenBuild, KaisenBuild.id == KaisenRun.build_id)
         .filter(KaisenRun.status.in_(("queued", "running")),
                 or_(KaisenBuild.project_id.in_(project_ids or [0]), KaisenRun.started_by == user_id)))
    return q.count()


def _kill_out(db: Session, user: models.User, plist, apps, keys, dry_run: bool, runs: int, skipped=()) -> SuspendAllOut:
    return SuspendAllOut(
        skipped_projects=[KillProjectOut(id=p.id, name=p.name, is_personal=bool(p.is_personal), app_count=projects.live_app_count(db, p.id),
                                         member_count=db.query(models.ProjectMember).filter_by(project_id=p.id).count(),
                                         already_suspended=p.status == "suspended") for p in skipped],
        dry_run=dry_run, user_id=user.id, email=user.email,
        projects=[KillProjectOut(id=p.id, name=p.name, is_personal=bool(p.is_personal), app_count=projects.live_app_count(db, p.id),
                                 member_count=db.query(models.ProjectMember).filter_by(project_id=p.id).count(),
                                 already_suspended=p.status == "suspended") for p in plist],
        apps=[KillAppOut(id=a.id, name=a.name, project_id=a.project_id) for a in apps],
        keys=[KillKeyOut(id=k.id, prefix=k.prefix, name=k.name, scope=k.scope) for k in keys],
        projects_suspended=sum(1 for p in plist if p.status != "suspended"), apps_stopped=len(apps),
        keys_disabled=len(keys), kaisen_runs_signalled=runs)


@router.post("/users/{user_id}/suspend-all", response_model=SuspendAllOut)
def suspend_all_for_user(user_id: int, request: Request, payload: Optional[OptionalSuspendIn] = None, dry_run: bool = Query(False),
                         db: Session = Depends(get_db), admin: models.User = Depends(require_admin_stop)):
    """Kill switch: suspend the user, every project where they're an owner (shared ones too: co-members are stopped,
    the dry run lists member counts) and disable all their active API keys, with one reason. `?dry_run=true` changes
    nothing, needs no reason and returns what would stop; the real call requires one. Records what it did, so POST .../restore-all lifts exactly that and nothing
    an admin suspended separately. Web login or a full-scope admin API key (never against an admin or yourself).
    Apps stop when the reconciler next runs (up to 15 s); keys and logins stop at once."""
    user = _get_user_or_404(db, user_id)
    _guard_user_stop(request, db, admin, user)
    if user.status == "rejected":
        raise HTTPException(status_code=409, detail="This signup was rejected. Approve it first if you want to give them access.")
    plist, apps, keys, skipped = _kill_plan(db, user, skip_admin_owned=_via(request) == "api_key")
    runs = _kaisen_runs_active(db, user.id, [p.id for p in plist if p.status != "suspended"])
    if dry_run:
        return _kill_out(db, user, plist, apps, keys, True, runs, skipped)
    reason = payload.reason if payload else None
    if not reason:
        raise HTTPException(status_code=422, detail="Give a reason.")
    _key_stop_gate(request, db, admin, "user")
    out = _kill_out(db, user, plist, apps, keys, False, runs, skipped)  # counts as of before the change
    _apply_user_suspend(db, user, admin, reason)  # the personal project (by_user) and legacy apps
    for p in plist:
        if p.status != "suspended":  # not the personal one (the call above did it)
            projects.suspend_project(db, p, admin, reason)
            p.suspended_kill_user_id = user.id
    now = datetime.now(timezone.utc).replace(tzinfo=None)
    for k in keys:
        k.disabled_at, k.disabled_by, k.disabled_reason, k.disabled_via = now, admin.id, reason, "user"
    db.commit()
    audit.record(db, admin, "user.suspend_all", "user", user.id,
                 f"{_via_detail(request)} projects={out.projects_suspended} apps={out.apps_stopped} keys={out.keys_disabled} "
                 f"runs={out.kaisen_runs_signalled} reason={reason}")
    return out


class RestoreAllOut(BaseModel):
    user_id: int
    email: str
    projects_restored: int
    apps_restored: int
    keys_enabled: int


@router.post("/users/{user_id}/restore-all", response_model=RestoreAllOut)
def restore_all_for_user(user_id: int, request: Request, db: Session = Depends(get_db),
                         admin: models.User = Depends(require_admin_action)):
    """Undo suspend-all: unsuspend the user (if suspended), the shared projects that suspend-all suspended and the keys
    it disabled. A project, app or key an admin stopped separately stays stopped. Web login only. 409 when there's
    nothing to restore."""
    user = _get_user_or_404(db, user_id)
    projs = (db.query(models.Project).filter(models.Project.suspended_kill_user_id == user.id,
                                             models.Project.status == "suspended", models.Project.deleted_at.is_(None)).all())
    keys = (db.query(models.ApiKey).filter(models.ApiKey.user_id == user.id, models.ApiKey.disabled_via == "user",
                                           models.ApiKey.disabled_at.is_not(None), models.ApiKey.revoked_at.is_(None)).all())
    if user.status != "suspended" and not projs and not keys:
        raise HTTPException(status_code=409, detail="There's nothing to restore for this user. Refresh the list.")
    apps = 0
    personal_lifted = 0
    if user.status == "suspended":
        was_personal = projects.get_personal_project(db, user).status == "suspended"
        apps += _apply_user_unsuspend(db, user)
        personal_lifted = 1 if was_personal and projects.get_personal_project(db, user).status != "suspended" else 0
    for p in projs:
        apps += projects.unsuspend_project(db, p)
    for k in keys:
        k.disabled_at = k.disabled_by = k.disabled_reason = k.disabled_via = None
    db.commit()
    audit.record(db, admin, "user.restore_all", "user", user.id,
                 f"{_via_detail(request)} projects={len(projs) + personal_lifted} apps={apps} keys={len(keys)}")
    return RestoreAllOut(user_id=user.id, email=user.email, projects_restored=len(projs) + personal_lifted,
                         apps_restored=apps, keys_enabled=len(keys))


@router.post("/users/{user_id}/promote", response_model=AdminUserOut)
def promote_user(user_id: int, db: Session = Depends(get_db), admin: models.User = Depends(require_admin_action)):
    user = _get_user_or_404(db, user_id)
    if user.status != "active":
        raise HTTPException(status_code=409, detail=f"Only active users can be promoted (this user is {user.status}).")
    if user.is_platform_admin:
        raise HTTPException(status_code=409, detail="This user is already an administrator. Refresh the list.")
    user.role = "platform_admin"
    db.commit()
    audit.record(db, admin, "user.promote", "user", user.id)
    return _user_out(db, user)


@router.post("/users/{user_id}/demote", response_model=AdminUserOut)
def demote_user(user_id: int, db: Session = Depends(get_db), admin: models.User = Depends(require_admin_action)):
    user = _get_user_or_404(db, user_id)
    if not user.is_platform_admin:
        raise HTTPException(status_code=409, detail="This user isn't an administrator. Refresh the list.")
    if user.status == "active" and _active_admin_count(db) <= 1:
        raise HTTPException(status_code=409, detail="This is the last active administrator. Promote another user first.")
    user.role = "user"
    db.commit()
    audit.record(db, admin, "user.demote", "user", user.id)
    return _user_out(db, user)


@router.post("/users/{user_id}/reset-password", response_model=schemas.TemporaryPasswordOut)
def reset_password(user_id: int, response: Response, db: Session = Depends(get_db), admin: models.User = Depends(require_admin_action)):
    """Set a random temporary password (shown once, never stored in clear or logged). The user is flagged
    must_change_password and should change it via POST /auth/change-password after logging in. It ends the user's
    sessions, except the one of an administrator who resets their own password: they have yet to read the new one."""
    user = _get_user_or_404(db, user_id)
    temp = secrets.token_urlsafe(12)  # 16 chars, comfortably over the password minimum
    user.password_hash = hash_password(temp)
    user.must_change_password = True
    db.commit()
    audit.record(db, admin, "user.reset_password", "user", user.id)
    if user.id == admin.id:
        set_session_cookie(response, user.id, user.password_hash)
    return schemas.TemporaryPasswordOut(temporary_password=temp)


def _retire_user(db: Session, user: models.User, new_status: str) -> None:
    """Shared by delete and reject: drop memberships (soft-deleting ownerless app-less projects, so the personal
    project goes), tear down their apps, revoke API keys, set the status. Caller audits. 409 if they solely own a
    project that still has apps."""
    shared = sorted(_shared_memberships(db, user.id), key=lambda m: m.project_id)  # fixed lock order: no deadlocks
    ids = [m.project_id for m in shared]
    projects.lock_projects(db, ids)  # K174: one locking statement, ascending ids (a loop would read between the locks)
    for m in shared:
        if m.role == "owner" and projects.owner_count(db, m.project_id) <= 1 and projects.live_app_count(db, m.project_id):
            raise HTTPException(status_code=409, detail=(
                f"This user is the only owner of the project {m.project.name} (id {m.project_id}) and it still has apps. "
                "Make another member an owner or move the apps first."))
    now = datetime.now(timezone.utc)
    for m in shared:
        pid, was_owner = m.project_id, m.role == "owner"
        project = m.project
        db.delete(m)
        db.flush()
        if was_owner and projects.owner_count(db, pid) == 0:
            project.deleted_at = now  # ownerless and (checked above) app-less
    for a in _live_apps(db, user.id):
        a.deleted_at = now  # the reconciler tears these down
    for k in db.query(models.ApiKey).filter(models.ApiKey.user_id == user.id, models.ApiKey.revoked_at.is_(None)):
        k.revoked_at = now
    user.status = new_status
    db.commit()


@router.delete("/users/{user_id}", status_code=204)
def delete_user(user_id: int, db: Session = Depends(get_db), admin: models.User = Depends(require_admin_action)):
    user = _get_user_or_404(db, user_id)
    _protect_platform_admin(user, db)
    _retire_user(db, user, "deleted")
    audit.record(db, admin, "user.delete", "user", user.id)
    return None


@router.post("/users/{user_id}/reject", status_code=204)
def reject_user(user_id: int, db: Session = Depends(get_db), admin: models.User = Depends(require_admin_action)):
    """Turn down a pending signup. They can log in only to be told so (403); the email stays taken, so they can't
    re-request. Approve unlocks them again."""
    user = _get_user_or_404(db, user_id)
    _protect_platform_admin(user, db)
    if user.status != "pending":
        raise HTTPException(status_code=409, detail=f"Only a user waiting for approval can be rejected (their status is {user.status}). Refresh the list.")
    _retire_user(db, user, "rejected")
    audit.record(db, admin, "user.reject", "user", user.id)
    return None


@router.get("/users/{user_id}/api-keys", response_model=List[schemas.ApiKeyOut])
def list_user_api_keys(user_id: int, db: Session = Depends(get_db)):
    user = _get_user_or_404(db, user_id)
    return (
        db.query(models.ApiKey)
        .filter(models.ApiKey.user_id == user.id)
        .order_by(models.ApiKey.created_at.desc(), models.ApiKey.id.desc())
        .all()
    )


@router.delete("/users/{user_id}/api-keys/{key_id}", status_code=204)
def revoke_user_api_key(user_id: int, key_id: int, request: Request, db: Session = Depends(get_db),
                        admin: models.User = Depends(require_platform_admin)):
    """Revoke one of a user's keys (idempotent). Browser session only, like owner key management. The user is
    not emailed; their next API call with the key simply gets 401."""
    if getattr(request.state, "auth_via", None) != "cookie":
        raise HTTPException(status_code=403, detail="API keys can only be revoked from the web UI, not with an API key.")
    user = _get_user_or_404(db, user_id)
    key = db.query(models.ApiKey).filter(models.ApiKey.id == key_id, models.ApiKey.user_id == user.id).first()
    if key is None:
        raise HTTPException(status_code=404, detail="We can't find that API key for this user. It may already be gone.")
    if key.revoked_at is None:
        key.revoked_at = datetime.now(timezone.utc)
        db.commit()
        audit.record(db, admin, "apikey.admin_revoke", "api_key", key.id, f"user_id={user.id} prefix={key.prefix}")
    return None


def _key_or_404(db: Session, user: models.User, key_id: int) -> models.ApiKey:
    key = db.query(models.ApiKey).filter(models.ApiKey.id == key_id, models.ApiKey.user_id == user.id).first()
    if key is None:
        raise HTTPException(status_code=404, detail="We can't find that API key for this user. It may already be gone.")
    return key


@router.post("/users/{user_id}/api-keys/{key_id}/disable", response_model=schemas.ApiKeyOut)
def disable_user_api_key(user_id: int, key_id: int, payload: SuspendIn, request: Request, db: Session = Depends(get_db),
                         admin: models.User = Depends(require_admin_stop)):
    """Kill switch: disable one key reversibly. From the next request it gets 401 "This API key was disabled by a
    platform admin." Web login or a full-scope admin API key (never your own key or a platform admin's key with a
    key); revoking stays web-only and permanent, enabling again is web-only."""
    user = _get_user_or_404(db, user_id)
    _web_only_for_admin_target(request, admin, user)
    key = _key_or_404(db, user, key_id)
    if key.revoked_at is not None:
        raise HTTPException(status_code=409, detail="This key was already revoked, so there's nothing to disable. Refresh the list.")
    if key.disabled_at is not None:
        raise HTTPException(status_code=409, detail="This key is already disabled. Refresh the list.")
    _key_stop_gate(request, db, admin, "key")
    key.disabled_at, key.disabled_by, key.disabled_reason, key.disabled_via = (
        datetime.now(timezone.utc).replace(tzinfo=None), admin.id, payload.reason, "admin")
    db.commit()
    audit.record(db, admin, "apikey.disable", "api_key", key.id,
                 f"{_via_detail(request)} user_id={user.id} prefix={key.prefix} reason={payload.reason}")
    return key


@router.post("/users/{user_id}/api-keys/{key_id}/enable", response_model=schemas.ApiKeyOut)
def enable_user_api_key(user_id: int, key_id: int, request: Request, db: Session = Depends(get_db),
                        admin: models.User = Depends(require_admin_action)):
    """Lift a key disable (web login only: a stolen admin key can stop things but never undo an admin's hold)."""
    user = _get_user_or_404(db, user_id)
    key = _key_or_404(db, user, key_id)
    if key.disabled_at is None:
        raise HTTPException(status_code=409, detail="This key isn't disabled. Refresh the list.")
    key.disabled_at = key.disabled_by = key.disabled_reason = key.disabled_via = None
    db.commit()
    audit.record(db, admin, "apikey.enable", "api_key", key.id, f"{_via_detail(request)} user_id={user.id} prefix={key.prefix}")
    return key


def _app_admin_out(a: models.App) -> AdminAppOut:
    return AdminAppOut(id=a.id, name=a.name, hostname=f"{a.hostname}.{APP_DOMAIN}", status=a.status,
                       owner_id=a.owner_id, owner_email=a.owner.email, image=a.image, created_at=a.created_at,
                       resources=resources.describe(a), replicas=a.replicas, volume=volumes.out(a), want_db=a.want_db,
                       want_storage=a.want_storage, db_engine=a.db_engine if a.want_db else None,
                       platform_host=f"{a.platform_subdomain}.{APP_DOMAIN}" if a.platform_subdomain else None,
                       custom_domain=a.custom_domain,
                       suspended_via=a.suspended_via if a.status == "suspended" else None,
                       suspended_reason=a.suspended_reason if a.status == "suspended" else None,
                       suspended_at=a.suspended_at if a.status == "suspended" else None)


def _get_app_or_404(db: Session, app_id: int) -> models.App:
    a = db.get(models.App, app_id)
    if a is None or a.deleted_at is not None:
        raise HTTPException(status_code=404, detail="We can't find that app. It may have been deleted. Refresh the list.")
    return a


@router.get("/apps", response_model=List[AdminAppOut])
def list_all_apps(db: Session = Depends(get_db)):
    apps = (
        db.query(models.App).options(joinedload(models.App.owner))
        .filter(models.App.deleted_at.is_(None)).order_by(models.App.id).all()
    )
    return [_app_admin_out(a) for a in apps]


def _held_by(db: Session, a: models.App) -> Optional[str]:
    """'project' / 'user' while a wider suspension still covers this app, whatever put the app itself to sleep: an app
    suspended on its own and then caught in a project or owner suspension must not restart inside it (live e2e
    2026-10-31). Unsuspend the project or user first; the app's own suspension is then lifted separately."""
    p = db.get(models.Project, a.project_id) if a.project_id else None
    if p is not None and p.status == "suspended":
        return "user" if p.suspended_by_user else "project"
    owner = db.get(models.User, p.created_by if p is not None and p.is_personal else a.owner_id) if (
        p is None or p.is_personal) else None
    return "user" if owner is not None and owner.status == "suspended" else None


@router.post("/apps/{app_id}/suspend", response_model=AdminAppOut)
def suspend_app(app_id: int, request: Request, payload: Optional[OptionalSuspendIn] = None, db: Session = Depends(get_db),
                admin: models.User = Depends(require_admin_stop)):
    """Suspend one app on its own (via='admin'): only an app unsuspend brings it back. Prefer suspending the project.
    Web login or a full-scope admin API key (not for an app in a platform admin's personal project); the reason is
    optional here, as before. The reconciler stops the pods on its next tick (up to 15 s)."""
    a = _get_app_or_404(db, app_id)
    proj = db.get(models.Project, a.project_id) if a.project_id else None
    _web_only_for_admin_target(request, admin, _project_personal_owner(db, proj) or (a.owner if proj is None else None),
                               self_check=False)
    _refuse_admin_owned(request, db, proj, a.owner)
    _key_stop_gate(request, db, admin, "app")
    projects.suspend_app_row(a, "admin", admin, payload.reason if payload else None)
    db.commit()
    audit.record(db, admin, "app.suspend", "app", a.id, f"{_via_detail(request)}")
    return _app_admin_out(a)


@router.post("/apps/{app_id}/unsuspend", response_model=AdminAppOut)
def unsuspend_app(app_id: int, request: Request, db: Session = Depends(get_db),
                  admin: models.User = Depends(require_admin_action)):
    """Lift an app's own admin hold (web login only, like every restore: K187)."""
    a = _get_app_or_404(db, app_id)
    if a.status != "suspended":
        raise HTTPException(status_code=409, detail="This app isn't suspended. Refresh the list.")
    held = _held_by(db, a)
    if held:  # another suspension still holds it: lifting just this app would restart it under that suspension
        raise HTTPException(status_code=409, detail=f"This app is stopped because its {held} is suspended. Unsuspend the {held} instead.")
    projects.restore_app_row(a)
    db.commit()
    audit.record(db, admin, "app.unsuspend", "app", a.id, f"{_via_detail(request)}")
    return _app_admin_out(a)


class PlatformHostSet(BaseModel):
    model_config = ConfigDict(extra="forbid")
    subdomain: str = Field(min_length=1, max_length=63)


def _requeue(a: models.App) -> None:
    """Re-render the app's Ingress on the next reconcile (suspended apps stay suspended; they have no Ingress)."""
    if a.status != "suspended":
        a.status = "pending"
        a.reset_retry()


@router.put("/apps/{app_id}/platform-host", response_model=schemas.AppOut)
def set_platform_host(app_id: int, payload: PlatformHostSet, db: Session = Depends(get_db),
                      admin: models.User = Depends(require_admin_action)):
    """Give an app a fixed `<label>.<APP_DOMAIN>` host in addition to its generated one. Covered by the wildcard
    cert, so only an extra Ingress rule is needed (no per-host cert)."""
    a = _get_app_or_404(db, app_id)
    try:
        label = naming.normalize_platform_subdomain(payload.subdomain)
    except naming.PlatformSubdomainError as exc:
        raise HTTPException(status_code=422, detail=str(exc))
    taken = db.query(models.App.id).filter(models.App.platform_subdomain == label, models.App.id != a.id,
                models.App.deleted_at.is_(None)).first()
    if taken is not None:
        raise HTTPException(status_code=409, detail="That subdomain is already assigned to another app.")
    # The label must not equal any live app's generated hostname either: two Ingresses (different namespaces)
    # would claim the same host.
    clash = db.query(models.App.id).filter(models.App.hostname == label, models.App.id != a.id,
                models.App.deleted_at.is_(None)).first()
    if clash is not None:
        raise HTTPException(status_code=409, detail="That subdomain is already in use as another app's address.")
    a.platform_subdomain = label
    _requeue(a)
    try:
        db.commit()
    except IntegrityError:
        db.rollback()
        raise HTTPException(status_code=409, detail="That subdomain is already assigned to another app.")
    audit.record(db, admin, "app.platform_host.set", "app", a.id, f"label={label}")
    from app.routers.apps import _app_out
    return _app_out(a)


@router.delete("/apps/{app_id}/platform-host", response_model=schemas.AppOut)
def clear_platform_host(app_id: int, db: Session = Depends(get_db),
                        admin: models.User = Depends(require_admin_action)):
    a = _get_app_or_404(db, app_id)
    if a.platform_subdomain:
        label = a.platform_subdomain
        a.platform_subdomain = None
        _requeue(a)
        db.commit()
        audit.record(db, admin, "app.platform_host.clear", "app", a.id, f"label={label}")
    from app.routers.apps import _app_out
    return _app_out(a)


def _object_store_or_none(request: Request):
    """The object store, or None when Spaces isn't configured (the immediate quota check then skips storage)."""
    factory = request.app.dependency_overrides.get(get_object_store, get_object_store)
    try:
        return factory()
    except Exception:  # noqa: BLE001
        return None


class AppResourcesPatch(BaseModel):
    """Omitted field = unchanged; explicit null = reset to the platform default."""
    model_config = ConfigDict(extra="forbid")
    cpu_request_m: Optional[int] = Field(default=None, ge=resources.CPU_MIN_M, le=platform_settings.BY_KEY["cpu_limit_max_m"].max)
    cpu_limit_m: Optional[int] = Field(default=None, ge=resources.CPU_MIN_M, le=platform_settings.BY_KEY["cpu_limit_max_m"].max)
    mem_request_mi: Optional[int] = Field(default=None, ge=resources.MEM_MIN_MI, le=platform_settings.BY_KEY["mem_limit_max_mi"].max)
    mem_limit_mi: Optional[int] = Field(default=None, ge=resources.MEM_MIN_MI, le=platform_settings.BY_KEY["mem_limit_max_mi"].max)
    db_max_connections: Optional[int] = Field(
        default=None, ge=config.OVERRIDE_DB_CONNECTIONS_MIN, le=config.OVERRIDE_DB_CONNECTIONS_MAX)
    ephemeral_limit_mi: Optional[int] = Field(
        default=None, ge=config.OVERRIDE_EPHEMERAL_MIN_MI, le=platform_settings.BY_KEY["override_ephemeral_max_mi"].max)
    db_quota_mb: Optional[int] = Field(
        default=None, ge=config.OVERRIDE_DB_QUOTA_MIN_MB, le=platform_settings.BY_KEY["override_db_quota_max_mb"].max)
    storage_quota_mb: Optional[int] = Field(
        default=None, ge=config.OVERRIDE_STORAGE_QUOTA_MIN_MB, le=platform_settings.BY_KEY["override_storage_quota_max_mb"].max)
    image_size_mb: Optional[int] = Field(
        default=None, ge=config.OVERRIDE_IMAGE_SIZE_MIN_MB, le=platform_settings.BY_KEY["override_image_size_max_mb"].max)
    egress_mbit: Optional[int] = Field(
        default=None, ge=config.OVERRIDE_EGRESS_MIN_MBIT, le=platform_settings.BY_KEY["override_egress_max_mbit"].max)
    # Grow-only (Kubernetes PVC expansion); the app must already have a volume. Explicit null is rejected.
    volume_size_gi: Optional[int] = Field(
        default=None, ge=config.OVERRIDE_VOLUME_MIN_GI, le=platform_settings.BY_KEY["override_volume_max_gi"].max)


def _check_ceilings(db: Session, payload: AppResourcesPatch) -> None:
    """The admin-set ceilings (Admin > Settings) are enforced here, not in the schema, so a change applies at once."""
    errs = []
    for f in payload.model_fields_set:
        v = getattr(payload, f)
        key = platform_settings.RESOURCE_CEILINGS.get(f)
        if v is not None and key and v > (cap := platform_settings.get(db, key)):
            errs.append(f"{f} can be at most {cap} {platform_settings.BY_KEY[key].unit} (platform ceiling).")
    if errs:
        raise HTTPException(status_code=422, detail=" ".join(errs))


def _grow_volume(a: models.App, size_gi: Optional[int]) -> bool:
    """Admin volume size override: grow-only, needs an existing volume. True if the size changed."""
    volumes.require_enabled()
    if size_gi is None:
        raise HTTPException(status_code=422, detail="A volume size can't be reset. Volumes only grow.")
    if a.volume_size_gi is None:
        raise HTTPException(status_code=422, detail="This app has no persistent volume. The owner has to add one first.")
    if size_gi < a.volume_size_gi:
        raise HTTPException(status_code=422, detail=f"A volume can't shrink (it is {a.volume_size_gi} GiB). Volumes only grow.")
    changed = size_gi != a.volume_size_gi
    a.volume_size_gi = size_gi
    return changed


def _res_str(a: models.App) -> str:
    return ",".join(f"{f}={getattr(a, f)}" for f in resources.FIELDS)


@router.patch("/apps/{app_id}/resources", response_model=AdminAppOut)
def patch_app_resources(app_id: int, payload: AppResourcesPatch, db: Session = Depends(get_db),
                        admin: models.User = Depends(require_admin_action),
                        mysql_admin_factory=Depends(get_mysql_admin_factory),
                        object_store=Depends(_object_store_or_none)):
    a = _get_app_or_404(db, app_id)
    _check_ceilings(db, payload)
    changes = {f: getattr(payload, f) for f in type(payload).model_fields if f in payload.model_fields_set and f != "volume_size_gi"}
    volume_grown = False
    old_volume = a.volume_size_gi
    if "volume_size_gi" in payload.model_fields_set:
        volume_grown = _grow_volume(a, payload.volume_size_gi)
    new = {f: changes.get(f, getattr(a, f)) for f in resources.FIELDS}
    eff = resources.effective(type("N", (), new), db)  # unclamped check below uses raw merged values
    cpu_req = new["cpu_request_m"] or resources.DEFAULT_CPU_REQUEST_M
    mem_req = new["mem_request_mi"] or resources.DEFAULT_MEM_REQUEST_MI
    if cpu_req > eff["cpu_limit_m"]:
        raise HTTPException(status_code=422, detail="CPU request can't exceed the CPU limit.")
    if mem_req > eff["mem_limit_mi"]:
        raise HTTPException(status_code=422, detail="Memory request can't exceed the memory limit.")
    old = _res_str(a)
    restarts = any(new[f] != getattr(a, f) for f in resources.POD_FIELDS)
    quota_changed = any(new[f] != getattr(a, f) for f in ("db_quota_mb", "storage_quota_mb"))
    conns_changed = new["db_max_connections"] != a.db_max_connections
    for f, v in new.items():
        setattr(a, f, v)
    if (restarts or volume_grown) and a.status != "suspended":  # suspended apps pick this up when unsuspended
        a.status = "pending"  # the reconciler re-renders Deployment + LimitRange + quota, so pods roll
        a.status_detail = None
        a.reset_retry()
    db.commit()
    vol = f",volume_size_gi={old_volume} -> {a.volume_size_gi}" if volume_grown else ""
    audit.record(db, admin, "app.resources", "app", a.id, f"{old} -> {_res_str(a)}{vol}")
    if conns_changed and a.want_db and a.database is not None:
        try:
            want_limit = resources.effective(a)["db_max_connections"]
            mysql_admin_factory(a.database.server).set_user_connection_limit(a.id, want_limit)
            a.database.db_conn_limit_applied = want_limit
            db.commit()
        except Exception as exc:  # noqa: BLE001 - the reconciler sweep re-applies it
            log.warning("app %s: applying db connection limit failed: %s", a.id, type(exc).__name__)
    if quota_changed:  # restore (or revoke) right away instead of at the next poll
        quota.check_app_quota(db, a, mysql_admin_factory=mysql_admin_factory, object_store=object_store)
        db.refresh(a)
    out = _app_admin_out(a)
    out.exceeds_platform_caps = out.resources.exceeds_platform_caps
    out.restarts_app = restarts and a.status != "suspended"
    return out


class ReplicasSet(BaseModel):
    model_config = ConfigDict(extra="forbid")
    replicas: int = Field(ge=1, le=platform_settings.BY_KEY["max_replicas"].max)


@router.put("/apps/{app_id}/replicas", response_model=schemas.AppOut)
def set_replicas(app_id: int, payload: ReplicasSet, db: Session = Depends(get_db),
                 admin: models.User = Depends(require_admin_action)):
    """Set the Deployment replica count. A suspended app stays suspended (scaled to 0) and picks it up on unsuspend."""
    a = _get_app_or_404(db, app_id)
    max_replicas = platform_settings.get(db, "max_replicas")
    if payload.replicas > max_replicas:
        raise HTTPException(status_code=422, detail=f"Replicas can be at most {max_replicas} (platform ceiling).")
    if a.volume_size_gi is not None and payload.replicas > 1:
        raise HTTPException(status_code=409, detail=volumes.REPLICAS_WITH_VOLUME_MSG)
    old = a.replicas
    a.replicas = payload.replicas
    _requeue(a)
    if old != a.replicas:  # shows in the app's events list next to restarts and backup failures
        from app import backups
        now = datetime.now(timezone.utc).replace(tzinfo=None)
        backups._event(db, a.id, int(now.timestamp() * 1000), f"Scaled {old} \u2192 {a.replicas} replicas", now, kind="scaled")
    db.commit()
    audit.record(db, admin, "app.replicas", "app", a.id, f"{old} -> {a.replicas}")
    from app.routers.apps import _app_out
    return _app_out(a)


@router.delete("/apps/{app_id}", status_code=204)
def admin_delete_app(app_id: int, db: Session = Depends(get_db), admin: models.User = Depends(require_admin_action)):
    a = _get_app_or_404(db, app_id)
    a.deleted_at = datetime.now(timezone.utc)
    db.commit()
    audit.record(db, admin, "app.delete", "app", a.id, "by admin")
    return None


AUDIT_EXPORT_MAX = 50_000
_AUDIT_FIELDS = ["id", "at", "actor_email", "action", "target_type", "target_id", "detail"]


def _csv_safe(v) -> str:
    """Neutralise spreadsheet formula injection: cells starting with = + - @ tab or CR get a leading quote."""
    text = "" if v is None else str(v)
    return "'" + text if text[:1] in ("=", "+", "-", "@", "\t", "\r") else text


_EXPORT_BATCH = 1000


def _audit_export_rows(bind, upper_id: int, limit: int):
    """Yield audit rows as plain tuples, newest first, in keyset batches by id. Opens its own session: FastAPI
    0.115 tears down yield-dependency sessions before a StreamingResponse body is sent."""
    from sqlalchemy.orm import sessionmaker

    cols = [getattr(models.AuditLog, k) for k in _AUDIT_FIELDS]
    session = sessionmaker(bind=bind, autoflush=False, expire_on_commit=False)()
    try:
        last, left = upper_id + 1, limit
        while left > 0:
            batch = session.query(*cols).filter(models.AuditLog.id < last).order_by(
                models.AuditLog.id.desc()).limit(min(_EXPORT_BATCH, left)).all()
            if not batch:
                break
            for row in batch:
                yield tuple(row)
            last = batch[-1][0]
            left -= len(batch)
            session.expire_all()
    finally:
        session.close()


def _audit_export_stream(bind, upper_id: int, limit: int, fmt: str):
    if fmt == "json":
        first = True
        for row in _audit_export_rows(bind, upper_id, limit):
            item = {k: (v.isoformat() if k == "at" else v) for k, v in zip(_AUDIT_FIELDS, row)}
            yield ("[\n" if first else ",\n") + json.dumps(item)
            first = False
        yield "\n]" if not first else "[]"
        return
    buf = io.StringIO()
    w = csv.writer(buf)
    w.writerow(_AUDIT_FIELDS)
    for n, row in enumerate(_audit_export_rows(bind, upper_id, limit), 1):
        w.writerow([_csv_safe(v.isoformat() if k == "at" else v) for k, v in zip(_AUDIT_FIELDS, row)])
        if n % 200 == 0:
            yield buf.getvalue()
            buf.seek(0)
            buf.truncate()
    yield buf.getvalue()


@router.get("/audit/export", dependencies=[Depends(require_admin_session)])
def export_audit(format: Literal["csv", "json"] = Query("csv"), db: Session = Depends(get_db),
                 admin: models.User = Depends(require_platform_admin)):
    """Download the audit log (newest first, at most 50,000 rows) as CSV or JSON, streamed."""
    upper = db.query(func.max(models.AuditLog.id)).scalar() or 0
    count = db.query(func.count(models.AuditLog.id)).filter(models.AuditLog.id <= upper).scalar() or 0
    rows = min(count, AUDIT_EXPORT_MAX)
    stamp = datetime.now(timezone.utc).strftime("%Y%m%d")
    # Audited BEFORE streaming (a streamed response can't add it afterwards); not part of this download.
    audit.record(db, admin, "audit.export", "audit", None, f"format={format} rows={rows}")
    media = "application/json" if format == "json" else "text/csv; charset=utf-8"
    return StreamingResponse(_audit_export_stream(db.get_bind(), upper, AUDIT_EXPORT_MAX, format), media_type=media,
                             headers={"Content-Disposition": f'attachment; filename="picopaas-audit-{stamp}.{format}"'})


@router.get("/audit", response_model=List[AuditOut], dependencies=[Depends(require_admin_session)])
def list_audit(limit: int = Query(100, ge=1, le=1000), db: Session = Depends(get_db)):
    return (
        db.query(models.AuditLog)
        .order_by(models.AuditLog.id.desc())
        .limit(limit)
        .all()
    )


@router.patch("/users/{user_id}", response_model=AdminUserOut)
def patch_user(user_id: int, payload: AdminUserPatch, db: Session = Depends(get_db),
               admin: models.User = Depends(require_admin_action)):
    user = _get_user_or_404(db, user_id)  # 404 for missing or deleted users
    if payload.app_limit > platform_settings.get(db, "max_apps_per_admin" if user.is_platform_admin else "max_apps_per_user"):
        raise HTTPException(status_code=422, detail="That's above the platform's per-account app limit.")
    user.app_limit = payload.app_limit
    db.commit()
    audit.record(db, admin, "user.update", "user", user.id, f"app_limit={payload.app_limit}")
    db.refresh(user)
    return _user_out(db, user)


@router.get("/db-servers", response_model=List[DbServerOut])
def list_db_servers(db: Session = Depends(get_db)):
    return [_server_out(db, s) for s in db.query(models.DbServer).order_by(models.DbServer.id).all()]


@router.get("/health")
def admin_health(db: Session = Depends(get_db), kube=Depends(get_kube),
                 mysql_admin_factory=Depends(get_mysql_admin_factory)):
    servers = [_server_out(db, s).model_dump() for s in db.query(models.DbServer).order_by(models.DbServer.id).all()]
    return {**health.build(db, kube, servers, mysql_admin_factory), **health.db_counts(db),
            "backups": backups.health_summary(db), "security_alerts_open": security_alerts.open_count(db)}


def _check_connection(checker, *, engine, host, port, user, password, ca_cert, flavor=DEFAULT_FLAVOR) -> None:
    try:
        checker.check(engine=engine, host=host, port=port, user=user, password=password, ca_cert=ca_cert,
                      flavor=flavor)
    except DbServerCheckError as exc:
        raise HTTPException(status_code=422, detail=str(exc))


@router.post("/db-servers", response_model=DbServerOut, status_code=201)
def create_db_server(payload: DbServerCreate, db: Session = Depends(get_db),
                     admin: models.User = Depends(require_admin_action),
                     checker=Depends(get_db_server_checker)):
    _check_connection(checker, engine=payload.engine, host=payload.host, port=payload.port,
                      user=payload.admin_user, password=payload.admin_password, ca_cert=payload.ca_cert,
                      flavor=payload.flavor)
    server = models.DbServer(
        name=payload.name, host=payload.host, port=payload.port, admin_user=payload.admin_user,
        admin_password_encrypted=crypto.encrypt(payload.admin_password),
        max_databases=payload.max_databases, status="active", ca_cert=payload.ca_cert, engine=payload.engine,
        flavor=payload.flavor,
    )
    db.add(server)
    try:
        db.commit()
    except IntegrityError:
        db.rollback()
        raise HTTPException(status_code=409, detail=f"A database server named \"{payload.name}\" already exists. Pick another name.")
    db.refresh(server)
    audit.record(db, admin, "dbserver.create", "db_server", server.id,
                 f"name={server.name} flavor={server.flavor} max_databases={server.max_databases} ca_cert={'set' if server.ca_cert else 'none'}")
    return _server_out(db, server)


@router.patch("/db-servers/{server_id}", response_model=DbServerOut)
def patch_db_server(server_id: int, payload: DbServerPatch, db: Session = Depends(get_db),
                    admin: models.User = Depends(require_admin_action),
                    checker=Depends(get_db_server_checker)):
    server = db.get(models.DbServer, server_id)
    if server is None:
        raise HTTPException(status_code=404, detail="We can't find that database server. Refresh the list.")
    new_ca = payload.ca_cert if "ca_cert" in payload.model_fields_set else server.ca_cert
    ca_changed = "ca_cert" in payload.model_fields_set and (new_ca or None) != (server.ca_cert or None)
    new_pw = payload.admin_password
    if new_pw is not None or ca_changed:
        # Verify first; nothing is saved (old password and CA stay) unless the server accepts the new settings.
        _check_connection(checker, engine=server.engine, host=server.host, port=server.port, user=server.admin_user,
                          password=new_pw if new_pw is not None else crypto.decrypt(server.admin_password_encrypted),
                          ca_cert=new_ca or None, flavor=payload.flavor or server.flavor)
    if new_pw is not None:
        server.admin_password_encrypted = crypto.encrypt(new_pw)
    if payload.status is not None:
        server.status = payload.status
    if payload.flavor is not None:
        server.flavor = payload.flavor
    if payload.max_databases is not None:
        server.max_databases = payload.max_databases
    if "ca_cert" in payload.model_fields_set:
        server.ca_cert = payload.ca_cert
    db.commit()
    db.refresh(server)
    if new_pw is not None or ca_changed:
        health.invalidate_db_server(server.id)  # drop cached metrics/errors from the old credentials
    changed = sorted(payload.model_fields_set)
    audit.record(db, admin, "dbserver.update", "db_server", server.id,
                 "fields=" + ",".join(changed) + (f" status={payload.status}" if payload.status else "")
                 + (f" flavor={payload.flavor}" if payload.flavor else "")
                 + (" admin_password=changed" if new_pw is not None else ""))
    return _server_out(db, server)


@router.delete("/db-servers/{server_id}", status_code=204)
def delete_db_server(server_id: int, db: Session = Depends(get_db),
                     admin: models.User = Depends(require_admin_action)):
    """Detach a database server. Refused while any app database (including a soft-deleted app's not yet torn down)
    still lives on it."""
    server = db.get(models.DbServer, server_id)
    if server is None:
        raise HTTPException(status_code=404, detail="We can't find that database server. Refresh the list.")
    in_use = db.query(func.count(models.AppDatabase.id)).filter(models.AppDatabase.db_server_id == server.id).scalar() or 0
    if in_use:
        raise HTTPException(status_code=409, detail=(
            f"This server still hosts {in_use} app database(s). Delete those apps (or wait for their teardown) first."))
    name, engine = server.name, server.engine
    db.delete(server)
    db.commit()
    health.invalidate_db_server(server_id)
    audit.record(db, admin, "db_server.delete", "db_server", server_id, f"name={name} engine={engine}")
    return Response(status_code=204)


# --- download a platform database backup ------------------------------------------------------
# The dump holds every account's password hash, every encrypted tenant secret and all audit data, so: browser admin session only
# (no API key, however scoped), the admin's CURRENT password re-entered on each request (same check, throttle and failure
# handling as POST /auth/login), and every request, refusal and link issue is audited. The file is built by the same export Job
# app backups use (app/platform_backup.py "admin download").

class PlatformDownloadIn(BaseModel):
    model_config = ConfigDict(extra="forbid")
    password: str = Field(min_length=1, max_length=1024)


class PlatformDownloadOut(BaseModel):
    export_id: int
    run_id: int  # the backup (platform_backup_runs.id) this was made from; 0 once it has been pruned
    status: Literal["queued", "running", "ready", "failed", "expired"]
    created_at: datetime
    filename: Optional[str] = None
    available_until: Optional[datetime] = None  # while ready
    url: Optional[str] = None  # only from GET .../exports/{id}, while ready: a fresh link of at most 10 minutes
    size_bytes: Optional[int] = None
    error: Optional[str] = None


def _platform_export_out(db: Session, run: models.PlatformBackupRun, runner: Optional[BackupRunner]) -> PlatformDownloadOut:
    state = platform_backup.export_state(run)
    src = platform_backup.source_run(db, run)
    out = PlatformDownloadOut(export_id=run.id, run_id=src.id if src is not None else 0, status=state, created_at=run.created_at,
                              error=run.error if state == "failed" else None)
    if state == "ready":
        out.filename = platform_backup.export_filename(db, run)
        out.available_until = platform_backup.export_available_until(run)
        out.size_bytes = run.bytes_added
        secs = platform_backup.link_seconds(run)
        if runner is not None and secs > 0:  # never a link that outlives the window
            try:
                out.url = runner.presign_export(platform_backup.export_key(run), secs, out.filename)
            except BackupRunnerError:
                raise HTTPException(status_code=503, detail="The download link couldn't be created. Try again in a moment.") from None
    return out


@router.post("/platform-backups/{run_id}/download", response_model=PlatformDownloadOut, status_code=202)
def start_platform_backup_download(run_id: int, payload: PlatformDownloadIn, request: Request, db: Session = Depends(get_db),
                                   admin: models.User = Depends(require_admin_session)):
    """Queue the .sql.gz of one succeeded platform database backup. Needs the admin's current password. 202 then poll."""
    ratelimit.check_login(db, request, admin.email)
    if not verify_password(payload.password, admin.password_hash):
        audit.record(db, admin, "platform_backup.download_refused", "platform", "db", f"run={run_id} reason=wrong_password")
        raise HTTPException(status_code=403, detail="That password is wrong. Enter your own current password to download the platform backup.")
    ratelimit.login_passed(db, request, admin.email)
    src = db.get(models.PlatformBackupRun, run_id)
    if src is None or src.trigger == platform_backup.EXPORT:
        raise HTTPException(status_code=404, detail="We can't find that platform backup.")
    try:
        run, new = platform_backup.enqueue_export(db, src, admin.id)
    except backups.ExportRefused as exc:
        db.rollback()
        audit.record(db, admin, "platform_backup.download_refused", "platform", "db", f"run={run_id} reason={exc.status}")
        headers = {"Retry-After": str(exc.retry_after)} if exc.retry_after else None
        raise HTTPException(status_code=exc.status, detail=str(exc), headers=headers) from None
    db.commit()
    if new:
        audit.record(db, admin, "platform_backup.download", "platform", "db", f"run={src.id} export={run.id}")
    return _platform_export_out(db, run, None)


@router.get("/platform-backups/exports/{export_id}", response_model=PlatformDownloadOut)
def get_platform_backup_download(export_id: int, db: Session = Depends(get_db), admin: models.User = Depends(require_admin_session),
                                 runner: BackupRunner = Depends(get_backup_runner)):
    """Poll an export; when ready, `url` is a fresh presigned link, 10 minutes at most and never past the window (audited as platform_backup.download_link)."""
    run = db.get(models.PlatformBackupRun, export_id)
    if run is None or run.trigger != platform_backup.EXPORT:
        raise HTTPException(status_code=404, detail="We can't find that download.")
    if not platform_backup.owned_by(run, admin.id):  # same answer as an unknown id; older rows have no owner
        audit.record(db, admin, "platform_backup.download_refused", "platform", "db", f"export={run.id} reason=other_admin")
        raise HTTPException(status_code=404, detail="We can't find that download.")
    out = _platform_export_out(db, run, runner)
    if out.url:
        audit.record(db, admin, "platform_backup.download_link", "platform", "db",
                     f"export={run.id} run={out.run_id} expires_in={platform_backup.link_seconds(run)}")
    return out
