"""Caching and compression for the SPA's static files (ASGI middleware; in app/main.py it sits outside spa_on_navigation/host_routing, inside metrics and robots_and_noindex).

- /static/assets/* is content-hashed by Vite: one year, immutable. Only on 200/304, so a 404 is never cached hard.
- Other /static/* files are not hashed: a short max-age, never immutable.
- Brotli (when the client sends Accept-Encoding: br) or gzip, only for /static/* and browser navigations (the SPA
  index.html and the HTML pages). JSON API responses are never compressed (BREACH: they carry per-user secrets).
  Brotli results are kept in a small in-process LRU keyed by body checksum, so a hashed asset is compressed once per
  process, not once per request. Both merge Vary: Accept-Encoding.
"""
import hashlib
import re
from collections import OrderedDict

import brotli
from starlette.datastructures import MutableHeaders
from starlette.middleware.gzip import GZipMiddleware
from starlette.types import ASGIApp, Message, Receive, Scope, Send

from app import config

ASSETS_PREFIX = "/static/assets/"
STATIC_PREFIX = "/static/"


def _header(scope: Scope, name: bytes) -> str:
    for k, v in scope.get("headers", []):
        if k == name:
            return v.decode("latin-1")
    return ""


def _wants_html(scope: Scope) -> bool:
    accept = _header(scope, b"accept")
    first = accept.split(",", 1)[0].split(";", 1)[0].strip().lower()
    if first == "application/json" or first.endswith("+json"):
        return False
    mode = _header(scope, b"sec-fetch-mode")
    return mode == "navigate" if mode else accept.startswith("text/html")


_BR_TOKEN = re.compile(r"(?:^|,)\s*br\s*(?:;\s*q=([0-9.]+))?\s*(?:,|$)", re.I)


def _accepts_br(scope: Scope) -> bool:
    m = _BR_TOKEN.search(_header(scope, b"accept-encoding"))
    if not m:
        return False
    try:
        return m.group(1) is None or float(m.group(1)) > 0
    except ValueError:
        return False


class BrotliMiddleware:
    """Brotli for responses worth compressing; the body is buffered (static files and HTML pages are small) and the
    compressed bytes are cached per sha256 digest in a bounded LRU (entries and bytes)."""

    def __init__(self, app: ASGIApp, minimum_size: int) -> None:
        self.app = app
        self.minimum_size = minimum_size
        self._cache: "OrderedDict[bytes, bytes]" = OrderedDict()
        self._cache_bytes = 0

    def _compress(self, body: bytes) -> bytes:
        key = hashlib.sha256(body).digest()
        hit = self._cache.get(key)
        if hit is not None:
            self._cache.move_to_end(key)
            return hit
        out = brotli.compress(body, quality=config.STATIC_BROTLI_QUALITY)
        self._cache[key] = out
        self._cache_bytes += len(out)
        while self._cache and (len(self._cache) > config.STATIC_BROTLI_CACHE_ENTRIES
                               or self._cache_bytes > config.STATIC_BROTLI_CACHE_BYTES):
            _, old = self._cache.popitem(last=False)
            self._cache_bytes -= len(old)
        return out

    async def __call__(self, scope: Scope, receive: Receive, send: Send) -> None:
        start: Message = {}
        chunks: list[bytes] = []

        async def wrapper(message: Message) -> None:
            nonlocal start
            if message["type"] == "http.response.start":
                headers = MutableHeaders(raw=list(message["headers"]))
                ctype = headers.get("content-type", "")
                if (message["status"] != 200 or "content-encoding" in headers or ctype.startswith("text/event-stream")
                        or scope["method"] == "HEAD"):
                    await send(message)
                    start = {"passthrough": True}
                    return
                start = message
            elif start.get("passthrough"):
                await send(message)
            elif message["type"] == "http.response.body":
                chunks.append(message.get("body", b""))
                if message.get("more_body"):
                    return
                body = b"".join(chunks)
                headers = MutableHeaders(raw=list(start["headers"]))
                headers.add_vary_header("Accept-Encoding")
                if len(body) >= self.minimum_size:
                    body = self._compress(body)
                    headers["content-encoding"] = "br"
                headers["content-length"] = str(len(body))
                await send({**start, "headers": headers.raw})
                await send({"type": "http.response.body", "body": body})
            else:
                await send(message)

        await self.app(scope, receive, wrapper)


class StaticCacheMiddleware:
    def __init__(self, app: ASGIApp) -> None:
        self.app = app
        self.br = BrotliMiddleware(app, config.STATIC_GZIP_MIN_BYTES)
        self.gzip = GZipMiddleware(app, minimum_size=config.STATIC_GZIP_MIN_BYTES)

    async def __call__(self, scope: Scope, receive: Receive, send: Send) -> None:
        if scope["type"] != "http" or scope["method"] not in ("GET", "HEAD"):
            await self.app(scope, receive, send)
            return
        path = scope["path"]
        is_static = path.startswith(STATIC_PREFIX)
        if is_static:
            if path.startswith(ASSETS_PREFIX):
                value = f"public, max-age={config.STATIC_ASSET_MAX_AGE_S}, immutable"
            else:
                value = f"public, max-age={config.STATIC_OTHER_MAX_AGE_S}"
            inner_send = send

            async def send(message: Message) -> None:  # noqa: F811
                if message["type"] == "http.response.start" and message["status"] in (200, 304):
                    headers = list(message.get("headers", []))
                    if not any(k.lower() == b"cache-control" for k, _ in headers):  # keep a route's own choice
                        headers.append((b"cache-control", value.encode()))
                        message = {**message, "headers": headers}
                await inner_send(message)

        if is_static or _wants_html(scope):
            await (self.br if _accepts_br(scope) else self.gzip)(scope, receive, send)
        else:
            await self.app(scope, receive, send)
