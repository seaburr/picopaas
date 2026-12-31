"""A limit for request bodies, checked before a route reads them (K258). Kaisen's uploads have their own, larger one."""
import re

from starlette.exceptions import HTTPException
from starlette.responses import JSONResponse
from starlette.types import ASGIApp, Receive, Scope, Send

OPEN = 64 * 1024  # bytes that anybody may send
MOST = 4 * 1024 * 1024  # a request with a session or a key
TOO_LONG = "The request is too large."
_UPLOAD = re.compile(r"/kaisen/builds/\d+/uploads(?:/\d+)?/?")


class BodyLimitMiddleware:
    def __init__(self, app: ASGIApp) -> None:
        self.app = app

    async def __call__(self, scope: Scope, receive: Receive, send: Send) -> None:
        if scope["type"] != "http" or _UPLOAD.fullmatch(scope["path"]):
            await self.app(scope, receive, send)
            return
        headers = dict(scope["headers"])
        most = MOST if b"cookie" in headers or b"authorization" in headers else OPEN
        declared = headers.get(b"content-length", b"")
        if declared.isdigit() and int(declared) > most:
            await JSONResponse({"detail": TOO_LONG}, status_code=413)(scope, receive, send)
            return
        seen = 0

        async def counted():  # a chunked body carries no Content-Length
            nonlocal seen
            message = await receive()
            seen += len(message.get("body", b""))
            if seen > most:
                raise HTTPException(status_code=413, detail=TOO_LONG)
            return message

        await self.app(scope, counted, send)
