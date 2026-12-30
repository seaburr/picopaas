from datetime import datetime
from typing import List, Literal, Optional

from pydantic import BaseModel, ConfigDict, EmailStr, Field, StrictInt, field_validator, model_validator

from app import config, platform_settings, volumes
from app.health_path import DEFAULT_HEALTH_PATH, validate_health_path

from app.env_refs import EnvValidationError, validate_env_key

MASKED_VALUE = "********"

# Containers run non-root with all capabilities dropped, so they can't bind privileged ports (<1024).
PORT_DESC = "Container port, 1024-65535 (non-root containers can't bind privileged ports below 1024)."

# One password policy for register, change-password and admin reset.
PASSWORD_MIN = 8
PASSWORD_MAX = 256


# --- Auth ---

class UserRegister(BaseModel):
    model_config = ConfigDict(extra="forbid")  # unknown fields are rejected, never passed through (PENTEST #12)
    email: EmailStr
    password: str = Field(min_length=PASSWORD_MIN, max_length=PASSWORD_MAX)
    accept_terms: bool

    @field_validator("accept_terms")
    @classmethod
    def _must_accept(cls, v: bool) -> bool:
        if v is not True:
            raise ValueError("Accept the Privacy Policy and Acceptable Use to continue (send accept_terms: true).")
        return v


class UserLogin(BaseModel):
    model_config = ConfigDict(extra="forbid")  # unknown fields are rejected, never passed through (PENTEST #12)
    email: EmailStr
    password: str


class ChangePassword(BaseModel):
    model_config = ConfigDict(extra="forbid")
    current_password: str = Field(max_length=PASSWORD_MAX)
    new_password: str = Field(min_length=PASSWORD_MIN, max_length=PASSWORD_MAX)


class TemporaryPasswordOut(BaseModel):
    temporary_password: str


API_KEY_NAME_MAX = 64


API_KEY_SCOPES = ("read", "full")


class ApiKeyCreate(BaseModel):
    model_config = ConfigDict(extra="forbid")
    name: Optional[str] = None
    # 'full' (default) = everything the account can do; 'read' = read-only (safe methods only). Two tiers (Chas).
    scope: Literal["read", "full"] = "full"

    @field_validator("name")
    @classmethod
    def _clean_name(cls, v):
        if v is None:
            return None
        v = v.strip()
        if not v:
            return None
        if len(v) > API_KEY_NAME_MAX:
            raise ValueError(f"Name must be {API_KEY_NAME_MAX} characters or fewer.")
        if not v.isprintable():
            raise ValueError("Name can only contain printable characters.")
        return v


class ApiKeyCreateOut(BaseModel):
    """Returned only once, at creation time — the raw key is never stored or shown again."""

    id: int
    key: str
    prefix: str
    name: Optional[str] = None
    scope: str = "full"
    created_at: datetime


class ApiKeyOut(BaseModel):
    model_config = ConfigDict(from_attributes=True)

    id: int
    prefix: str
    name: Optional[str] = None
    scope: str = "full"
    created_at: datetime
    last_used_at: Optional[datetime] = None
    revoked_at: Optional[datetime] = None
    disabled_at: Optional[datetime] = None  # an admin disabled it (reversible); 401 until re-enabled
    disabled_reason: Optional[str] = None


_TZ_CACHE: Optional[frozenset] = None


def _tz_names() -> frozenset:
    global _TZ_CACHE
    if _TZ_CACHE is None:
        from zoneinfo import available_timezones
        _TZ_CACHE = frozenset(available_timezones()) | {"UTC"}
    return _TZ_CACHE


class UserOut(BaseModel):
    model_config = ConfigDict(from_attributes=True)

    id: int
    email: EmailStr
    role: str
    app_limit: int
    status: str
    created_at: datetime
    must_change_password: bool = False
    timezone: Optional[str] = None
    theme: Literal["dark", "light"] = "dark"
    onboarding_dismissed: bool = False


class ProfileUpdate(BaseModel):
    """Omitted field = unchanged. timezone: explicit null = use the browser's. theme: 'dark' | 'light' (not nullable)."""
    model_config = ConfigDict(extra="forbid")
    timezone: Optional[str] = None
    theme: Optional[Literal["dark", "light"]] = None
    onboarding_dismissed: Optional[bool] = None

    @model_validator(mode="after")
    def _theme_not_null(self):
        if "theme" in self.model_fields_set and self.theme is None:
            raise ValueError("theme must be dark or light")
        if "onboarding_dismissed" in self.model_fields_set and self.onboarding_dismissed is None:
            raise ValueError("onboarding_dismissed must be true or false")
        return self

    @field_validator("timezone")
    @classmethod
    def _validate_tz(cls, v: Optional[str]) -> Optional[str]:
        if v is None:
            return None
        if v not in _tz_names():
            raise ValueError("Unknown timezone")
        return v


class Features(BaseModel):
    databases: bool
    storage: bool
    volumes: bool = False  # persistent volumes enabled (VOLUMES_ENABLED); hide the volume option when false
    kaisen: bool = False  # Kaisen (Preview) is on: KAISEN_ENABLED and the admin setting kaisen_enabled
    db_engines: List[str] = []  # engines with free capacity now: a subset of ["mysql", "pg"], for the deploy form's engine picker


class ResourceControl(BaseModel):
    """One owner slider. value = what runs now (min(owner, max)); owner = the owner's own choice (null = full ceiling);
    min = lowest allowed (config floor, never above max); max = the ceiling (platform default or admin override)."""
    value: int
    owner: Optional[int] = None
    min: int
    max: int


OWNER_RESOURCE_FIELDS = ("cpu_limit_m", "mem_limit_mi", "ephemeral_limit_mi", "storage_quota_mb")


class OwnerResources(BaseModel):
    """Owner-chosen resources. Omitted = unchanged; explicit null = back to the full ceiling. Range checks (which depend on
    the app's ceilings) happen in the router and give a 422 naming the allowed range."""
    model_config = ConfigDict(extra="forbid")
    cpu_limit_m: Optional[StrictInt] = None
    mem_limit_mi: Optional[StrictInt] = None
    ephemeral_limit_mi: Optional[StrictInt] = None
    storage_quota_mb: Optional[StrictInt] = None


class LimitOverride(BaseModel):
    cpu_min_m: int
    cpu_max_m: int
    mem_min_mi: int
    mem_max_mi: int


class Limits(BaseModel):
    cpu_limit_m: int
    mem_limit_mi: int
    cpu_request_m: int
    mem_request_mi: int
    image_mb: int
    db_mb: int
    bucket_mb: int
    ephemeral_mi: int
    egress_mbit: int = 20
    volume_max_gi: int = 1  # per-app volume size ceiling for users (admins can grant more)
    volume_default_gi: int = 1
    volume_override_max_gi: int = 10  # admin ceiling (grow-only override)
    volume_default_mount_path: str = "/data"
    override: LimitOverride
    # Owner sliders for the new-app form (no admin override yet): value = max = the platform default, owner = null.
    owner_controls: Optional[dict[str, ResourceControl]] = None


class MeOut(UserOut):
    max_apps: int
    app_limit_effective: int
    features: Features
    limits: Limits


# --- Env vars ---

class EnvVarIn(BaseModel):
    model_config = ConfigDict(extra="forbid")  # unknown fields are rejected, never passed through (PENTEST #12)
    key: str = Field(max_length=255)
    value: str
    is_secret: bool = False
    undecryptable: bool = Field(default=False, exclude=True)  # echoed back from EnvVarOut; ignored

    @field_validator("key")
    @classmethod
    def _validate_key(cls, v: str) -> str:
        try:
            validate_env_key(v)
        except EnvValidationError as exc:
            raise ValueError(str(exc)) from exc
        return v

    @field_validator("value")
    @classmethod
    def _validate_value_size(cls, v: str) -> str:
        n = len(v.encode("utf-8"))
        if n > config.ENV_VALUE_MAX_BYTES:
            raise ValueError(
                f"This value is {n} bytes; an env var value can be at most {config.ENV_VALUE_MAX_BYTES // 1024} KiB. "
                "Put large files in the app's bucket or image instead.")
        return v


class EnvVarOut(BaseModel):
    key: str
    value: str
    is_secret: bool
    undecryptable: bool = False  # stored ciphertext unreadable (platform key changed); re-enter the value


# --- Apps ---

class VolumeIn(BaseModel):
    """Request a persistent volume. Omitted fields: size_gi = 1, mount_path = /data."""
    model_config = ConfigDict(extra="forbid")
    size_gi: Optional[int] = Field(default=None, ge=1, le=platform_settings.BY_KEY["override_volume_max_gi"].max)  # real ceiling: volumes.apply_request
    mount_path: Optional[str] = Field(default=None, max_length=volumes.MOUNT_PATH_MAX)

    @field_validator("mount_path")
    @classmethod
    def _validate_mount_path(cls, v: Optional[str]) -> Optional[str]:
        return None if v is None else volumes.validate_mount_path(v)


class VolumeOut(BaseModel):
    size_gi: int
    mount_path: str
    phase: Optional[str] = None  # PVC phase: Pending | Bound (null until the first deploy applied it)


class AppCreate(BaseModel):
    model_config = ConfigDict(extra="forbid")  # unknown fields are rejected, never passed through (PENTEST #12)
    name: str = Field(min_length=1, max_length=255)
    image: str = Field(min_length=1, max_length=512)
    port: int = Field(ge=1024, le=65535, description=PORT_DESC)
    want_db: bool = False
    db_engine: Literal["mysql", "pg"] = "mysql"  # which engine hosts the database when want_db (immutable later)
    want_storage: bool = False
    allow_sensitive_paths: bool = False
    env: List[EnvVarIn] = Field(default_factory=list)
    health_check_enabled: bool = False
    health_check_path: str = Field(default=DEFAULT_HEALTH_PATH, max_length=255)
    health_check_timeout_seconds: Optional[int] = Field(
        default=None, ge=config.HEALTH_TIMEOUT_MIN_S, le=config.HEALTH_TIMEOUT_MAX_S)
    auto_update: bool = True
    volume: Optional[VolumeIn] = None  # needs VOLUMES_ENABLED (else 422)
    resources: Optional[OwnerResources] = None  # sliders below the platform default; omitted/null fields = full default
    project_id: Optional[int] = None  # default: the caller's personal project

    @field_validator("health_check_path")
    @classmethod
    def _validate_path(cls, v: str) -> str:
        return validate_health_path(v)


class AppUpdate(BaseModel):
    model_config = ConfigDict(extra="forbid")  # unknown fields are rejected, never passed through (PENTEST #12)
    name: Optional[str] = Field(default=None, min_length=1, max_length=255)
    image: Optional[str] = Field(default=None, min_length=1, max_length=512)
    port: Optional[int] = Field(default=None, ge=1024, le=65535, description=PORT_DESC)
    env: Optional[List[EnvVarIn]] = None
    health_check_enabled: Optional[bool] = None
    health_check_path: Optional[str] = Field(default=None, max_length=255)
    # Omit = unchanged; explicit null = back to the default timeouts.
    health_check_timeout_seconds: Optional[int] = Field(
        default=None, ge=config.HEALTH_TIMEOUT_MIN_S, le=config.HEALTH_TIMEOUT_MAX_S)
    auto_update: Optional[bool] = None
    allow_sensitive_paths: Optional[bool] = None
    # Omit = unchanged. Adds a volume, or grows it / changes its mount path. Explicit null is rejected (no detaching).
    volume: Optional[VolumeIn] = None
    # Omit = unchanged. Inside, omit = unchanged, explicit null = back to the full ceiling.
    resources: Optional[OwnerResources] = None

    @field_validator("health_check_path")
    @classmethod
    def _validate_path(cls, v: Optional[str]) -> Optional[str]:
        return None if v is None else validate_health_path(v)


class ResourcesOut(BaseModel):
    cpu_request_m: int
    cpu_limit_m: int
    mem_request_mi: int
    mem_limit_mi: int
    ephemeral_limit_mi: int
    db_max_connections: int
    db_quota_mb: int
    storage_quota_mb: int
    image_size_mb: int
    egress_mbit: int
    overridden: bool = False
    exceeds_platform_caps: bool = False
    defaults: Optional[dict[str, int]] = None  # platform default of every overridable field (for this app's engine)
    # Owner sliders keyed cpu_limit_m / mem_limit_mi / ephemeral_limit_mi / storage_quota_mb (null for storage_quota_mb
    # when the app has no bucket). The flat fields above are the EFFECTIVE values (min(owner, ceiling)).
    controls: Optional[dict[str, Optional[ResourceControl]]] = None
    # RAW admin override columns for every overridable field (null = platform default). Admin dialogs prefill from this.
    admin_values: Optional[dict[str, Optional[int]]] = None


class UsageOut(BaseModel):
    size_bytes: int
    limit_bytes: int
    over_quota: bool


class AppQuotaOut(BaseModel):
    """Last polled usage (stored rows, no live calls). null = the app has no such resource yet."""
    db: Optional[UsageOut] = None
    storage: Optional[UsageOut] = None
    volume: Optional[UsageOut] = None  # measured (df of the mount, at most ~15 min old); null = no volume or not measured yet


class AppEventOut(BaseModel):
    model_config = ConfigDict(from_attributes=True)

    id: Optional[int] = None
    dismissed_at: Optional[datetime] = None  # set when the owner dismissed this alert; a new occurrence is a new event
    at: datetime
    kind: str  # disk | evicted | oom | crashed | backup_failed | restore | scaled
    message: str


class ImageVersionOut(BaseModel):
    digest: str
    image_ref: str
    created_at: datetime
    current: bool = False


class RollbackRequest(BaseModel):
    model_config = ConfigDict(extra="forbid")  # keep the "forbid everywhere" invariant (pentest NEW-1)
    digest: str = Field(min_length=1, max_length=80)


class CustomDomainSet(BaseModel):
    model_config = ConfigDict(extra="forbid")
    host: str = Field(min_length=1, max_length=255)


class CustomDomainOut(BaseModel):
    """Status + the exact DNS records the user must create (shown in the UI)."""
    host: str
    status: str  # pending | active | error
    verified_at: Optional[datetime] = None
    error: Optional[str] = None
    challenge_host: str  # add a TXT here...
    challenge_token: str  # ...with this value (ownership proof)
    cname_target: str  # and a CNAME from `host` to this (points the domain at the platform LB)


class AppOut(BaseModel):
    id: int
    owner_id: int
    project_id: Optional[int] = None
    kaisen_build_id: Optional[int] = None  # set when the app was deployed from a Kaisen build
    name: str
    hostname: str
    image: str
    image_digest: Optional[str] = None
    auto_update: bool = True
    image_checked_at: Optional[datetime] = None
    image_update_error: Optional[str] = None  # null once dismissed, until a different error is recorded
    running_since: Optional[datetime] = None  # GET /apps/{id} only: start of the longest-running current pod (null when none runs); a timestamp, not a duration, so the ETag stays stable
    port: int
    want_db: bool
    db_engine: str = "mysql"
    want_storage: bool
    allow_sensitive_paths: bool = False
    health_check_enabled: bool = False
    health_check_path: str = DEFAULT_HEALTH_PATH
    health_check_timeout_seconds: Optional[int] = None
    replicas: int = 1
    volume: Optional[VolumeOut] = None
    status: str  # pending | deploying | running | error | suspended | sleeping (owner scaled it to zero pods)
    sleeping: bool = False  # true from the moment Sleep is accepted until Wake; status shows "sleeping" once applied
    updating: bool = False  # queued/deploying while an earlier version still serves (no volume); status is unchanged
    status_detail: Optional[str] = None
    status_reason: Optional[str] = None  # machine code for status=error (image_pull, crash_loop, oom, not_ready, quota, ...)
    retry_at: Optional[datetime] = None  # when an errored app will next be retried (null = not retrying)
    created_at: datetime
    last_event: Optional[AppEventOut] = None  # newest restart event, only if under 24h old
    resources: Optional[ResourcesOut] = None
    quota: AppQuotaOut = Field(default_factory=AppQuotaOut)
    custom_domain: Optional[CustomDomainOut] = None
    platform_subdomain: Optional[str] = None  # admin-assigned fixed label under the platform domain
    platform_host: Optional[str] = None  # ...and its full host, e.g. blog.<APP_DOMAIN>
    env: List[EnvVarOut] = Field(default_factory=list)
