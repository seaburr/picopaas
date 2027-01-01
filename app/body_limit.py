"""A limit for request bodies, checked before a route reads them (K258). Kaisen's uploads have their own, larger one."""
import re

from fastapi.exception_handlers import request_validation_exception_handler
from fastapi.exceptions import RequestValidationError
from starlette.exceptions import HTTPException
from starlette.requests import Request
from starlette.responses import JSONResponse, Response
from starlette.types import ASGIApp, Receive, Scope, Send

OPEN = 64 * 1024  # bytes that anybody may send
MOST = 4 * 1024 * 1024  # a request with a session or a key
TOO_LONG = "The request is too large."
MOST_ERRORS = 20  # in one answer
_SEEN = "picopaas.body"
_UPLOAD = re.compile(r"/kaisen/builds/\d+/uploads(?:/\d+)?/?")


class BodyLimitMiddleware:
    def __init__(self, app: ASGIApp) -> None:
        self.app = app

    async def __call__(self, scope: Scope, receive: Receive, send: Send) -> None:
        if scope["type"] != "http" or _UPLOAD.fullmatch(scope["path"]):
            await self.app(scope, receive, send)
            return
        headers = dict(scope["headers"])
        # An account can use the routes under /auth before anybody approved it, and none of them needs a long body.
        known = (b"cookie" in headers or b"authorization" in headers) and not scope["path"].startswith("/auth/")
        most = MOST if known else OPEN
        declared = headers.get(b"content-length", b"")
        if declared.isdigit() and int(declared) > most:
            await JSONResponse({"detail": TOO_LONG}, status_code=413)(scope, receive, send)
            return
        seen = 0

        async def counted():  # a chunked body carries no Content-Length
            nonlocal seen
            message = await receive()
            seen += len(message.get("body", b""))
            scope[_SEEN] = seen
            if seen > most:
                raise HTTPException(status_code=413, detail=TOO_LONG)
            return message

        await self.app(scope, counted, send)


async def invalid_body(request: Request, exc: RequestValidationError) -> Response:
    """FastAPI's 422, which has one entry for each thing that's wrong and repeats what was sent. Kept small here: a body
    with a hundred thousand unknown fields would be answered with many times its size."""
    errors = list(exc.errors())[:MOST_ERRORS]
    if request.scope.get(_SEEN, 0) > OPEN:
        errors = [{**e, "input": None} for e in errors]
    return await request_validation_exception_handler(request, RequestValidationError(errors))
