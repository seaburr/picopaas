"""CSRF for every unsafe method, in middleware so a forgotten route is still covered.

Sibling apps share one registrable domain, so "same-site" is NOT trusted: only same-origin counts.
Order: Sec-Fetch-Site (same-origin / none pass, anything else fails); else Origin must equal this
request's origin; else (no browser headers) the per-session token in X-CSRF-Token must match.
"""
from __future__ import annotations

import hmac
from urllib.parse import urlsplit

from starlette.middleware.base import BaseHTTPMiddleware
from starlette.responses import JSONResponse

from .config import SESSION_COOKIE

SAFE_METHODS = ("GET", "HEAD", "OPTIONS")
_DEFAULT_PORTS = {"http": 80, "https": 443}


def _origin_tuple(scheme: str, netloc: str):
    parts = urlsplit(f"{scheme}://{netloc}")
    try:
        host, port = (parts.hostname or "").lower(), parts.port
    except ValueError:
        return None
    return scheme, host, port or _DEFAULT_PORTS.get(scheme)


def request_scheme(request, trusted_proxies: int) -> str:
    if trusted_proxies > 0:
        v = request.headers.get("x-forwarded-proto", "").split(",")[-1].strip().lower()
        if v in ("http", "https"):
            return v
    return request.url.scheme


def request_origin(request, trusted_proxies: int) -> str:
    return f"{request_scheme(request, trusted_proxies)}://{request.headers.get('host', request.url.netloc)}"  # nosemgrep: python.flask.security.audit.directly-returned-format-string.directly-returned-format-string  # plain str helper for an origin string, not a Flask template/HTML response


def origin_ok(request, trusted_proxies: int) -> bool | None:
    """True/False when an Origin header decides it, None when there is none."""
    origin = request.headers.get("origin")
    if origin is None:
        return None
    if origin == "null":
        return False
    p = urlsplit(origin)
    if p.scheme not in ("http", "https") or not p.netloc or p.path not in ("", "/") or p.query or p.fragment:
        return False
    want = _origin_tuple(request_scheme(request, trusted_proxies), request.headers.get("host", request.url.netloc))
    got = _origin_tuple(p.scheme, p.netloc)
    return want is not None and got == want


class CsrfMiddleware(BaseHTTPMiddleware):
    def __init__(self, app, fd):
        super().__init__(app)
        self.fd = fd

    async def dispatch(self, request, call_next):
        if request.method in SAFE_METHODS:
            return await call_next(request)
        if (self.fd.cfg.csrf_exempt_prefixes and SESSION_COOKIE not in request.cookies
                and request.url.path.startswith(self.fd.cfg.csrf_exempt_prefixes)):
            return await call_next(request)  # prefixes are whole segments ending in "/" (validated at start-up)
        if not await self._allowed(request):
            return JSONResponse({"detail": "cross-site request blocked"}, status_code=403)
        return await call_next(request)

    async def _allowed(self, request) -> bool:
        site = request.headers.get("sec-fetch-site")
        if site is not None:
            return site in ("same-origin", "none")
        decided = origin_ok(request, self.fd.cfg.trusted_proxies)
        if decided is not None:
            return decided
        token = request.headers.get("x-csrf-token")
        cookie = request.cookies.get(SESSION_COOKIE)
        if not token or not cookie:
            return False
        from starlette.concurrency import run_in_threadpool
        expected = await run_in_threadpool(self.fd.auth.csrf_for_cookie, cookie)
        return bool(expected) and hmac.compare_digest(expected, token)

