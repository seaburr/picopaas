"""Foundation settings and every cap in one place (this package can't import the platform's app.config)."""
from __future__ import annotations

import os
import re
from dataclasses import dataclass, field
from typing import Any, Mapping

VERSION = 1

SESSION_COOKIE = "__Host-session"
SESSION_IDLE_S = 14 * 86400
SESSION_ABS_S = 30 * 86400
SESSION_TOUCH_S = 300
MAX_SESSIONS_PER_USER = 10

PASSWORD_MIN = 10
PASSWORD_MAX = 256
ADMIN_PASSWORD_MIN = 16
SCRYPT_N = 2 ** 15
SCRYPT_R = 8
SCRYPT_P = 1
SCRYPT_MAXMEM = 64 * 1024 * 1024  # n=2^15, r=8 needs ~32 MiB; the stdlib default limit (32 MiB) is too tight
HASH_CONCURRENCY = 2  # parallel scrypt calls; the app has a 384 MB limit
HASH_WAIT_S = 5  # a request waits this long for a hash slot, then answers 503

MAX_USERS = 500
MAX_OUTSTANDING_INVITES = 100
INVITE_TTL_S = 7 * 86400
RESET_TTL_S = 24 * 3600
MAX_ROLES = 8
MAX_TRUSTED_PROXIES = 5
SIGNUP_POLICIES = ("closed", "invite", "open")
DEFAULT_SIGNUP_ROLE = "user"

THROTTLE_WINDOW_S = 900
ACCOUNT_FAIL_LIMIT = 10
ADDRESS_FAIL_LIMIT = 30
SIGNUP_ADDR_LIMIT = 5

# Byte budgets (estimated row size x rows, enforced on write); target total well under 5 MB.
AUDIT_BUDGET_BYTES = 2_000_000
AUDIT_ROW_BYTES = 200
THROTTLE_BUDGET_BYTES = 500_000
THROTTLE_ROW_BYTES = 100
PRUNE_CHECK_EVERY = 25  # new rows between budget checks
PRUNE_DAILY_S = 86400
AUDIT_RETENTION_S = 90 * 86400
AUDIT_FAILED_RETENTION_S = 14 * 86400
AUDIT_PAGE_SIZE = 100
ADMIN_PAGE_SIZE = 100

MAX_FORM_BYTES = 32 * 1024

TEST_ACCOUNT_NAME = "fd-platform-test"
RESERVED_NAMES = frozenset({"admin", "administrator", "root", "system", "support", TEST_ACCOUNT_NAME})
ROLE_RE = re.compile(r"^[a-z][a-z0-9_-]{0,31}$")
EXEMPT_PREFIX_RE = re.compile(r"^/[A-Za-z0-9._~-]+(/[A-Za-z0-9._~-]+)*/$")
PROTECTED_PATHS = ("/login", "/logout", "/signup", "/invite", "/reset", "/account", "/admin", "/__foundation")
ADMIN_RESET_ENV = "FOUNDATION_ADMIN_RESET"


class FoundationConfigError(RuntimeError):
    pass


@dataclass
class FoundationConfig:
    signup: str = "closed"
    roles: list[str] = field(default_factory=list)
    trusted_proxies: int = 0
    database_url: str | None = None
    sqlite_path: str | None = None
    csrf_exempt_prefixes: tuple[str, ...] = ()
    admin_password: str | None = None
    admin_reset: bool = False
    database_engine: str | None = None
    test_password: str | None = None

    @property
    def valid_roles(self) -> list[str]:
        return ["admin", DEFAULT_SIGNUP_ROLE] + [r for r in self.roles if r not in ("admin", DEFAULT_SIGNUP_ROLE)]

    @classmethod
    def from_dict(cls, data: Mapping[str, Any] | None, env: Mapping[str, str] | None = None) -> "FoundationConfig":
        data = dict(data or {})
        env = os.environ if env is None else env
        signup = data.get("signup", "closed")
        if signup not in SIGNUP_POLICIES:
            raise FoundationConfigError(f"signup must be one of {', '.join(SIGNUP_POLICIES)}")
        roles = data.get("roles") or []
        if not isinstance(roles, list) or len(roles) > MAX_ROLES:
            raise FoundationConfigError(f"roles must be a list of at most {MAX_ROLES} names")
        for r in roles:
            if not isinstance(r, str) or not ROLE_RE.match(r):
                raise FoundationConfigError("role names are lowercase letters, digits, - and _ (max 32)")
        tp = data.get("trusted_proxies", 0)
        if env.get("FOUNDATION_TRUSTED_PROXIES") not in (None, ""):  # platform-owned: the deploy sets it
            try:
                tp = int(env["FOUNDATION_TRUSTED_PROXIES"])
            except ValueError:
                raise FoundationConfigError("FOUNDATION_TRUSTED_PROXIES must be an integer") from None
        if not isinstance(tp, int) or isinstance(tp, bool) or not 0 <= tp <= MAX_TRUSTED_PROXIES:
            raise FoundationConfigError(f"trusted_proxies must be an integer 0..{MAX_TRUSTED_PROXIES}")
        prefixes = data.get("csrf_exempt_prefixes") or ()
        if not isinstance(prefixes, (list, tuple)):
            raise FoundationConfigError("csrf_exempt_prefixes must be a list")
        for pre in prefixes:
            if not isinstance(pre, str) or not EXEMPT_PREFIX_RE.match(pre) or {".", ".."} & set(pre.split("/")):
                raise FoundationConfigError("csrf_exempt_prefixes entries look like /webhooks/ (a whole path segment, trailing slash)")
            for prot in PROTECTED_PATHS:
                if pre.startswith(prot + "/") or (prot + "/").startswith(pre):
                    raise FoundationConfigError(f"csrf_exempt_prefixes may not overlap {prot}")
        admin_pw = env.get("FOUNDATION_ADMIN_PASSWORD") or env.get("KAISEN_ADMIN_PASSWORD") or None
        return cls(
            signup=signup,
            roles=list(dict.fromkeys(roles)),
            trusted_proxies=tp,
            database_url=data.get("database_url"),
            sqlite_path=data.get("sqlite_path"),
            csrf_exempt_prefixes=tuple(prefixes),
            admin_password=admin_pw,
            admin_reset=env.get(ADMIN_RESET_ENV) == "1",
            database_engine=data.get("database_engine"),
            test_password=env.get("KAISEN_FOUNDATION_TEST_PASSWORD") or None,
        )
