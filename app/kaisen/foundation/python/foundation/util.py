"""Small helpers: tokens, names, redirect safety, client address."""
from __future__ import annotations

import hashlib
import re
import secrets
from urllib.parse import unquote, urlsplit

from .config import RESERVED_NAMES

USERNAME_RE = re.compile(r"^[a-z0-9][a-z0-9._@+-]{2,63}$")


def sha256_hex(value: str) -> str:
    return hashlib.sha256(value.encode("utf-8")).hexdigest()


def new_token() -> str:
    return secrets.token_urlsafe(32)


def norm_username(value: object) -> str | None:
    """Lowercase and strip; None when the name isn't acceptable."""
    if not isinstance(value, str):
        return None
    v = value.strip().lower()
    return v if USERNAME_RE.match(v) else None


def is_reserved(name: str, roles: list[str]) -> bool:
    return name in RESERVED_NAMES or name in roles


def safe_next(value: object, default: str = "/") -> str:
    """Return value only if it is a plain same-site path; otherwise default.

    Rejects scheme/host forms, backslashes, control characters and anything that is protocol-relative
    after up to two rounds of percent-decoding (browsers treat /\\host and /<tab>/host like //host).
    """
    if not isinstance(value, str) or not value or len(value) > 512:
        return default
    variants = [value]
    cur = value
    for _ in range(2):
        cur = unquote(cur)
        variants.append(cur)
    for v in variants:
        if "\\" in v or any(ord(c) < 32 or ord(c) == 127 for c in v):
            return default
        if v.startswith("//"):
            return default
    if not value.startswith("/"):
        return default
    for v in variants:
        parts = urlsplit(v)
        if parts.scheme or parts.netloc:
            return default
    return value


def client_addr(request, trusted_proxies: int) -> str:
    """The socket peer, or the Nth-from-last X-Forwarded-For hop when N trusted proxies sit in front."""
    peer = request.client.host if request.client else "unknown"
    if trusted_proxies <= 0:
        return peer[:64]
    hops = [h.strip() for h in request.headers.get("x-forwarded-for", "").split(",") if h.strip()]
    if len(hops) >= trusted_proxies:
        return hops[-trusted_proxies][:64]
    return peer[:64]


def wants_json(request) -> bool:
    return "application/json" in request.headers.get("accept", "") or request.url.path.startswith("/api/")
