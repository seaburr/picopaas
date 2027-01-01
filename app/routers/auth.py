from datetime import datetime, timezone

from fastapi import APIRouter, Depends, HTTPException, Request, Response
from sqlalchemy import func
from sqlalchemy.exc import IntegrityError
from sqlalchemy.orm import Session

from app import audit, http_cache, models, projects, schemas
from app import config, platform_settings, ratelimit, resources
from app.providers import cloud
from app.config import (
    DEFAULT_CPU_REQUEST_M,
    DEFAULT_MEM_REQUEST_MI,
    JWT_EXPIRE_DAYS,
    SESSION_COOKIE_NAME,
    SESSION_COOKIE_SECURE,
)
from app.db import get_db
from app.dependencies import get_current_user
from app.security import create_access_token, hash_password, verify_password

router = APIRouter(prefix="/auth", tags=["auth"])

def _default_app_limit(db: Session) -> int:
    return platform_settings.get(db, "default_app_limit")


_SESSION_MAX_AGE = JWT_EXPIRE_DAYS * 24 * 60 * 60


def set_session_cookie(response: Response, user_id: int, password_hash: str) -> None:
    token = create_access_token(user_id, password_hash)
    response.set_cookie(
        key=SESSION_COOKIE_NAME,
        value=token,
        httponly=True,
        secure=SESSION_COOKIE_SECURE,
        samesite="lax",
        max_age=_SESSION_MAX_AGE,
    )


def _try_insert(db: Session, email: str, password: str, first: bool,
                terms_accepted: bool = False) -> models.User:
    user = models.User(
        email=email.lower(),
        password_hash=hash_password(password),
        role="platform_admin" if first else "user",
        status="active" if first else "pending",
        app_limit=_default_app_limit(db),
        terms_accepted_at=datetime.now(timezone.utc).replace(tzinfo=None) if terms_accepted else None,
    )
    db.add(user)
    if first:
        # Singleton row with a fixed PK: only one transaction can ever insert it.
        db.add(models.PlatformInit(id=1))
    try:
        db.flush()  # assigns user.id (duplicate email raises here)
        projects.create_personal_project(db, user)
        db.commit()
    except IntegrityError:
        db.rollback()
        raise
    return user


class DuplicateEmail(Exception):
    """The email is already taken. Never surfaced to the caller as such (see register)."""


def create_user(db: Session, email: str, password: str, first_hint: bool = None,
                terms_accepted: bool = False) -> models.User:
    """Create a user; only the one that wins the platform_init insert becomes platform_admin."""
    first = (db.query(models.User).count() == 0) if first_hint is None else first_hint
    try:
        return _try_insert(db, email, password, first, terms_accepted)
    except IntegrityError:
        if not first:
            raise DuplicateEmail()
    # Lost the first-user race (or duplicate email): retry as a normal pending user.
    try:
        return _try_insert(db, email, password, False, terms_accepted)
    except IntegrityError:
        raise DuplicateEmail()


@router.post("/register", response_model=schemas.UserOut, status_code=201)
def register(payload: schemas.UserRegister, request: Request, response: Response, db: Session = Depends(get_db)):
    ratelimit.check_register(db, request)
    try:
        user = create_user(db, payload.email, payload.password, terms_accepted=True)
    except DuplicateEmail:
        # Enumeration-safe: answer exactly like a fresh pending signup (201, same body shape, a session cookie)
        # so the response never reveals that the address has an account. We send no email, so there is nobody
        # to notify; the existing owner just logs in with their own password. The cookie names user 0, which
        # never exists, so it authenticates nobody (a later /auth/me is 401, the page falls back to login).
        top = db.query(func.max(models.User.id)).scalar() or 0
        audit.record(db, None, "user.register_duplicate", "user", None, "email already in use",
                     actor_email=payload.email.lower()[:255])
        set_session_cookie(response, 0, _DUMMY_HASH)
        return schemas.UserOut(
            id=top + 1, email=payload.email.lower(), role="user", app_limit=_default_app_limit(db),
            status="pending", created_at=datetime.now(timezone.utc).replace(tzinfo=None),
        )
    db.refresh(user)
    audit.record(db, user, "user.register", "user", user.id, f"status={user.status}")
    set_session_cookie(response, user.id, user.password_hash)
    return user


_DUMMY_HASH = hash_password("not-a-real-account-password")
REJECTED_MESSAGE = "Your access request wasn't approved. Contact the platform administrator if you think this is a mistake."


@router.post("/login", response_model=schemas.UserOut)
def login(payload: schemas.UserLogin, request: Request, response: Response, db: Session = Depends(get_db)):
    ratelimit.check_login(db, request, payload.email)
    user = db.query(models.User).filter(models.User.email == payload.email.lower()).first()
    # Always run one bcrypt check (against a dummy hash when there is no usable account) so response time doesn't
    # reveal whether an email has an account.
    gone = user is None or user.status == "deleted"
    pw_ok = verify_password(payload.password, _DUMMY_HASH if gone else user.password_hash)
    if gone or not pw_ok:
        audit.record(db, None, "login.failed", "user", user.id if user else None,
                     "invalid credentials", actor_email=payload.email.lower()[:255])
        raise HTTPException(
            status_code=401,
            detail="Email or password is wrong. Try again, or ask an administrator to reset your password.",
        )
    ratelimit.login_passed(db, request, payload.email)
    if user.status == "rejected":  # said only after the password verified, so it can't be used to probe emails
        audit.record(db, None, "login.rejected", "user", user.id, "rejected user logged in", actor_email=user.email[:255])
        raise HTTPException(status_code=403, detail=REJECTED_MESSAGE)
    set_session_cookie(response, user.id, user.password_hash)
    return user


@router.post("/logout", status_code=204)
def logout(response: Response):
    response.delete_cookie(SESSION_COOKIE_NAME, path="/", secure=SESSION_COOKIE_SECURE, httponly=True, samesite="lax")
    response.headers["Clear-Site-Data"] = '"cache"'  # drop cached private (ETag) bodies; nothing else
    return None


def _available_db_engines(db: Session) -> list[str]:
    """Engines a new app database could land on now: each engine with an 'active' DbServer that has a
    free slot (draining/full don't count). A subset of ["mysql", "pg"], same order."""
    from app.db_placement import engines_with_capacity

    return engines_with_capacity(db)


@router.get("/me", response_model=schemas.MeOut)
def me(request: Request, current_user: models.User = Depends(get_current_user), db: Session = Depends(get_db)):
    return http_cache.conditional_json(request, current_user.id, _me_out(current_user, db))


@router.patch("/me", response_model=schemas.MeOut)
def update_me(
    payload: schemas.ProfileUpdate,
    current_user: models.User = Depends(get_current_user),
    db: Session = Depends(get_db),
):
    """Self-service profile change: display timezone (null = browser's) and theme (dark | light). Omitted = unchanged."""
    sent = payload.model_fields_set
    if "timezone" in sent:
        current_user.timezone = payload.timezone
    if "theme" in sent:
        current_user.theme = payload.theme
    if "onboarding_dismissed" in sent:
        current_user.onboarding_dismissed = payload.onboarding_dismissed
    db.commit()
    audit.record(db, current_user, "user.update_profile", "user", current_user.id,
                 f"timezone={current_user.timezone} theme={current_user.theme} "
                 f"onboarding_dismissed={current_user.onboarding_dismissed}")
    return _me_out(current_user, db)


def _me_out(current_user: models.User, db: Session) -> schemas.MeOut:
    out = schemas.UserOut.model_validate(current_user).model_dump()
    db_engines = _available_db_engines(db)
    return schemas.MeOut(
        **out,
        max_apps=platform_settings.get(db, "max_apps_per_admin" if current_user.is_platform_admin else "max_apps_per_user"),
        app_limit_effective=resources.effective_app_limit(current_user),
        features=schemas.Features(
            databases=bool(db_engines),
            storage=cloud.storage_configured(),
            volumes=config.VOLUMES_ENABLED,
            kaisen=platform_settings.kaisen_on(db),
            db_engines=db_engines,
        ),
        limits=schemas.Limits(
            cpu_limit_m=platform_settings.get(db, "default_cpu_limit_m"),
            mem_limit_mi=platform_settings.get(db, "default_mem_limit_mi"),
            cpu_request_m=DEFAULT_CPU_REQUEST_M,
            mem_request_mi=DEFAULT_MEM_REQUEST_MI,
            image_mb=platform_settings.get(db, "default_image_size_mb"),
            db_mb=platform_settings.get(db, "default_db_quota_mb"),
            bucket_mb=platform_settings.get(db, "default_storage_quota_mb"),
            ephemeral_mi=platform_settings.get(db, "default_ephemeral_mi"),
            egress_mbit=platform_settings.get(db, "default_egress_mbit"),
            volume_max_gi=platform_settings.effective_volume_max_gi(db),
            volume_default_gi=config.VOLUME_DEFAULT_GI,
            volume_override_max_gi=platform_settings.get(db, "override_volume_max_gi"),
            volume_default_mount_path=config.VOLUME_DEFAULT_MOUNT_PATH,
            override=schemas.LimitOverride(
                cpu_min_m=resources.CPU_MIN_M, cpu_max_m=platform_settings.get(db, "cpu_limit_max_m"),
                mem_min_mi=resources.MEM_MIN_MI, mem_max_mi=platform_settings.get(db, "mem_limit_max_mi"),
            ),
            owner_controls=_new_app_controls(db),
        ),
    )


def _new_app_controls(db: Session) -> dict:
    """Slider ranges for the new-app form: no admin override exists yet, so max is the platform default."""
    proto = type("NewApp", (), {"want_storage": True})
    return resources.controls(proto, db)


@router.post("/change-password", status_code=204)
def change_password(
    payload: schemas.ChangePassword,
    request: Request,
    db: Session = Depends(get_db),
    current_user: models.User = Depends(get_current_user),
):
    """Works for pending/suspended users too (they can still log in); needs the current password. Every other session
    of the account ends; the one that asks goes on with a new cookie."""
    if not verify_password(payload.current_password, current_user.password_hash):
        raise HTTPException(status_code=400, detail="Your current password is wrong. Check it and try again.")
    if payload.new_password == payload.current_password:
        raise HTTPException(status_code=422, detail="Choose a new password that is different from your current one.")
    current_user.password_hash = hash_password(payload.new_password)
    current_user.must_change_password = False
    db.commit()
    audit.record(db, current_user, "user.change_password", "user", current_user.id)
    response = Response(status_code=204)
    if request.state.auth_via == "cookie":
        set_session_cookie(response, current_user.id, current_user.password_hash)
    return response
