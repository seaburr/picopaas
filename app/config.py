"""Environment-driven settings.

Everything here is read from the process environment at import time. There is
no config file: the platform runs in containers where env vars are how
secrets and per-environment values (DB URL, signing keys) are supplied.

`ENVIRONMENT` defaults to "dev", which is the only environment allowed to run
without an explicit FERNET_KEY (SECRET_KEY is derived from it unless set). Anywhere else (staging,
production, CI-that-pretends-to-be-prod) those must be set or the app refuses
to start.
"""
import base64
import hashlib
import hmac
import logging
import os
import re

ENVIRONMENT = os.environ.get("ENVIRONMENT", "dev")
IS_DEV = ENVIRONMENT == "dev"
# K174 dev guard (app/db_locking.py): raises when a locking read follows a plain SELECT in one transaction. Dev only, never production.
K174_GUARD = IS_DEV and os.environ.get("K174_GUARD") == "1"

# Which cloud's providers app/providers/cloud.py builds (docs/PORTABILITY_PLAN.md). Default keeps today's DigitalOcean.
CLOUD_PROVIDERS = ("digitalocean", "aws", "gcp", "generic")


def validate_cloud_provider(value: str) -> str:
    """Return the normalised provider name or raise ValueError (so a typo fails at startup, not at first use)."""
    name = (value or "").strip().lower()
    if name not in CLOUD_PROVIDERS:
        raise ValueError(f"CLOUD_PROVIDER must be one of {', '.join(CLOUD_PROVIDERS)} (got {value!r})")
    return name


CLOUD_PROVIDER = validate_cloud_provider(os.environ.get("CLOUD_PROVIDER", "digitalocean"))


# CIDRs the tenant "internet" egress rule ALWAYS excludes (docs/PORTABILITY_PLAN.md, isolation). The defaults are the
# RFC1918 + link-local ranges (169.254.0.0/16 covers cloud metadata); on DOKS the pod/service CIDRs 10.244/16 and
# 10.245/16 sit inside 10.0.0.0/8. TENANT_EXTRA_PRIVATE_CIDRS / TENANT_EXTRA_RESERVED_CIDRS (comma-separated IPv4)
# can only ADD ranges (e.g. an AWS/GCP VPC outside RFC1918); they can never remove a default.
DEFAULT_TENANT_PRIVATE_CIDRS = ("10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "169.254.0.0/16")
# Non-routable / special-use ranges that never hold a legitimate public destination (kept separate from the private
# list because the reconciler uses the private list to detect VPC-private storage IPs).
DEFAULT_TENANT_RESERVED_CIDRS = ("0.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "192.0.0.0/24", "198.18.0.0/15",
                                 "224.0.0.0/4", "240.0.0.0/4")


def parse_extra_cidrs(name: str, raw: str | None) -> list[str]:
    """Comma-separated IPv4 networks from env var `name`; unset/blank = none. Invalid = ValueError at startup.

    IPv4 only and never /0: the egress rule is `0.0.0.0/0 except [...]`, and Kubernetes rejects an `except` that is not
    inside the base block.
    """
    import ipaddress

    out: list[str] = []
    for part in (raw or "").split(","):
        part = part.strip()
        if not part:
            continue
        try:
            net = ipaddress.ip_network(part)
        except ValueError as exc:
            raise ValueError(f"{name} has an invalid network {part!r}: {exc}") from exc
        if net.version != 4 or net.prefixlen == 0:
            raise ValueError(f"{name} has an invalid network {part!r}: must be IPv4 and not /0")
        out.append(part)
    return out


def merge_cidrs(defaults: tuple[str, ...], extra: list[str]) -> list[str]:
    """Defaults first (always present), then extras not already listed."""
    return list(defaults) + [c for c in dict.fromkeys(extra) if c not in defaults]


TENANT_PRIVATE_CIDRS = merge_cidrs(DEFAULT_TENANT_PRIVATE_CIDRS, parse_extra_cidrs(
    "TENANT_EXTRA_PRIVATE_CIDRS", os.environ.get("TENANT_EXTRA_PRIVATE_CIDRS")))
TENANT_RESERVED_CIDRS = merge_cidrs(DEFAULT_TENANT_RESERVED_CIDRS, parse_extra_cidrs(
    "TENANT_EXTRA_RESERVED_CIDRS", os.environ.get("TENANT_EXTRA_RESERVED_CIDRS")))


def object_store_access_key_id() -> str:
    """OBJECT_STORE_ACCESS_KEY_ID, falling back to the original SPACES_ACCESS_KEY_ID. Read at call time."""
    return os.environ.get("OBJECT_STORE_ACCESS_KEY_ID") or os.environ.get("SPACES_ACCESS_KEY_ID", "")


def object_store_secret_access_key() -> str:
    """OBJECT_STORE_SECRET_ACCESS_KEY, falling back to the original SPACES_SECRET_ACCESS_KEY. Read at call time."""
    return os.environ.get("OBJECT_STORE_SECRET_ACCESS_KEY") or os.environ.get("SPACES_SECRET_ACCESS_KEY", "")

DATABASE_URL = os.environ.get("DATABASE_URL", "sqlite:///./data/picopaas.db")
# Platform DB connection pool (per process; ignored for SQLite). Budget: DB_POOL_SIZE + DB_MAX_OVERFLOW connections
# per API replica, times replicas (plus one pinned GET_LOCK connection each and rollout surge), must stay well under
# the MySQL server's max_connections, which tenant app users may share.
DB_POOL_SIZE = int(os.environ.get("DB_POOL_SIZE", "5"))
DB_MAX_OVERFLOW = int(os.environ.get("DB_MAX_OVERFLOW", "5"))
DB_POOL_TIMEOUT = int(os.environ.get("DB_POOL_TIMEOUT", "10"))  # seconds to wait for a free connection
DB_POOL_RECYCLE = int(os.environ.get("DB_POOL_RECYCLE", "1800"))  # seconds; below the server's wait_timeout

# Insecure, fixed values used only when ENVIRONMENT=dev and nothing else is
# configured (local dev, tests). Never used outside of IS_DEV.
_DEV_SECRET_KEY = "dev-insecure-secret-key-do-not-use-outside-dev"
# Derived rather than a literal so secret scanners have nothing key-shaped to flag.
_DEV_FERNET_KEY = base64.urlsafe_b64encode(hashlib.sha256(_DEV_SECRET_KEY.encode()).digest()).decode()


def _required_outside_dev(env_var: str, dev_default: str) -> str:
    value = os.environ.get(env_var)
    if value:
        return value
    if IS_DEV:
        return dev_default
    raise RuntimeError(
        f"{env_var} must be set when ENVIRONMENT != 'dev' (current: {ENVIRONMENT!r})"
    )


# The secret-less image-processing pod (python -m app.imgproc, docs/design/kaisen.md 16.8 R1) imports this module but
# holds no key and never encrypts anything: KAISEN_IMGPROC_ROLE=1 lets it start without FERNET_KEY (the placeholder is the
# public dev value, not a secret).
KAISEN_IMGPROC_ROLE = os.environ.get("KAISEN_IMGPROC_ROLE", "") == "1"
FERNET_KEY = _required_outside_dev("FERNET_KEY", _DEV_FERNET_KEY) if not KAISEN_IMGPROC_ROLE else _DEV_FERNET_KEY


def derive_secret_key(fernet_key: str) -> str:
    """JWT/HMAC signing key derived from the one platform key: hmac-sha256(FERNET_KEY, label), hex."""
    return hmac.new(fernet_key.encode(), b"picopaas-jwt-signing-v1", hashlib.sha256).hexdigest()


# FERNET_KEY is the only required secret. SECRET_KEY is derived from it unless set explicitly (back-compat).
# Rotating FERNET_KEY therefore also rotates JWT signing (everyone is logged out).
if os.environ.get("SECRET_KEY"):
    SECRET_KEY = os.environ["SECRET_KEY"]
elif os.environ.get("FERNET_KEY"):
    SECRET_KEY = derive_secret_key(FERNET_KEY)
else:
    SECRET_KEY = _DEV_SECRET_KEY  # dev only: FERNET_KEY already enforced above

# Comma-separated older Fernet keys, tried for decryption after FERNET_KEY (key rotation; see crypto.rotate_all).
FERNET_KEYS_PREVIOUS = tuple(k.strip() for k in os.environ.get("FERNET_KEYS_PREVIOUS", "").split(",") if k.strip())

JWT_ALGORITHM = "HS256"
JWT_EXPIRE_DAYS = 7

# When "1", MySQLAdminClient talks to picopaas_ops stored procedures (deploy/mysql initdb) instead
# of issuing CREATE/GRANT/DROP directly. Required for the in-cluster picopaas_admin user (issue #1);
# leave unset for managed MySQL where the admin user holds real privileges.
MYSQL_ADMIN_USE_PROCEDURES = os.environ.get("MYSQL_ADMIN_USE_PROCEDURES") == "1"

# Path to a CA bundle for TLS to tenant MySQL servers (DO managed MySQL requires TLS). Empty = no TLS.
MYSQL_SSL_CA = os.environ.get("MYSQL_SSL_CA", "")

DEFAULT_APP_LIMIT = 1
API_KEY_PREFIX = "pp_sk_"

# Optional break-glass key (app/routers/root.py). When set, `POST /root/admin-reset` with `Authorization: Bearer <key>`
# gives a platform admin a new temporary password without a login or cluster access. Unset (the default): the route is
# 404. A short key is refused at startup, because this key alone is enough to take over an administrator account.
ROOT_MANAGEMENT_KEY_MIN = 32
ROOT_MANAGEMENT_KEY = os.environ.get("ROOT_MANAGEMENT_KEY", "").strip()
if ROOT_MANAGEMENT_KEY and len(ROOT_MANAGEMENT_KEY) < ROOT_MANAGEMENT_KEY_MIN:
    raise RuntimeError(f"ROOT_MANAGEMENT_KEY must be at least {ROOT_MANAGEMENT_KEY_MIN} characters; unset it to turn the root route off")
ROOT_KEY_MAX_FAILS = int(os.environ.get("ROOT_KEY_MAX_FAILS", "5"))  # wrong keys per client IP per window, then 429 for wrong keys only
ROOT_KEY_WINDOW_SECONDS = 15 * 60

# Wildcard DNS domain apps are deployed under (ARCHITECTURE.md "DNS and TLS").
APP_DOMAIN = os.environ.get("APP_DOMAIN", "picopaas.xyz")

# --- Custom domains (user-attached domains + per-host auto-TLS; app/custom_domains.py + reconciler). Opt-in per app. ---
CUSTOM_DOMAINS_ENABLED = os.environ.get("CUSTOM_DOMAINS_ENABLED", "1") != "0"
# The CNAME target we tell users to point their domain at (the platform LB's DNS name). Verification requires the
# custom host to resolve to the same IP(s) as this name — so we accept a CNAME, an ALIAS, or a flattened apex.
CUSTOM_DOMAIN_CNAME_TARGET = os.environ.get("CUSTOM_DOMAIN_CNAME_TARGET", f"lb.{APP_DOMAIN}")
# Label prefixed to the custom host for the ownership TXT (e.g. _picopaas-challenge.blog.example.com). This is OUR
# ownership check (distinct from cert-manager's own _acme-challenge record used by the ACME HTTP-01 solver).
CUSTOM_DOMAIN_CHALLENGE_LABEL = os.environ.get("CUSTOM_DOMAIN_CHALLENGE_LABEL", "_picopaas-challenge")
# cert-manager ClusterIssuer (HTTP-01) that mints the per-host cert. DNS-01 issuers are DO-zone-only, so custom
# domains (outside our DO account) must use HTTP-01. Use the -staging issuer while testing to avoid LE rate limits.
CUSTOM_DOMAIN_ISSUER = os.environ.get("CUSTOM_DOMAIN_ISSUER", "letsencrypt-http01-prod")

# Host routing (app/main.py): the platform lives at PLATFORM_HOST, the apex serves the landing page, and
# LEGACY_HOSTS (comma-separated, default none) 301 to PLATFORM_HOST.
PLATFORM_HOST = os.environ.get("PLATFORM_HOST", "platform.picopaas.xyz").lower()
APEX_HOST = os.environ.get("APEX_HOST", "picopaas.xyz").lower()
# Public-page SEO (app/seo.py). The admin setting public_pages_indexable defaults to this (off: everything is noindex).
PUBLIC_PAGES_INDEXABLE = os.environ.get("PUBLIC_PAGES_INDEXABLE", "0") == "1"
# Seasonal snow (platform_settings.snow_active): the admin setting holiday_snow defaults to this (on). The window is
# Dec 24 through Jan 1 inclusive, UTC; (month, day) pairs.
HOLIDAY_SNOW = os.environ.get("HOLIDAY_SNOW", "1") == "1"
HOLIDAY_SNOW_START = (12, 24)
HOLIDAY_SNOW_END = (1, 1)
PLATFORM_NAME = os.environ.get("PLATFORM_NAME", "PicoPaaS")
# Optional blog base URL (e.g. https://blog.example.com): linked from llms.txt and sitemap.xml when set. Empty = no blog.
BLOG_URL = os.environ.get("BLOG_URL", "").rstrip("/")
# Cache-Control max-age (s) for robots.txt, sitemap.xml and llms.txt when public pages are indexable.
SEO_FILE_MAX_AGE_S = int(os.environ.get("SEO_FILE_MAX_AGE_S", "3600"))
LEGACY_HOSTS = tuple(
    h.strip().lower()
    for h in os.environ.get("LEGACY_HOSTS", "").split(",")
    if h.strip()
)

# Hard cap on (summed, compressed-layer) image size, enforced at app create/update
# via app/providers/registry.py (ARCHITECTURE.md §2 "Image size").
# Images whose USER is a name (not a number) can't be verified by kubelet's runAsNonRoot, so
# the pod is forced to run as this UID/GID instead (app.run_as_uid; see routers/apps.py).
NAMED_USER_RUN_AS_UID = 10001

# How often the leader re-resolves floating image tags (app/image_check.py::watch_all).
IMAGE_WATCH_MINUTES = int(os.environ.get("IMAGE_WATCH_MINUTES", 10))
MAX_IMAGE_SIZE_BYTES = int(os.environ.get("MAX_IMAGE_SIZE_BYTES", 512 * 1024 * 1024))

# Per-app MySQL user MAX_USER_CONNECTIONS (guards the shared DB server; managed max_connections is ~76 total).
# Applied at CREATE USER and re-applied (ALTER USER) to existing app users on each reconcile sweep.
# Apps with a connection pool must keep their pool size at or below this.
MAX_DB_USER_CONNECTIONS = int(os.environ.get("MAX_DB_USER_CONNECTIONS", "10"))

# PostgreSQL (managed, DO): per-role connection cap (the 1 GB node has ~22 usable connections in total), and the
# size multiple of DB_QUOTA_BYTES at which the quota poll escalates from stage 1 (default_transaction_read_only +
# kill sessions) to stage 2 (REVOKE CONNECT + kill sessions).
PG_MAX_DB_USER_CONNECTIONS = int(os.environ.get("PG_MAX_DB_USER_CONNECTIONS", "5"))
PG_HARD_CAP_RATIO = float(os.environ.get("PG_HARD_CAP_RATIO", "2.0"))
PG_STATEMENT_TIMEOUT_MS = int(os.environ.get("PG_STATEMENT_TIMEOUT_MS", "60000"))
PG_IDLE_TX_TIMEOUT_MS = int(os.environ.get("PG_IDLE_TX_TIMEOUT_MS", "60000"))
# Bootstrap of the managed-PG DbServer 'primary-pg' (BOOTSTRAP_PG_HOST/PORT/USER/PASSWORD env, see
# app/scheduler.py::bootstrap_pg_server). The CA is a file path (PEM) like MYSQL_SSL_CA; the password is NOT here.
PG_BOOTSTRAP_CA = os.environ.get("BOOTSTRAP_PG_CA", "")

# Hard ceiling on active apps per account, INCLUDING platform admins (Chas, 2026-10-20). A user's app_limit can be
# lower, never higher (see resources.effective_app_limit).
MAX_APPS_PER_USER = int(os.environ.get("MAX_APPS_PER_USER", "5"))
# Platform admins have their own pair: every admin gets at least ADMIN_DEFAULT_APP_LIMIT active apps; an admin's own
# app_limit can raise that, never above MAX_APPS_PER_ADMIN (the admin ceiling; double the user ceiling by default).
ADMIN_DEFAULT_APP_LIMIT = int(os.environ.get("ADMIN_DEFAULT_APP_LIMIT", "5"))
MAX_APPS_PER_ADMIN = int(os.environ.get("MAX_APPS_PER_ADMIN", "10"))

# Projects (team apps). A project's active-app limit defaults to PROJECT_DEFAULT_APP_LIMIT (an admin can set a
# per-project value) and never exceeds the per-account ceiling MAX_APPS_PER_USER. Personal projects keep the user's own
# app_limit semantics (resources.effective_app_limit).
# Suspensions (docs/design/suspensions.md): longest reason an admin can give (users, projects, apps).
SUSPEND_REASON_MAX = 500
PROJECT_DEFAULT_APP_LIMIT = int(os.environ.get("PROJECT_DEFAULT_APP_LIMIT", "3"))
MAX_PROJECTS_PER_USER = int(os.environ.get("MAX_PROJECTS_PER_USER", "5"))   # shared projects one user may have created and still own
MAX_PROJECT_MEMBERS = int(os.environ.get("MAX_PROJECT_MEMBERS", "10"))
MAX_PENDING_INVITES_PER_PROJECT = int(os.environ.get("MAX_PENDING_INVITES_PER_PROJECT", "20"))
PROJECT_INVITE_TTL_DAYS = 7
# Invite accept attempts per user and per client IP per window (counted on every attempt, so tokens can't be guessed).
INVITE_ACCEPT_MAX = int(os.environ.get("INVITE_ACCEPT_MAX", "20"))
INVITE_ACCEPT_WINDOW_SECONDS = 60 * 60

# Ceiling for the admin-set per-app replica count (PUT /admin/apps/{id}/replicas).
MAX_REPLICAS = int(os.environ.get("MAX_REPLICAS", "3"))

# --- Platform caps: SINGLE SOURCE OF TRUTH (Chas lowered them 2026-10-19; bootstrap.md pending his update) ---
# Used by k8s_manifests (container limits, LimitRange, quota = 2x), quota.py, resources.py, health.py.
DB_QUOTA_BYTES = int(os.environ.get("DB_QUOTA_BYTES", 50 * 1024 * 1024))
STORAGE_QUOTA_BYTES = int(os.environ.get("STORAGE_QUOTA_BYTES", 100 * 1024 * 1024))
# Quota poll cadence. DB is a cheap size query, and a runaway writer can add hundreds of MB in minutes, so poll
# every minute. Storage lists the bucket and swaps keys (heavier), so every 5 minutes.
DB_QUOTA_POLL_SECONDS = int(os.environ.get("DB_QUOTA_POLL_SECONDS", 60))
STORAGE_QUOTA_POLL_SECONDS = int(os.environ.get("STORAGE_QUOTA_POLL_SECONDS", 300))
# Per-app CPU/memory history (app_metric_samples): one row per app per interval, newest N kept per app.
METRICS_SAMPLE_SECONDS = int(os.environ.get("METRICS_SAMPLE_SECONDS", 60))
# Audit log retention in days (flat window, purged daily by the leader). 0 or negative keeps everything.
AUDIT_RETENTION_DAYS = int(os.environ.get("AUDIT_RETENTION_DAYS", 90))
METRICS_RETENTION_POINTS = int(os.environ.get("METRICS_RETENTION_POINTS", 180))
DEFAULT_CPU_REQUEST_M = 64
DEFAULT_CPU_LIMIT_M = int(os.environ.get("DEFAULT_CPU_LIMIT_M", 200))
DEFAULT_MEM_REQUEST_MI = 128
DEFAULT_MEM_LIMIT_MI = int(os.environ.get("DEFAULT_MEM_LIMIT_MI", 384))
# Per-app scratch disk (container filesystem, /tmp, logs); a pod over it is evicted. Chas, 2026-10-19.
EPHEMERAL_REQUEST_MI = 64
# What ONE worker node can schedule for a single app (s-2vcpu-4gb-amd is 2 vCPU / 4 GB; system pods, kubelet reservations
# and the platform itself take the rest). Admin CPU/memory ceilings can't exceed this. Raise with the node size.
NODE_CPU_CAP_M = int(os.environ.get("NODE_CPU_CAP_M", 1500))
NODE_MEM_CAP_MI = int(os.environ.get("NODE_MEM_CAP_MI", 2560))
EPHEMERAL_LIMIT_MI = int(os.environ.get("EPHEMERAL_LIMIT_MI", 250))

# Hard ceilings (and floors) for the platform-admin per-app overrides (PATCH /admin/apps/{id}/resources). Chas's numbers,
# except OVERRIDE_DB_QUOTA_MAX_MB (no ceiling was given; 1024 chosen). Defaults stay the constants above.
OVERRIDE_DB_CONNECTIONS_MIN, OVERRIDE_DB_CONNECTIONS_MAX = 1, 25
OVERRIDE_EPHEMERAL_MIN_MI, OVERRIDE_EPHEMERAL_MAX_MI = 64, 2048
OVERRIDE_DB_QUOTA_MIN_MB, OVERRIDE_DB_QUOTA_MAX_MB = 1, 1024
OVERRIDE_STORAGE_QUOTA_MIN_MB, OVERRIDE_STORAGE_QUOTA_MAX_MB = 1, 51200
OVERRIDE_IMAGE_SIZE_MIN_MB, OVERRIDE_IMAGE_SIZE_MAX_MB = 1, 2048
# Floors for the app OWNER's own resource sliders (PATCH /apps/{id} resources). The ceiling is the admin override or platform
# default; the floor never exceeds the ceiling (resources.floors), so a low admin ceiling can't make an app unsavable.
OWNER_CPU_MIN_M, OWNER_MEM_MIN_MI = 50, 64
OWNER_EPHEMERAL_MIN_MI, OWNER_STORAGE_MIN_MB = 64, 1
# Higher floors for an app with a persistent volume: its backup pod is clamped to the app's own limits
# (k8s_manifests.backup_pod_resources), so restic would run out of memory at the plain floors.
OWNER_VOLUME_MEM_MIN_MI, OWNER_VOLUME_EPHEMERAL_MIN_MI = 128, 128
# Owner slider changes that actually alter a value, per app per hour (each rolls the pod and a storage change can swap the
# bucket key, which is a call on the shared cloud API). Admin changes don't count.
OWNER_RESOURCE_CHANGES_PER_HOUR = int(os.environ.get("OWNER_RESOURCE_CHANGES_PER_HOUR", 12))
# Per-pod outbound bandwidth cap (Cilium bandwidth manager, pod annotation kubernetes.io/egress-bandwidth), in Mbit/s.
# Applies to everything the pod sends, including HTTP responses to visitors. Ceiling 160 Mbit/s = 20 MB/s.
EGRESS_BANDWIDTH_MBIT = int(os.environ.get("EGRESS_BANDWIDTH_MBIT", 20))
OVERRIDE_EGRESS_MIN_MBIT, OVERRIDE_EGRESS_MAX_MBIT = 1, 160
# User-set health-check probe timeout (seconds); unset = readiness 3s / liveness 5s.
HEALTH_TIMEOUT_MIN_S, HEALTH_TIMEOUT_MAX_S = 1, 90

# --- Persistent volumes (one block-storage PVC per app; REQ-1..4 in docs/research/wordpress-requirements.md) ---
# OFF by default: a volume is a new paid resource (docs/requests/0007) and nothing may be provisioned until it is approved.
# When off, the API rejects volume requests (422) and the reconciler never renders a PVC.
VOLUMES_ENABLED = os.environ.get("VOLUMES_ENABLED", "0") == "1"
VOLUME_STORAGE_CLASS = os.environ.get("VOLUME_STORAGE_CLASS", "do-block-storage")  # must have reclaimPolicy Delete
VOLUME_DEFAULT_GI = 1  # DigitalOcean's minimum volume size
VOLUME_MAX_GI = int(os.environ.get("VOLUME_MAX_GI", 1))  # per-app ceiling for users
OVERRIDE_VOLUME_MIN_GI = 1
OVERRIDE_VOLUME_MAX_GI = int(os.environ.get("OVERRIDE_VOLUME_MAX_GI", 10))  # platform-admin ceiling (grow-only)
if VOLUME_MAX_GI > OVERRIDE_VOLUME_MAX_GI:  # the user ceiling can never exceed the admin ceiling
    logging.getLogger(__name__).warning(
        "VOLUME_MAX_GI=%s exceeds OVERRIDE_VOLUME_MAX_GI=%s; clamping to %s",
        VOLUME_MAX_GI, OVERRIDE_VOLUME_MAX_GI, OVERRIDE_VOLUME_MAX_GI)
    VOLUME_MAX_GI = OVERRIDE_VOLUME_MAX_GI
# DOKS attaches at most 15 volumes per node; cap the platform-wide count (live apps with a volume) below that.
VOLUMES_MAX_TOTAL = int(os.environ.get("VOLUMES_MAX_TOTAL", 10))
VOLUME_DEFAULT_MOUNT_PATH = "/data"
DB_CA_MOUNT_DIR = "/etc/picopaas"  # the DB CA Secret is mounted here (read-only directory mount, so rotation propagates)
DB_CA_FILE_NAME = "db-ca.pem"
DB_CA_FILE = f"{DB_CA_MOUNT_DIR}/{DB_CA_FILE_NAME}"  # what `${{ db.ca_file }}` resolves to when the DB server has a CA
# Max size of one stored env value (UTF-8 bytes, before refs are resolved). Keeps the app's env Secret far below
# Kubernetes' 1 MiB limit (PENTEST K56; Chas 2026-11-01: 8 KiB, the largest real values are PEMs and JSON keys of ~2-3 KB).
ENV_VALUE_MAX_BYTES = 8192
ENV_MAX_REFS_PER_VALUE = 16  # at most this many `${{ ref }}` occurrences in one env value
VOLUME_FS_GROUP = 10001  # pod fsGroup so the non-root UID can write a fresh volume

# Cookies are only marked Secure outside dev so local HTTP development still works.
SESSION_COOKIE_SECURE = not IS_DEV
# Tenant apps run on sibling subdomains of the platform host and can set a cookie for the whole parent domain (cookie
# tossing). A cookie named `session` set that way is sent to the platform alongside the real one, and the last one
# wins, so a tenant page could log a visitor into the tenant's own account (K181). The `__Host-` prefix makes browsers
# refuse any such cookie (Secure, Path=/, no Domain required), and the platform only reads that name. Dev stays on plain
# HTTP, where the prefix is not allowed.
SESSION_COOKIE_NAME = "session" if IS_DEV else "__Host-session"

# --- Reconciler / scheduler (app/scheduler.py) ---
RECONCILER_ENABLED = os.environ.get("RECONCILER_ENABLED") == "1"
# Where per-app NetworkPolicy allows MySQL egress: "in-cluster" (selector rule: one namespace + one pod label set,
# default ns picopaas-data, pod app=mysql) or "cidr" (managed DB, MYSQL_EGRESS_CIDR).
MYSQL_EGRESS_MODE = os.environ.get("MYSQL_EGRESS_MODE", "cidr")
MYSQL_EGRESS_CIDR = os.environ.get("MYSQL_EGRESS_CIDR", "")


_LABEL_KEY_RE = re.compile(r"^([a-z0-9]([-a-z0-9.]*[a-z0-9])?/)?[A-Za-z0-9]([-A-Za-z0-9_.]{0,61}[A-Za-z0-9])?$")
_LABEL_VALUE_RE = re.compile(r"^[A-Za-z0-9]([-A-Za-z0-9_.]{0,61}[A-Za-z0-9])?$")
_NS_RE = re.compile(r"^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$")


def parse_pod_labels(name: str, raw: str) -> dict[str, str]:
    """'app=mysql,tier=db' -> {'app': 'mysql', 'tier': 'db'}. Fails at import time on a malformed or empty value."""
    out: dict[str, str] = {}
    for part in raw.split(","):
        k, sep, v = part.strip().partition("=")
        if not (k.strip() and sep and v.strip()):
            raise ValueError(f"{name} must be comma-separated key=value pairs, got {raw!r}")
        if not (_LABEL_KEY_RE.match(k.strip()) and _LABEL_VALUE_RE.match(v.strip())):
            raise ValueError(f"{name} has an invalid Kubernetes label in {raw!r}")
        out[k.strip()] = v.strip()
    return out


def _egress_namespace(name: str, default: str = "picopaas-data") -> str:
    ns = os.environ.get(name, default)
    if not _NS_RE.match(ns):
        raise ValueError(f"{name} must be a DNS-1123 namespace name, got {ns!r}")
    return ns


def _egress_mode(name: str, default: str = "cidr") -> str:
    mode = os.environ.get(name, default)
    if mode not in ("cidr", "in-cluster"):
        raise ValueError(f"{name} must be 'cidr' or 'in-cluster', got {mode!r}")
    return mode


# In-cluster egress is matched by selector, not by ClusterIP: policy is evaluated after DNAT, so an ipBlock on a
# Service ClusterIP is implementation-defined (unreliable on kind / Docker Desktop). The selector names exactly one
# namespace and one pod label set; the rule's port is the DbServer port (DBs) or the endpoint port (object store).
MYSQL_EGRESS_NAMESPACE = _egress_namespace("MYSQL_EGRESS_NAMESPACE")
MYSQL_EGRESS_POD_LABELS = parse_pod_labels("MYSQL_EGRESS_POD_LABELS", os.environ.get("MYSQL_EGRESS_POD_LABELS", "app=mysql"))
# Managed PostgreSQL tenant egress (port comes from the DbServer, 25060 on DO). Empty = reuse MYSQL_EGRESS_CIDR
# (same VPC CIDR). PG_EGRESS_MODE=in-cluster (self-hosted Postgres) uses the selector below instead of a CIDR.
PG_EGRESS_CIDR = os.environ.get("PG_EGRESS_CIDR", "")
PG_EGRESS_MODE = _egress_mode("PG_EGRESS_MODE")
PG_EGRESS_NAMESPACE = _egress_namespace("PG_EGRESS_NAMESPACE")
PG_EGRESS_POD_LABELS = parse_pod_labels("PG_EGRESS_POD_LABELS", os.environ.get("PG_EGRESS_POD_LABELS", "app=postgres"))
# Object store (Garage etc.) inside the cluster: applies to the tenant allow-egress-storage policy and the backup
# namespace / backup Job egress. "cidr" = today's resolved-/32 behaviour.
OBJECT_STORE_EGRESS_MODE = _egress_mode("OBJECT_STORE_EGRESS_MODE")
OBJECT_STORE_EGRESS_NAMESPACE = _egress_namespace("OBJECT_STORE_EGRESS_NAMESPACE")
OBJECT_STORE_EGRESS_POD_LABELS = parse_pod_labels(
    "OBJECT_STORE_EGRESS_POD_LABELS", os.environ.get("OBJECT_STORE_EGRESS_POD_LABELS", "app=garage"))

# Ingress controller (Traefik, standard Ingress API): class name for per-app Ingresses and the
# namespace the per-app NetworkPolicy admits traffic from.
INGRESS_CLASS = os.environ.get("INGRESS_CLASS", "traefik")
INGRESS_NAMESPACE = os.environ.get("INGRESS_NAMESPACE", "traefik")

# Node ceiling shown on the admin health dashboard (informational; the real cap is in Terraform).
MAX_NODES = int(os.environ["MAX_NODES"]) if os.environ.get("MAX_NODES", "").isdigit() else None

# A rollout still not ready after this many minutes fails (retryable) with a message saying what we saw.
DEPLOY_TIMEOUT_MINUTES = 10

# Brute-force protection on /auth/login and /auth/register (app/ratelimit.py). DB-backed so the limits are
# shared by every replica. RATE_LIMIT_ENABLED=0 turns it off (the test suite does; limiter tests turn it on).
RATE_LIMIT_ENABLED = os.environ.get("RATE_LIMIT_ENABLED", "1") != "0"
# The per-email login lockout is the real brute-force control and is IP-independent. The per-IP limits are real
# per-client values: Traefik's Service uses externalTrafficPolicy Local, so it sees (and forwards) the true client
# IP, and a forged X-Forwarded-For is dropped (measured 2026-11-18; docs/ARCHITECTURE.md "Auth throttling").
# In-cluster callers (Kaisen previews, tenant-to-tenant calls) appear as the Traefik pod IPs and share buckets.
LOGIN_EMAIL_MAX_FAILS = 10       # failed logins per email per window: the primary control
LOGIN_IP_MAX_FAILS = int(os.environ.get("LOGIN_IP_MAX_FAILS", "30"))  # failed logins per client IP per window; the per-email lockout stays primary
LOGIN_WINDOW_SECONDS = 15 * 60
REGISTER_IP_MAX = int(os.environ.get("REGISTER_IP_MAX", "10"))  # signups per client IP per window (room for an office NAT); approval still gates every account
REGISTER_WINDOW_SECONDS = 60 * 60
# Per-API-key request budget (app/ratelimit.py check_api_key_budget): every request a valid key authenticates counts,
# any scope; browser sessions do not. Over either limit: 429 with Retry-After. Env-overridable.
API_KEY_RATE_PER_MINUTE = int(os.environ.get("API_KEY_RATE_PER_MINUTE", "120"))
API_KEY_RATE_PER_HOUR = int(os.environ.get("API_KEY_RATE_PER_HOUR", "3000"))
# Bearer tokens that match no key are counted in one global per-minute-window row (the alerting job reads it with
# ratelimit.invalid_api_keys_last) and per client IP: past either per-IP limit a request with a wrong key gets 429
# (a valid key from the same IP is never blocked by this). Rows are kept INVALID_API_KEY_RETENTION_SECONDS.
INVALID_API_KEY_IP_MAX_PER_MINUTE = int(os.environ.get("INVALID_API_KEY_IP_MAX_PER_MINUTE", "30"))
INVALID_API_KEY_IP_MAX_PER_HOUR = int(os.environ.get("INVALID_API_KEY_IP_MAX_PER_HOUR", "300"))
INVALID_API_KEY_RETENTION_SECONDS = 60 * 60
API_KEY_MINUTE_WINDOW_SECONDS = 60
MAX_ACTIVE_API_KEYS_PER_USER = int(os.environ.get("MAX_ACTIVE_API_KEYS_PER_USER", "25"))  # K159: keys are minted without a throttle; each has its own request budget and alert row
API_KEY_HOUR_WINDOW_SECONDS = 60 * 60

# Optional managed-DB disk size (MB) so the Health page can show data/disk %. Unset = show data size only.
# The true disk capacity comes from DO's managed-DB metrics API (planned follow-up); do not guess it.
MANAGED_DB_DISK_MB = int(os.environ["MANAGED_DB_DISK_MB"]) if os.environ.get("MANAGED_DB_DISK_MB", "").isdigit() else None

# Managed-DB host metrics (cpu/mem/disk %) from DigitalOcean's scrapable-metrics endpoint
# (https://<db-host>:9273/metrics, basic auth from GET /v2/databases/metrics/credentials, uses DIGITALOCEAN_TOKEN).
# Scrape of DO's managed-DB Prometheus endpoint (host cpu/mem/disk). OFF by default: DO managed MySQL does not
# serve external scraping (documented limitation; use the control-panel Insights tab), so the scrape only
# ConnectErrors for us. Left behind the flag in case we change DB engine or DO adds support. Set
# DB_METRICS_ENABLED=1 to re-enable. No extra cost; also skipped when no token is set.
DB_METRICS_ENABLED = os.environ.get("DB_METRICS_ENABLED", "0") != "0"
DB_METRICS_PORT = int(os.environ.get("DB_METRICS_PORT", "9273"))
# Optional CA bundle for the metrics TLS cert; empty = reuse MYSQL_SSL_CA (same DO cluster CA), else system CAs.
DB_METRICS_CA = os.environ.get("DB_METRICS_CA", "")

# --- Backups (docs/design/backups.md, REQ-9). OFF by default: nothing runs and nothing is provisioned until request
# 0008 is approved and the bucket + key exist. The backup bucket and its scoped key are SEPARATE from the tenant Spaces
# credentials (SPACES_*); with any of them missing the feature reports "misconfigured" and does nothing.
# Bearer token for GET /metrics (Prometheus scraper). Unset = only a platform-admin browser session can read it.
METRICS_TOKEN = os.environ.get("METRICS_TOKEN", "")
BACKUPS_ENABLED = os.environ.get("BACKUPS_ENABLED", "0") == "1"
# Scheduled backups are opt-in: new per-app configs start disabled unless this is "1". Manual backups work regardless.
BACKUP_DEFAULT_ENABLED = os.environ.get("BACKUP_DEFAULT_ENABLED", "0") == "1"
BACKUP_BUCKET = os.environ.get("BACKUP_BUCKET", "")
BACKUP_PREFIX = os.environ.get("BACKUP_PREFIX", "backups/")  # all repos live under <prefix>apps/<app id>/<kind>
BACKUP_REGION = os.environ.get("BACKUP_REGION", "")
BACKUP_ENDPOINT = os.environ.get("BACKUP_ENDPOINT", "")  # empty = https://<BACKUP_REGION>.digitaloceanspaces.com
BACKUP_ACCESS_KEY_ID = os.environ.get("BACKUP_ACCESS_KEY_ID", "")
BACKUP_SECRET_ACCESS_KEY = os.environ.get("BACKUP_SECRET_ACCESS_KEY", "")
BACKUP_IMAGE = os.environ.get("BACKUP_IMAGE", "ghcr.io/seaburr/picopaas-backup:latest")  # pin by digest in prod
BACKUP_NAMESPACE = "picopaas-backup"
# Retention per repo (restic forget --prune): newest N snapshots (keep-last), then N daily / weekly / monthly snapshots.
BACKUP_KEEP_LAST = int(os.environ.get("BACKUP_KEEP_LAST", 3))  # the newest N snapshots per repo group always stay restorable
BACKUP_KEEP_DAILY = int(os.environ.get("BACKUP_KEEP_DAILY", 1))
BACKUP_KEEP_WEEKLY = int(os.environ.get("BACKUP_KEEP_WEEKLY", 1))
BACKUP_KEEP_MONTHLY = int(os.environ.get("BACKUP_KEEP_MONTHLY", 1))
# Self-backup of the platform's own database (app/platform_backup.py): on when backups are usable and DATABASE_URL is MySQL.
PLATFORM_BACKUP_ENABLED = os.environ.get("PLATFORM_BACKUP_ENABLED", "1") == "1"
PLATFORM_BACKUP_INTERVAL_HOURS = int(os.environ.get("PLATFORM_BACKUP_INTERVAL_HOURS", 24))
PLATFORM_BACKUP_KEEP_DAILY = int(os.environ.get("PLATFORM_BACKUP_KEEP_DAILY", 7))
PLATFORM_BACKUP_KEEP_WEEKLY = int(os.environ.get("PLATFORM_BACKUP_KEEP_WEEKLY", 4))
PLATFORM_BACKUP_KEEP_MONTHLY = int(os.environ.get("PLATFORM_BACKUP_KEEP_MONTHLY", 3))
# Backup bytes are metered separately from the 50 MB DB / 100 MB storage caps: per app (all repos) and platform total.
BACKUP_MAX_BYTES_PER_APP = int(os.environ.get("BACKUP_MAX_BYTES_PER_APP", 2 * 1024**3))
BACKUP_MAX_BYTES_TOTAL = int(os.environ.get("BACKUP_MAX_BYTES_TOTAL", 100 * 1024**3))
# Highest per-app backup ceiling an admin can set on one app (PATCH /admin/apps/{id}/backups); also bounded by the total.
BACKUP_OVERRIDE_MAX_BYTES_PER_APP = int(os.environ.get("BACKUP_OVERRIDE_MAX_BYTES_PER_APP", 10 * 1024**3))
BACKUP_SCHEDULE_HOUR = int(os.environ.get("BACKUP_SCHEDULE_HOUR", 3))  # UTC; each app is staggered by minutes from it
BACKUP_MAX_CONCURRENT = int(os.environ.get("BACKUP_MAX_CONCURRENT", 2))  # Jobs running at once (shared 2 vCPU node)
BACKUP_TICK_SECONDS = int(os.environ.get("BACKUP_TICK_SECONDS", 60))
BACKUP_DELETED_RETENTION_DAYS = int(os.environ.get("BACKUP_DELETED_RETENTION_DAYS", 14))  # repos kept after app delete
OWNER_RESTORES_PER_DAY = int(os.environ.get("OWNER_RESTORES_PER_DAY", 3))  # self-serve restores per app, rolling 24 h
BACKUP_MANUAL_MIN_INTERVAL_MINUTES = 60  # on-demand backups: one per app per hour
BACKUP_JOB_DEADLINE_SECONDS = int(os.environ.get("BACKUP_JOB_DEADLINE_SECONDS", 1800))
# Orphan sweeper (app/backup_sweeper.py): every N minutes the leader reconciles runs stuck after a restart / lost Job and
# deletes leftovers (k8s objects, blobs, rows). A queued run older than BACKUP_QUEUED_MAX_SECONDS never got a slot.
BACKUP_SWEEP_MINUTES = int(os.environ.get("BACKUP_SWEEP_MINUTES", 10))
BACKUP_SWEEP_LIMIT = int(os.environ.get("BACKUP_SWEEP_LIMIT", 50))  # objects/rows touched per phase per sweep
BACKUP_QUEUED_MAX_SECONDS = int(os.environ.get("BACKUP_QUEUED_MAX_SECONDS", 12 * 3600))
BACKUP_ORPHAN_MIN_AGE_SECONDS = int(os.environ.get("BACKUP_ORPHAN_MIN_AGE_SECONDS", 900))  # k8s objects younger than this are left alone
BACKUP_STALE_UPLOAD_SECONDS = int(os.environ.get("BACKUP_STALE_UPLOAD_SECONDS", 24 * 3600))  # incomplete multipart uploads
BACKUP_UPLOAD_LIMIT_KIB = int(os.environ.get("BACKUP_UPLOAD_LIMIT_KIB", 2048))  # per Job, so a backup can't saturate the node
# Blob storage ("bucket" kind) is copied to an emptyDir before restic reads it, so the scratch size bounds what can be
# backed up (the default bucket quota is 100 MB; admin overrides can go higher). Bigger buckets fail with a clear error.
BACKUP_EXPORT_PREFIX = "exports/"  # owner download staging objects in the backup bucket
BACKUP_EXPORT_TTL_SECONDS = int(os.environ.get("BACKUP_EXPORT_TTL_SECONDS", 3600))  # export objects are swept after this
BACKUP_EXPORT_URL_SECONDS = 600  # presigned GET lifetime (never past the window below for a platform export)
PLATFORM_EXPORT_READY_SECONDS = 900  # a platform DB download stays available this long, to the admin who started it (K108)
BACKUP_EXPORT_MAX_PER_HOUR = int(os.environ.get("BACKUP_EXPORT_MAX_PER_HOUR", 3))  # download requests per app per hour
BACKUP_BUCKET_MAX_BYTES = int(os.environ.get("BACKUP_BUCKET_MAX_BYTES", 512 * 1024**2))  # keep 2 Jobs inside deploy/platform/backup.yaml quota
# Volume backups ("volume" kind) run in the TENANT namespace and put the backup key in a per-run Secret there, so they stay off
# until an admin confirms the key is bucket-scoped (docs/design/backups.md decisions log, 2026-10-23). Default 0: no volume part.
BACKUP_KEY_SCOPED = os.environ.get("BACKUP_KEY_SCOPED", "0") == "1"
# Upload limit for the tenant-namespace Job (so a volume backup does not saturate the node's egress), KiB/s.
BACKUP_VOLUME_UPLOAD_LIMIT_KIB = int(os.environ.get("BACKUP_VOLUME_UPLOAD_LIMIT_KIB", 2048))
VOLUME_STAT_INTERVAL_SECONDS = int(os.environ.get("VOLUME_STAT_INTERVAL_SECONDS", 900))  # measure each volume at most this often
VOLUME_STAT_DEADLINE_SECONDS = int(os.environ.get("VOLUME_STAT_DEADLINE_SECONDS", 120))  # a stat Job that takes longer is stopped
VOLUME_STAT_MAX_PER_TICK = 2  # stat Jobs started per backup tick (they are cheap, but the namespaces are many)
BACKUP_VOLUME_MOUNT = "/volume"  # where the Job mounts the app's PVC (stable, so retention groups by host+path)
# The volume part of a download is gzipped to scratch first; a volume backup bigger than this is not offered in the package.
BACKUP_VOLUME_EXPORT_MAX_BYTES = int(os.environ.get("BACKUP_VOLUME_EXPORT_MAX_BYTES", 1024**3))
PICOPAAS_VERSION = os.environ.get("PICOPAAS_VERSION", "dev")  # recorded in a backup package's MANIFEST.json
VOLUME_BACKUP_NEEDS_KEY_MSG = "Volume backups need a bucket-scoped backup key; ask the admin."


def backup_endpoint() -> str:
    """Bucket endpoint URL (no trailing slash); '' when neither BACKUP_ENDPOINT nor BACKUP_REGION is set."""
    if BACKUP_ENDPOINT:
        return BACKUP_ENDPOINT.rstrip("/")
    if CLOUD_PROVIDER == "generic":  # no region-derived URL off DO: use the platform object store's S3 endpoint
        return os.environ.get("OBJECT_STORE_ENDPOINT", "").rstrip("/")
    return f"https://{BACKUP_REGION}.digitaloceanspaces.com" if BACKUP_REGION else ""


def backup_s3_region() -> str:
    """Signing region of the platform's own backup-bucket client: BACKUP_REGION, else us-east-1 (DO ignores it), and on
    the generic target OBJECT_STORE_REGION / `garage` (Garage rejects a signature for any other region)."""
    if BACKUP_REGION:
        return BACKUP_REGION
    if CLOUD_PROVIDER == "generic":
        return os.environ.get("OBJECT_STORE_REGION") or "garage"
    return "us-east-1"


def backup_export_prefix_ok() -> bool:
    """The export staging prefix must be a non-empty folder that neither contains nor sits inside the restic repos
    (`<BACKUP_PREFIX>apps/`): the export sweep deletes by prefix and age, so an overlap would delete repository data."""
    ep = BACKUP_EXPORT_PREFIX
    rp = BACKUP_PREFIX.strip("/")
    repo_root = (f"{rp}/" if rp else "") + "apps/"
    return bool(ep) and ep.endswith("/") and not ep.startswith("/") and not repo_root.startswith(ep) and not ep.startswith(repo_root)


def backups_configured() -> bool:
    """True when the bucket, endpoint and the SEPARATE backup key are all set (the tenant SPACES_* key is never a fallback)."""
    return bool(BACKUP_BUCKET and backup_endpoint() and BACKUP_ACCESS_KEY_ID and BACKUP_SECRET_ACCESS_KEY)


# --- Kaisen (Preview): builds an app from a brief, deploys it into the build's project (docs/design/kaisen.md) ---
# KAISEN_ENABLED (env) AND the admin platform setting `kaisen_enabled` must both be on; when off, /kaisen* routes 404.
KAISEN_ENABLED = os.environ.get("KAISEN_ENABLED", "1") == "1"
# Generic runtime image previews run (pin by digest in prod). Empty = deploys are refused with a clear message.
KAISEN_RUNTIME_IMAGE = os.environ.get("KAISEN_RUNTIME_IMAGE", "").strip()
# Public base URL of the platform: where preview pods download their bundle. Default https://PLATFORM_HOST.
PLATFORM_PUBLIC_URL = os.environ.get("PLATFORM_PUBLIC_URL", "").strip().rstrip("/")


def platform_public_url() -> str:
    return PLATFORM_PUBLIC_URL or f"https://{PLATFORM_HOST}"


# USD per million tokens. A model not listed here is refused.
KAISEN_PRICES = {
    "claude-opus-5-5": {"in": 4.00, "out": 20.00, "cache_read": 0.20, "cache_write": 5.00},
    "claude-opus-5-6": {"in": 4.00, "out": 20.00, "cache_read": 0.20, "cache_write": 5.00},  # 2026-12-21, same prices as 5.5
    "claude-sonnet-5-5": {"in": 2.00, "out": 10.00, "cache_read": 0.10, "cache_write": 2.50},  # cache read is 0.05x input
    "claude-sonnet-5-6": {"in": 2.00, "out": 10.00, "cache_read": 0.10, "cache_write": 2.50},
    "claude-haiku-5-5": {"in": 0.10, "out": 0.50, "cache_read": 0.01, "cache_write": 0.125},
}
# A call whose prompt has more tokens than this (cached ones included) costs more on Haiku 5.5, all of it.
KAISEN_LONG_PROMPT_TOKENS = 100_000
KAISEN_LONG_PROMPT_PRICES = {"claude-haiku-5-5": {"in": 0.50, "out": 2.50, "cache_read": 0.05, "cache_write": 0.625}}
# Models offered for NEW selections (picker, settings validation). Prices above stay for older models so past runs,
# spend views and in-flight runs still meter. 2026-12-23: Sonnet/Opus 5.5 replaced by 5.6 (same prices); Haiku has no 5.6.
KAISEN_SELECTABLE_MODELS = ("claude-haiku-5-5", "claude-sonnet-5-6", "claude-opus-5-6")
# A stored model that is no longer selectable is read as its successor (reads never error on it).
KAISEN_MODEL_SUCCESSORS = {"claude-sonnet-5-5": "claude-sonnet-5-6", "claude-opus-5-5": "claude-opus-5-6"}
KAISEN_DEFAULT_MODEL = "claude-haiku-5-5"  # Chas 2026-10-31: Haiku matched Sonnet on every eval brief at ~1/5 the cost; new projects only
KAISEN_EFFORTS = ("low", "medium", "high")
# Request shaping (cost): old tool results are replaced by stubs in the OUTGOING request only (stored messages untouched).
# The boundary moves in steps of KAISEN_ELIDE_STRIDE assistant turns so the cached prefix stays stable between jumps.
KAISEN_ELIDE_KEEP_TURNS = 8  # most recent assistant turns whose tool results are always sent in full
KAISEN_ELIDE_STRIDE = 8
KAISEN_ELIDE_MIN_BYTES = 200  # results shorter than this are cheaper than their stub: keep them
# "Next: ..." suggestions the builder ends its finish summary with (shown as chips)
KAISEN_SUGGESTIONS_MAX = 3
KAISEN_SUGGESTION_MAX_CHARS = 120
# Web access (design s11): Anthropic server-side tools, per-project toggle, off by default. Basic (non-dynamic-filtering)
# versions, called directly, so no code-execution container is involved; verified against the Claude docs 2026-10-30.
KAISEN_WEB_SEARCH_TOOL = "web_search_20250305"
KAISEN_WEB_FETCH_TOOL = "web_fetch_20250910"
KAISEN_WEB_MODELS = ("claude-opus-5-5", "claude-opus-5-6", "claude-sonnet-5-5", "claude-sonnet-5-6", "claude-haiku-5-5")  # models that accept both tools (a capability list: keeps 5.5 so older calls still work; picker uses KAISEN_SELECTABLE_MODELS)
KAISEN_WEB_MAX_USES = 5  # per model request, for each of web_search and web_fetch
KAISEN_WEB_FETCH_MAX_TOKENS = 20000  # max_content_tokens per fetched page
KAISEN_WEB_SEARCH_USD = 0.01  # $10 per 1,000 searches; fetch has no extra charge beyond tokens
KAISEN_WEB_DOMAINS_MAX = 20
KAISEN_DEFAULT_EFFORT = "medium"
KAISEN_OUTPUT_MODES = ("download", "github")
KAISEN_GITHUB_AUTHS = ("project", "build")
# Default spend caps in USD (per run, per UTC day for the project, per build in total).
KAISEN_DEFAULT_CAP_RUN = 2.0
KAISEN_DEFAULT_CAP_DAY = 8.0
KAISEN_DEFAULT_CAP_BUILD = 30.0
KAISEN_CAP_MAX = 1000.0
# Build secrets (name/value pairs a member sets; merged into the preview app's env on every deploy).
KAISEN_SECRETS_MAX = 20  # per build
KAISEN_SECRET_NAME_MAX = 64
KAISEN_SECRET_VALUE_MIN = 6  # shorter values cannot be redacted reliably (app.kaisen.redact skips them)
KAISEN_SECRET_VALUE_MAX = 4000
KAISEN_RESERVED_ENV_PREFIXES = ("KAISEN_", "DB_")  # owned by the Kaisen deploy
KAISEN_RESERVED_ENV_NAMES = ("DATABASE_URL", "PORT", "PATH", "HOME", "HOSTNAME", "LD_PRELOAD", "LD_LIBRARY_PATH",
                             "PYTHONPATH", "NODE_OPTIONS", "S3_ENDPOINT", "S3_REGION", "S3_BUCKET", "S3_ACCESS_KEY",
                             "S3_SECRET_KEY")
# kaisen.json resources a preview may ask for: manifest value -> spec resources.db_engine.
KAISEN_DATABASES = {"mysql": "mysql", "postgres": "pg"}
# Builder limits.
KAISEN_MAX_FILE_BYTES = 200 * 1024
KAISEN_MAX_FILES = 300
KAISEN_MAX_BUILD_BYTES = 5 * 1024 * 1024
KAISEN_MAX_TURNS = 40  # model calls per step
KAISEN_STEP_SECONDS = 15 * 60
KAISEN_MAX_STEPS_PER_RUN = 4  # steps (each up to KAISEN_MAX_TURNS) a run chains on its own, each in a fresh context
KAISEN_MAX_STEPS_PER_RUN_FOUNDATION = 6  # the same, for builds with the app foundation on (larger apps verify more features)
# App foundation (docs/design/kaisen-foundation.md): kaisen.json "foundation" key and its platform-owned secrets.
KAISEN_FOUNDATION_VERSIONS = (1,)  # supported versions of the vendored library (app/kaisen/foundation/python/foundation)
KAISEN_FOUNDATION_SIGNUPS = ("closed", "invite", "open")
KAISEN_FOUNDATION_ROLES_MAX = 8
KAISEN_FOUNDATION_ROLE_PATTERN = r"[a-z][a-z0-9_]{0,31}"
KAISEN_FOUNDATION_ROLE_RESERVED = ("admin", "user")
KAISEN_FOUNDATION_PASSWORD_BYTES = 24  # random bytes behind each generated platform password (urlsafe text, 32 characters)
KAISEN_FOUNDATION_ADMIN_SECRET = "KAISEN_ADMIN_PASSWORD"  # the human's first sign-in; revealed to the build's creator only
KAISEN_FOUNDATION_TEST_SECRET = "KAISEN_FOUNDATION_TEST_PASSWORD"  # the platform test account behind http_request(as_admin)
KAISEN_FOUNDATION_ADMIN_USERNAME = "admin"
KAISEN_FOUNDATION_TRUSTED_PROXIES = 1  # proxies in front of a preview (Traefik); env FOUNDATION_TRUSTED_PROXIES (K203)
KAISEN_RESUME_FULL_MAX_MESSAGES = 30  # Resume copies the whole model-facing history up to this size, else starts fresh
KAISEN_CONTINUE_PLAN_CHARS = 6000  # PLAN.md characters carried into a fresh context
KAISEN_CONTINUE_PROGRESS_CHARS = 1500  # last assistant text carried into a fresh context
KAISEN_BRIEF_MAX = 8000
KAISEN_IMPROVE_MAX_TOKENS = 4000  # one short call per press of "Improve brief"; thinking counts toward it, the reply is cut off at this
KAISEN_AUX_MAX_TOKENS = 16000  # reviewer and package-steward calls: thinking plus a submit_* tool call must fit
KAISEN_IMPROVE_RATE_MAX = 10  # presses per window, per user
KAISEN_IMPROVE_RATE_WINDOW_SECONDS = 60 * 60
KAISEN_NAME_MAX = 60
KAISEN_IMPROVE_IDS_MAX = 20  # Improve brief presses one new build may claim (BuildIn.improve_ids)
KAISEN_IMPROVE_ATTACH_HOURS = 24  # a press can be claimed by a build only this long
KAISEN_FEEDBACK_MAX = 4000
KAISEN_INSTRUCTIONS_MAX = 8 * 1024  # characters: project standing instructions, and (separately) one build's notes
KAISEN_RUN_MODES = ("build", "discuss")  # a run is a build run or a read-only discuss run
KAISEN_DISCUSS_MAX_TURNS = 6  # model calls in a discuss run (a build step gets KAISEN_MAX_TURNS); it never chains steps
KAISEN_ANSWER_MAX = 4000
KAISEN_MAX_BUILDS_PER_PROJECT = int(os.environ.get("KAISEN_MAX_BUILDS_PER_PROJECT", "20"))
# Restore points (H5): a snapshot of the build's files at each run start, plus one before every restore.
KAISEN_OUTSIDE_CHECK_SECONDS = 600  # how often an open build page asks GitHub whether the code was changed outside Kaisen
KAISEN_SNAPSHOTS_KEPT = 5  # per build, oldest pruned
KAISEN_SNAPSHOT_MAX_BYTES = 6 * 1024 * 1024  # compressed; the build cap (KAISEN_MAX_BUILD_BYTES) always fits, else skipped
KAISEN_DIFF_FILE_MAX_BYTES = 20 * 1024  # one file's unified diff, then "... diff truncated"
KAISEN_DIFF_MAX_LINES = 5000  # per side; difflib is quadratic (100k short repeated lines took ~17 s)
KAISEN_DIFF_BUDGET_SECONDS = 5  # CPU time for one diff response; later files are listed without a diff
KAISEN_DIFF_MAX_BYTES = 200 * 1024  # whole diff response; files past it are listed without a diff
# Preview loop.
KAISEN_BUNDLES_KEPT = 1  # the bundle URL is a bearer capability held by the app; only the newest stays valid
KAISEN_PREVIEW_WAIT_TOOL = 240  # seconds the deploy_preview tool waits for running + an HTTP answer
KAISEN_PREVIEW_RESULT_BYTES = 4096
KAISEN_PREVIEW_LOG_LINES = 100  # tail of the preview's logs the reconciler snapshots for deploy_preview
KAISEN_PREVIEW_LOG_BYTES = 8192  # stored snapshot cap (the tool result itself is capped by KAISEN_PREVIEW_RESULT_BYTES)
KAISEN_PREVIEW_LOG_LINE_MAX = 400
KAISEN_PREVIEW_PORT = 8080
# Generated tests (F8f): kaisen.json "test" runs in the runtime image's boot.py after the install, before the app starts.
# The two numbers below reach boot.py as env vars KAISEN_TEST_TIMEOUT_SECONDS / KAISEN_TEST_OUTPUT_BYTES.
KAISEN_TEST_TIMEOUT_SECONDS = 120
KAISEN_TEST_OUTPUT_BYTES = 4096  # tail of the test output boot.py prints
KAISEN_TEST_OUTPUT_LINES = 40
KAISEN_TEST_COMMAND_MAX = 300  # characters in the kaisen.json "test" command
KAISEN_HEALTH_PATH_MAX = 120  # characters of the kaisen.json "health" path / of a redirect path shown to the model
KAISEN_TEST_TAIL_BYTES = 2000  # stored on the build and shown to the builder
KAISEN_TEST_WATCH_SECONDS = 600  # after a deploy, keep snapshotting logs this long for the test result (even after a run ends)
KAISEN_TEST_WAIT_SECONDS = 45  # deploy_preview waits up to this long after HTTP 2xx for a declared test's result
# Reviewer pass (F8e): a second, cheap model call after the builder finishes. Off by default (it adds a call per run).
# Builder harness tools (design s15): search_files and http_request.
KAISEN_SEARCH_MAX_HITS = 50
KAISEN_SEARCH_PATTERN_MAX = 200  # characters in a search pattern
KAISEN_SEARCH_LINE_SCAN = 1000  # characters of each line a pattern is run against (guards catastrophic regexes)
KAISEN_SEARCH_DEADLINE_SECONDS = 2.0  # total time a search_files call may take
KAISEN_SEARCH_LINE_CLIP = 200  # characters of a matching line shown
KAISEN_HTTP_METHODS = ("GET", "HEAD", "POST", "PUT", "PATCH", "DELETE")
KAISEN_HTTP_MAX_PER_STEP = 30  # builder http_request calls in one step
KAISEN_REVIEWER_HTTP_MAX = 10  # reviewer http_get calls in one review
KAISEN_HTTP_TIMEOUT_SECONDS = 10
KAISEN_HTTP_RESULT_BYTES = 4096  # response body shown to the model
KAISEN_HTTP_PATH_MAX = 2000
KAISEN_HTTP_BODY_MAX = 16 * 1024  # request body
KAISEN_HTTP_HEADERS_MAX = 8
KAISEN_HTTP_HEADER_VALUE_MAX = 1000
KAISEN_HTTP_COOKIES_MAX = 20  # cookies the http_request jar keeps per step
KAISEN_HTTP_COOKIE_BYTES = 4096  # name + value of one jar cookie
KAISEN_PLAN_GATE_ITEMS = 5  # unticked PLAN.md items quoted when the first finish is refused
KAISEN_PLAN_GATE_ITEM_CHARS = 80
KAISEN_REVIEWER_HTTP_LOG_MAX = 15  # http_request calls summarised in the reviewer's seed

KAISEN_REVIEWER_MODES = ("off", "on")
KAISEN_REVIEWER_DEFAULT_MODEL = "claude-haiku-5-5"
KAISEN_REVIEWER_EFFORT = "low"
KAISEN_REVIEWER_MAX_TURNS = 8  # model calls in one review
KAISEN_REVIEWER_MAX_FINDINGS = 5
KAISEN_REVIEWER_FINDING_CHARS = 400
KAISEN_REVIEW_RESPONSE_ITEMS = 8  # review_response entries kept from the builder's finish in the fix round
KAISEN_REVIEW_RESPONSE_CHARS = 300  # per entry
KAISEN_STALE_IGNORE_PREFIXES = ("PLAN.MD", "README", "CONVERSATION")  # root files (upper-cased) that do not make a deploy stale
KAISEN_REVIEWER_CONTEXT_CHARS = 6000  # of the brief / change request shown to the reviewer

# Package steward (app/kaisen/packages.py): a pass after the builder's finish that checks dependency currency.
KAISEN_PACKAGES_MODES = ("off", "on")  # per-project setting `package_steward`, default on
KAISEN_PACKAGES_MAX_TURNS = 6  # model calls in one pass
KAISEN_PACKAGES_MAX_FINDINGS = 8
KAISEN_PACKAGES_FINDING_CHARS = 300
KAISEN_PACKAGES_BATCH_MAX = 20  # names per latest_versions call
KAISEN_PACKAGES_LOOKUPS_MAX = 40  # distinct names looked up in one pass
KAISEN_PACKAGES_NAME_MAX = 214  # npm's own limit (scope included); PyPI names are capped at 100
KAISEN_PACKAGES_CONNECT_SECONDS = 3.0
KAISEN_PACKAGES_READ_SECONDS = 5.0
KAISEN_PACKAGES_TOTAL_SECONDS = 20.0  # wall-clock cap on reading one registry answer
KAISEN_PACKAGES_RESPONSE_MAX = 8 * 1024 * 1024  # bytes read from one registry answer, then the lookup is `unavailable`
KAISEN_PACKAGES_CACHE_SECONDS = 300  # per-pass cache of registry answers
KAISEN_PACKAGES_NPM_URL = "https://registry.npmjs.org/"  # the only hosts the worker contacts for this tool
KAISEN_PACKAGES_PYPI_URL = "https://pypi.org/pypi/"
KAISEN_PACKAGES_CDN_HOSTS = ("cdn.jsdelivr.net", "unpkg.com", "cdnjs.cloudflare.com", "esm.sh", "cdn.skypack.dev",
                             "ajax.googleapis.com", "code.jquery.com", "stackpath.bootstrapcdn.com",
                             "maxcdn.bootstrapcdn.com")
KAISEN_PACKAGES_RESPONSE_ITEMS = 12  # package_response entries kept from the builder's finish in the fix round
# Versions inside images/kaisen-runtime (its Dockerfile: FROM node:22-bookworm-slim + Debian bookworm's python3, 3.11.2).
# tests/test_kaisen_packages.py fails when the Dockerfile moves; change these together with it.
KAISEN_RUNTIME_NODE_MAJOR = 22  # floats to the newest 22.x, so ranges are checked against 22.<anything>
KAISEN_RUNTIME_DEBIAN = "bookworm"
KAISEN_RUNTIME_PYTHON = (3, 11, 2)
# Retention (scheduler-free: the worker trims on its own cadence).
KAISEN_TRANSCRIPT_DAYS = 14
KAISEN_EVENT_DAYS = 90
KAISEN_TRANSCRIPT_CLIP = 1500
# Worker.
KAISEN_WORKER_LOCK_NAME = "picopaas-kaisen-worker"
KAISEN_WORKER_IDLE_SECONDS = 2.0
KAISEN_WORKER_BUSY_SECONDS = 0.5
# Public bundle route: fetches per client IP per window (the preview pod downloads once per boot).
KAISEN_BUNDLE_FETCH_MAX = int(os.environ.get("KAISEN_BUNDLE_FETCH_MAX", "120"))
KAISEN_BUNDLE_FETCH_WINDOW_SECONDS = 60 * 60
KAISEN_HEARTBEAT_FILE = os.environ.get("KAISEN_HEARTBEAT_FILE", "/tmp/kaisen-worker-heartbeat")  # touched by the worker; the pod's liveness probe reads it
KAISEN_HEARTBEAT_SECONDS = 30


# Hang watchdog (app/kaisen/watchdog.py). A step that makes no progress is interrupted and retried from its last
# persisted state; after KAISEN_HANG_RETRIES retries the run stops with error_reason "hung".
def _env_seconds(name: str, default: int, lo: int = 5, hi: int = 24 * 3600) -> int:
    raw = os.environ.get(name)
    if raw is None or not raw.strip():
        return default
    try:
        v = int(raw)
    except ValueError:
        raise ValueError(f"{name} must be a whole number of seconds (got {raw!r})") from None
    if not lo <= v <= hi:
        raise ValueError(f"{name} must be between {lo} and {hi} (got {v})")
    return v


KAISEN_MODEL_CALL_SECONDS = _env_seconds("KAISEN_MODEL_CALL_SECONDS", 300)  # idle (no bytes) timeout of the model HTTP stream
KAISEN_MODEL_CALL_MAX_SECONDS = _env_seconds("KAISEN_MODEL_CALL_MAX_SECONDS", 540)  # hard wall for one model call incl. its retries
KAISEN_TOOL_SECONDS = _env_seconds("KAISEN_TOOL_SECONDS", 420)  # one tool call (deploy_preview waits up to ~290 s)
KAISEN_HANG_SECONDS = _env_seconds("KAISEN_HANG_SECONDS", 600)  # no progress stamp for this long = hung
KAISEN_HANG_RETRIES = _env_seconds("KAISEN_HANG_RETRIES", 2, lo=0, hi=10)  # automatic retries (a count, not seconds)
KAISEN_HANG_MARGIN_SECONDS = 120  # the liveness heartbeat stays fresh this long past KAISEN_HANG_SECONDS
KAISEN_WATCHDOG_POLL_SECONDS = 5  # how often the worker checks an in-flight step
if KAISEN_HANG_SECONDS <= max(KAISEN_MODEL_CALL_MAX_SECONDS, KAISEN_TOOL_SECONDS):
    raise ValueError("KAISEN_HANG_SECONDS must exceed KAISEN_MODEL_CALL_MAX_SECONDS and KAISEN_TOOL_SECONDS")


# File uploads (docs/design/kaisen.md section 16). Switched on per project by a platform admin (projects.kaisen_uploads_enabled);
# the platform setting kaisen_uploads_enabled is a global kill switch for POST/PUT only (default on).
KAISEN_UPLOADS_ENABLED = os.environ.get("KAISEN_UPLOADS_ENABLED", "1") == "1"  # default of the platform kill switch
# No web search/fetch for builds whose preview has (or asks for) a database, bucket or volume (pentest K16 extension; admin-toggleable).
KAISEN_WEB_BLOCKED_WITH_APP_CREDENTIALS = os.environ.get("KAISEN_WEB_BLOCKED_WITH_APP_CREDENTIALS", "1") == "1"
KAISEN_UPLOAD_MAX_BYTES_IN = 4 * 1024 * 1024  # raw request body; enforced while streaming, so chunked bodies cannot bypass it
KAISEN_UPLOAD_MAX_BYTES_OUT = 8 * 1024 * 1024  # most the image pod may send back
KAISEN_UPLOAD_MAX_PIXELS = 8_000_000  # 8 MP (R2); checked from the header before any pixel is decoded
KAISEN_UPLOAD_MAX_EDGE_IN = 8000  # px; wider/taller inputs are refused
KAISEN_UPLOAD_MAX_EDGE = 2560  # stored images are downscaled so their longest edge is at most this
KAISEN_UPLOAD_JPEG_QUALITY = 90
KAISEN_UPLOAD_WEBP_QUALITY = 90
KAISEN_UPLOAD_MIN_LIBWEBP = (1, 3, 2)  # below this the libwebp encoder is never used (WebP input is written as PNG/JPEG)
KAISEN_UPLOAD_SVG_BYTES = 512 * 1024  # SVG input and sanitized output
KAISEN_UPLOAD_SVG_MAX_ELEMENTS = 5000
KAISEN_UPLOAD_SVG_MAX_DEPTH = 40
KAISEN_UPLOAD_SVG_MAX_IMAGES = 16  # embedded data: bitmaps per SVG (K79); each is re-encoded like an upload
KAISEN_UPLOAD_SVG_MAX_IMAGE_PIXELS = 16_000_000  # total decoded pixels of all embedded bitmaps in one SVG (each also obeys MAX_PIXELS)
KAISEN_UPLOAD_MAX_FILES = 20  # per build, both kinds
KAISEN_UPLOAD_BUILD_BYTES = 6 * 1024 * 1024  # assets per build (stored size)
KAISEN_UPLOAD_REF_BYTES = 1024 * 1024  # references per build
KAISEN_UPLOAD_PROJECT_BYTES = 40 * 1024 * 1024
KAISEN_UPLOAD_USER_BYTES = 100 * 1024 * 1024  # all builds the user created
KAISEN_UPLOAD_PLATFORM_BYTES = 2 * 1024 * 1024 * 1024
KAISEN_UPLOAD_PLATFORM_WARN_PERCENT = 80  # admin summary flags the total from here
KAISEN_UPLOAD_TEXT_BYTES = 100 * 1024  # one text reference
KAISEN_UPLOAD_READ_BYTES = 20 * 1024  # read_reference returns at most this per call
KAISEN_UPLOAD_DESC_MAX = 200
KAISEN_UPLOAD_NAME_MAX = 40  # stored base name (S1), before the extension
KAISEN_UPLOAD_ORIG_MAX = 100  # display-only original name
KAISEN_UPLOAD_KINDS = ("asset", "reference")
KAISEN_UPLOAD_ASSET_TYPES = ("png", "jpeg", "webp", "svg")
KAISEN_UPLOAD_REF_EXTS = ("css", "html", "txt", "md")
KAISEN_UPLOAD_RATE_MAX = 30  # uploads (rejected ones count) per window, per user, per project and per client IP
KAISEN_UPLOAD_RATE_WINDOW_SECONDS = 60 * 60
KAISEN_UPLOAD_IMG_TIMEOUT = 15  # seconds the API waits for the image pod
KAISEN_UPLOAD_IMG_QUEUE = 2  # conversions in flight or waiting per API pod; more get 503
KAISEN_UPLOAD_IMG_MEM_MB = 1024  # RLIMIT_AS inside the image pod (virtual size; the container limit is the real fence)
KAISEN_UPLOAD_ORPHAN_DAYS = 1  # assets of a deleted build are swept after this
KAISEN_IMGPROC_URL = os.environ.get("KAISEN_IMGPROC_URL", "http://kaisen-imgproc:8080").rstrip("/")  # same namespace Service
KAISEN_IMGPROC_PORT = 8080

# GitHub push jobs (POST /kaisen/builds/{id}/push returns 202 and a thread finishes the push).
KAISEN_PUSH_STALE_S = 15 * 60  # a push still "running" after this long (pod restarted mid-push) is reported as failed

# Admin > Projects paging (GET /admin/projects?limit=&offset=)
ADMIN_PROJECTS_PAGE_DEFAULT = 25
ADMIN_PROJECTS_PAGE_MAX = 100

# Platform banner (GET /api/banner, admin PUT /admin/banner). Defaults apply until an admin saves one. The text is
# Markdown, kept in two platform_settings rows of 255 characters (app/banner.py).
BANNER_ENABLED = True
BANNER_LEVEL = "warning"  # "info" | "warning"
BANNER_TEXT = ("**Dev/test platform.** Sign up, and if your account is approved, a PicoPaaS platform admin will reach out. "
               "No uptime guarantees; don't store personal data.")
BANNER_TEXT_MAX = 500
BANNER_LEVELS = ("info", "warning")

# Static file caching/compression (app/static_cache.py). Hashed /static/assets/* are immutable for a year; other
# /static files are unhashed so only a short max-age. gzip never applies to JSON (BREACH).
STATIC_ASSET_MAX_AGE_S = 31536000
STATIC_OTHER_MAX_AGE_S = 3600
STATIC_GZIP_MIN_BYTES = 1000  # also the minimum size for brotli
STATIC_BROTLI_QUALITY = 5  # on-the-fly level: ~gzip -9 speed, ~15% smaller; results are cached per process
STATIC_BROTLI_CACHE_ENTRIES = 32
STATIC_BROTLI_CACHE_BYTES = 8 * 1024 * 1024


# --- health advisor (app/advisor.py): every threshold the rules use lives here ---
ADVISOR_MIN_APP_AGE_S = 3600  # apps younger than this get no advice
ADVISOR_POD_SETTLE_S = 600  # metric samples taken this soon after a pod first appeared are ignored (start-up spikes)
ADVISOR_MEM_ROUND_MI = 32  # suggested memory / scratch values are rounded up to this step
ADVISOR_CPU_ROUND_M = 50  # suggested CPU values are rounded up to this step
ADVISOR_RAISE_FACTOR = 1.25  # a suggested raise is the current limit times this, rounded, capped at the ceiling
ADVISOR_USAGE_PCT = 90  # per-pod usage at or above this share of the limit counts as "at the limit"
ADVISOR_USAGE_MIN_SAMPLES = 5  # consecutive samples at the limit (mem.near_limit, cpu.saturated)
ADVISOR_CPU_SHARE_PCT = 10  # cpu.saturated also fires when this share of all samples is at the limit
ADVISOR_OOM_WINDOW_S = 24 * 3600
ADVISOR_OOM_CRITICAL_COUNT = 3  # OOM kills inside the window that make mem.oom critical
ADVISOR_LOOP_WINDOW_S = 600  # restart.loop: this many crashes inside this window
ADVISOR_LOOP_CRASHES = 3
ADVISOR_FLAP_WINDOW_S = 24 * 3600  # restart.flapping: this many crashes inside this window
ADVISOR_FLAP_CRASHES = 3
ADVISOR_ROLLBACK_CORRELATION_S = 1800  # a crash this soon after a new digest went live points at the update
ADVISOR_DISK_WINDOW_S = 7 * 24 * 3600
ADVISOR_QUOTA_WARN_PCT = 80  # database / bucket quota use: warning
ADVISOR_QUOTA_CRIT_PCT = 95  # critical (or over quota)
ADVISOR_VOLUME_WARN_PCT = 80
ADVISOR_VOLUME_CRIT_PCT = 90
ADVISOR_ADDON_UNUSED_DAYS = 7
ADVISOR_HEALTH_NONE_MIN_AGE_S = 24 * 3600  # health.none waits until the app is this old
ADVISOR_STUCK_ERROR_DAYS = 7
ADVISOR_BACKUP_INTERVAL_DAYS = {"daily": 1, "weekly": 7}
ADVISOR_BACKUP_STALE_FACTOR = 2  # no successful backup for this many intervals
ADVISOR_LOOP_RECENT_S = 1800  # a crash burst only counts as a loop while its last crash is this recent


# --- Security alerts (app/security_alerts.py): rule-based identity-velocity detection for platform admins -------------
# Why these numbers: a human admin approves/promotes a handful of accounts a day, so 10 policy actions in 10 minutes or
# 20 account changes in an hour is machine speed; a person mistyping a password never reaches 50 failures in 15 minutes
# across the whole platform; the per-email value reuses LOGIN_EMAIL_MAX_FAILS (the lockout threshold).
SECURITY_ALERT_POLL_SECONDS = 300
SECURITY_ALERT_LOOKBACK_MINUTES = 120        # audit window each run reads (must cover the longest audit rule window)
SECURITY_ALERT_MAX_ROWS = 500                # table cap: acknowledged rows go first, then the oldest
SECURITY_ALERT_ACK_RETENTION_DAYS = 30       # acknowledged alerts older than this are purged
SECURITY_ALERT_LIST_MAX = 200                # most rows one GET /admin/security-alerts returns
SECURITY_ALERT_ADMIN_BURST_ACTIONS = 10      # rule 1: admin identity/policy actions by one actor ...
SECURITY_ALERT_ADMIN_BURST_MINUTES = 10      # ... inside this many minutes
SECURITY_ALERT_ROOT_FAIL_HIGH = 5            # rule 2: root.auth_failed count that makes it high ...
SECURITY_ALERT_ROOT_FAIL_MINUTES = 15        # ... inside this many minutes
SECURITY_ALERT_NEWKEY_MINUTES = 30           # rule 3: watch a new API key's user for this long ...
SECURITY_ALERT_NEWKEY_ACTIONS = 30           # ... audited actions by that user that count as a burst
SECURITY_ALERT_LOGIN_FAILS = 50              # rule 4: login.failed across all emails ...
SECURITY_ALERT_LOGIN_MINUTES = 15            # ... inside this many minutes
SECURITY_ALERT_LOGIN_LOCKED_EMAILS = 5       # rule 4: distinct emails at LOGIN_EMAIL_MAX_FAILS failures in the window
SECURITY_ALERT_INVALID_KEY_COUNT = 100       # rule 5: invalid API keys in one one-minute counter window
SECURITY_ALERT_INVALID_KEY_PREFIX = "invalid-api-key:global:"  # AuthThrottle row keys written by app/ratelimit.py (+ minute)
SECURITY_ALERT_KAISEN_SPIKE_FACTOR = 3.0     # rule 6: today's Kaisen spend vs the prior-days daily average ...
SECURITY_ALERT_KAISEN_SPIKE_MIN_USD = 2.0    # ... and at least this much
SECURITY_ALERT_KAISEN_BASELINE_DAYS = 14
SECURITY_ALERT_KAISEN_HOUR_USD = 5.0         # rule 6: any one clock hour (also a non-owner member's own hourly spend)
SECURITY_ALERT_MASS_ACCOUNT_CHANGES = 20     # rule 7: approve/delete/reject ...
SECURITY_ALERT_MASS_ACCOUNT_MINUTES = 60     # ... inside this many minutes
ADMIN_KEY_STOP_ACTIONS_PER_HOUR = int(os.environ.get("ADMIN_KEY_STOP_ACTIONS_PER_HOUR", "10"))  # K188: stop actions per admin API key per hour; 0 = key stops off
SECURITY_ALERT_MAX_AUDIT_ROWS = 20000        # hard cap on audit rows one rule loads per run (bounds memory under a flood)

# Abuse signals (app/abuse_signals.py): admin alerts only, never an automatic suspend. Evidence is counts, ids, windows.
ABUSE_CPU_PINNED_FRACTION = 0.9              # mining: any one pod's CPU >= this fraction of the per-pod CPU limit ...
ABUSE_CPU_PINNED_HOURS = 3                   # ... for this many hours (needs METRICS_RETENTION_POINTS * METRICS_SAMPLE_SECONDS to cover it)
ABUSE_CPU_PINNED_SHARE = 0.95                # share of samples in the window that must be pinned (tolerates a dip or two)
ABUSE_CPU_MIN_COVERAGE = 0.9                 # share of the expected samples that must exist (a missing sample or two is fine)
ABUSE_CPU_EDGE_SLACK_SAMPLES = 3             # the oldest sample may be this many sampling intervals younger than the window start
# Traffic: kubelet /stats/summary pod network counters (needs RBAC nodes/stats get, deploy/platform/rbac.yaml). Off by default.
ABUSE_TRAFFIC_ENABLED = os.environ.get("ABUSE_TRAFFIC_ENABLED", "0") == "1"
ABUSE_KUBELET_PORT = 10250
ABUSE_KUBELET_TLS_VERIFY = os.environ.get("ABUSE_KUBELET_TLS_VERIFY", "1") != "0"  # verify the kubelet cert against the cluster CA
ABUSE_KUBELET_TIMEOUT_S = 8                  # per node
ABUSE_TRAFFIC_RETENTION_H = 24               # app_traffic_samples older than this are deleted
ABUSE_PROXY_WINDOW_H = 6                     # proxy rule: look at the last N hours of counter deltas ...
ABUSE_PROXY_MIN_TX_GIB = 2.0                 # ... outbound at least this much ...
ABUSE_PROXY_RATIO = 4.0                      # ... and at least this many times the inbound bytes -> medium
ABUSE_HIGH_THROUGHPUT_GIB = 10.0             # rx + tx in the window at least this much -> low

# Outbound abuse from tenant pods (app/abuse_flows.py): scans / brute force seen in Cilium Hubble flows. Admin alerts only,
# never an automatic suspend. Why these numbers: a normal app talks to a handful of APIs, a database and DNS (kube-dns is
# not "world"), so tens of distinct internet hosts in ten minutes is a lot; a scanner touches hundreds.
ABUSE_FLOWS_ENABLED = os.environ.get("ABUSE_FLOWS_ENABLED", "0") == "1"  # on in the prod deployment env only
ABUSE_FLOWS_RELAY_ADDR = os.environ.get("ABUSE_FLOWS_RELAY_ADDR", "hubble-relay.kube-system.svc:80")  # plaintext gRPC
# The relay's ring buffer holds ~90 s of flows on a busy node, so polling it misses scans: the leader instead FOLLOWS the
# flow stream (one background thread) and aggregates in memory; the job below only evaluates the aggregates.
ABUSE_FLOWS_POLL_SECONDS = 300               # leader-only evaluation job interval
ABUSE_FLOWS_WINDOW_MINUTES = 10              # rolling window the aggregates cover
ABUSE_FLOWS_MAX_NAMESPACES = 5000            # most tenant namespaces tracked at once (new ones are ignored beyond this)
ABUSE_FLOWS_CAP_FACTOR = 2                   # per namespace, each distinct set stops growing at this x its alert threshold
ABUSE_FLOWS_BACKOFF_MIN_S = 1.0              # stream reconnect backoff: first retry ...
ABUSE_FLOWS_BACKOFF_MAX_S = 60.0             # ... doubling up to this cap, with jitter
ABUSE_FLOWS_LEADER_RECHECK_S = 30            # a running stream re-checks leadership this often; a non-leader re-checks as often
ABUSE_NAMESPACE_PREFIX = "app-"              # tenant namespaces (app-<id>)
ABUSE_SCAN_DISTINCT_DSTS = 200               # new connections to this many distinct internet hosts in the window = host scan
ABUSE_SCAN_DISTINCT_PORTS = 100              # this many distinct destination ports ...
ABUSE_SCAN_PORT_MAX_HOSTS = 10               # ... on at most this many hosts = port scan
ABUSE_BRUTE_PORTS = (22, 3306, 5432, 6379, 27017, 1433, 5900)  # SSH, MySQL, PostgreSQL, Redis, MongoDB, MSSQL, VNC
ABUSE_BRUTE_DISTINCT_DSTS = 50               # new connections to one brute-force port on this many distinct hosts
ABUSE_DROPPED_MIN = 100                      # egress flows dropped by policy in the window (blocked ports such as SMTP/IRC)
ABUSE_EVIDENCE_TOP_PORTS = 3                 # destination ports kept in alert evidence (never third-party IPs)

# Wiring diagram (GET /apps/{id}/wiring): newest CPU/memory samples returned as the small series on the app node.
WIRING_SERIES_POINTS = int(os.environ.get("WIRING_SERIES_POINTS", 30))


# Kaisen browser errors (docs/design/kaisen.md "Browser errors"). Off per project unless a platform admin enables
# projects.kaisen_browser_errors_enabled; off per build unless its member turns it on. Static builds only. The runtime's
# own caps (ring of 50 events, 4 KB report bodies, 30 reports/min per client) live in images/kaisen-runtime/boot.py.
KAISEN_BROWSER_ERRORS_SHOWN_MAX = 20  # events shown to the builder per deploy_preview
KAISEN_BROWSER_ERRORS_MESSAGE_CHARS = 300  # per message / url, after escaping
KAISEN_BROWSER_ERRORS_RESULT_BYTES = 1500  # the whole section; the log tail gives up room for it
KAISEN_BROWSER_ERRORS_FETCH_BYTES = 32 * 1024  # most bytes read from /__kaisen/errors
KAISEN_BROWSER_ERRORS_TOKEN_ENV = "KAISEN_BROWSER_ERRORS_TOKEN"  # per-deploy secret, only ever in the app's env


# Outbound notifications (app/notifications.py): Slack, Discord and signed generic webhooks per app.
NOTIFY_MAX_CHANNELS_PER_APP = int(os.environ.get("NOTIFY_MAX_CHANNELS_PER_APP", 3))
NOTIFY_THROTTLE_MINUTES = int(os.environ.get("NOTIFY_THROTTLE_MINUTES", 10))  # same event on the same channel at most once per window
NOTIFY_MAX_ATTEMPTS = 4
NOTIFY_BACKOFF_SECONDS = (60, 300, 1800)  # wait before attempt 2, 3, 4
NOTIFY_TIMEOUT_SECONDS = 5.0  # read/write/pool limit for one delivery
NOTIFY_CONNECT_TIMEOUT_SECONDS = 3.0  # K230: a blackhole host costs at most this long to connect to
NOTIFY_TICK_BUDGET_SECONDS = 20.0  # K230: one scheduler tick stops starting new deliveries after this long
NOTIFY_TIMEOUT_PENALTY_SECONDS = 300  # K230: after a timeout the channel's pending rows wait this long
NOTIFY_BATCH = 50  # most deliveries one scheduler tick sends
NOTIFY_POLL_SECONDS = 20
NOTIFY_MESSAGE_CHARS = 300
NOTIFY_URL_MAX_CHARS = 512
NOTIFY_NAME_MAX_CHARS = 60
NOTIFY_OUTBOX_RETENTION_DAYS = 7
NOTIFY_TEST_PER_HOUR = 5  # "send test" calls per user per hour
NOTIFY_TEST_WINDOW_SECONDS = 3600
SLEEP_WAKE_PER_HOUR = 10  # sleep + wake calls per app per hour (K235); past it: 429
SLEEP_WAKE_WINDOW_SECONDS = 3600
NOTIFY_SIGNATURE_HEADER = "X-PicoPaaS-Signature"
NOTIFY_TIMESTAMP_HEADER = "X-PicoPaaS-Timestamp"

# Inbound deploy hook (app/deploy_hook.py, POST /hooks/deploy/{token}). The token is `<prefix><64 hex>`, stored hashed.
DEPLOY_HOOK_PREFIX = "pp_dh_"
DEPLOY_HOOK_TAG_MAX = 128  # longest image tag the hook accepts
DEPLOY_HOOK_IP_MAX = int(os.environ.get("DEPLOY_HOOK_IP_MAX", "30"))  # any call per client IP per window
DEPLOY_HOOK_IP_WINDOW_SECONDS = 60
DEPLOY_HOOK_INVALID_MAX = int(os.environ.get("DEPLOY_HOOK_INVALID_MAX", "10"))  # unknown tokens per client IP per window
DEPLOY_HOOK_INVALID_WINDOW_SECONDS = 10 * 60
DEPLOY_HOOK_TOKEN_MAX = int(os.environ.get("DEPLOY_HOOK_TOKEN_MAX", "12"))  # valid calls per hook per window
DEPLOY_HOOK_TOKEN_WINDOW_SECONDS = 60

# Scheduled jobs (cron) and one-off runs (app/jobs.py, app/routers/jobs.py). Job pods run the app's pod spec and count in its quota.
JOBS_MAX_PER_APP = int(os.environ.get("JOBS_MAX_PER_APP", "3"))
JOB_MIN_INTERVAL_MINUTES = int(os.environ.get("JOB_MIN_INTERVAL_MINUTES", "5"))  # shortest gap between two firings of a schedule
JOB_NAME_MAX = 40
JOB_COMMAND_MAX_ARGS = 32
JOB_ARG_MAX = 1024  # characters per argument
JOB_COMMAND_MAX_TOTAL = 4096  # characters over all arguments
JOB_SCHEDULE_MAX = 100
JOB_DEADLINE_SECONDS = int(os.environ.get("JOB_DEADLINE_SECONDS", "600"))  # activeDeadlineSeconds default
JOB_DEADLINE_MAX_SECONDS = 3600  # a run may ask for a longer deadline than the default, never beyond this
JOB_STARTING_DEADLINE_SECONDS = 600  # CronJob startingDeadlineSeconds: a firing missed by more than this is skipped (long enough for a briefly Pending job to start)
JOB_POD_REQUEST_CPU_M = 25  # job / run pods request this little (limits stay the app's), so they don't squeeze the one node's schedulable memory
JOB_POD_REQUEST_MEMORY_MI = 64
JOB_PRIORITY_CLASS = "picopaas-job"  # negative-priority PriorityClass (deploy/): job pods are the first to be preempted
JOBS_MAX_ACTIVE_CLUSTER = int(os.environ.get("JOBS_MAX_ACTIVE_CLUSTER", "3"))  # one-off runs active at once across the platform
JOBS_JITTER_MINUTES = int(os.environ.get("JOBS_JITTER_MINUTES", "10"))  # a schedule on minute 0 is shifted by 0..N-1 minutes per app
JOB_BACKOFF_LIMIT = 0  # no retries: a failed command is reported, not repeated
JOB_HISTORY_SUCCESS = 3  # successfulJobsHistoryLimit
JOB_HISTORY_FAILED = 3  # failedJobsHistoryLimit
JOB_TTL_SECONDS = 3600  # ttlSecondsAfterFinished: Jobs (and their logs) vanish an hour after finishing
RUN_MAX_PER_DAY = int(os.environ.get("RUN_MAX_PER_DAY", "30"))  # one-off runs per app per rolling 24 hours
RUN_EXPIRY_GRACE_SECONDS = 15  # past started_at + timeout, a run the Job has not reported is marked failed and its Job deleted
RUN_HISTORY_KEEP = 30  # run records kept per app
RUN_LOG_TAIL_DEFAULT = 200
RUN_LOG_TAIL_MAX = 1000
RUN_LOG_MAX_BYTES = 64 * 1024  # log text returned per request
JOB_HISTORY_LIST_MAX = 10  # runs listed per cron job

# Project spend view (GET /projects/{id}/kaisen/spend): rolling windows in days, and the one used when ?window is omitted.
KAISEN_SPEND_WINDOWS = {"1d": 1, "7d": 7, "30d": 30}
KAISEN_SPEND_DEFAULT_WINDOW = "7d"
KAISEN_SPEND_SERIES_DAYS = 30


# --- app logs on the request path (app/log_fetch.py, GET /apps/{id}/logs) ---
# Per-process in-memory only (2 replicas, each keeps its own; no shared cache, no log content in the DB).
LOGS_READ_TIMEOUT_S = 2.0  # the request stops waiting for Kubernetes after this; the read finishes in the background
LOGS_FALLBACK_MAX_ENTRIES = 64  # last good result per (app namespace, tail, pod), served as stale after a timeout/error (LRU)
LOGS_FALLBACK_MAX_BYTES = 8 * 1024 * 1024  # total log text kept in that fallback cache
LOGS_FALLBACK_MAX_AGE_S = 300  # a fallback older than this is dropped, not served
LOG_FETCH_MAX_INFLIGHT = 8  # reads running or queued at once; beyond this, serve the stale/partial fallback at once
LOGS_READ_WORKERS = 8  # threads for the bounded log reads
LOGS_POD_LIST_TTL_S = 10  # pod listing/selection per namespace reused for this long (log lines are always read fresh)
LOGS_POD_LIST_MAX_ENTRIES = 256
