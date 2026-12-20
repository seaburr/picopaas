"""PicoPaaS app foundation v1: sign-in, sessions, CSRF, admin portal and audit for FastAPI. See README.md.

Platform-maintained and read-only to the builder. Needs Python 3.11+, FastAPI and SQLAlchemy Core 2.x.
"""
from __future__ import annotations

import time
from typing import Any, Mapping

from fastapi import FastAPI
from sqlalchemy.engine import Engine
from starlette.responses import HTMLResponse

from . import admin as _admin
from . import auth as _auth
from .audit import Audit, Throttle
from .auth import AuthRequired, current_user, require_role, require_user
from .config import VERSION, FoundationConfig, FoundationConfigError
from .csrf import CsrfMiddleware
from .db import Db, register_migration
from .pages import CSP, Safe, default_layout
from .service import AuthService, User

__all__ = ["Foundation", "FoundationConfigError", "User", "current_user", "require_user", "require_role",
           "register_migration", "Safe", "VERSION"]


class Foundation:
    """Foundation(app, config): wires sign-in pages, session and CSRF middleware, /admin and /__foundation/health.

    config is the "foundation" object of kaisen.json (signup, roles, trusted_proxies) plus optional
    database_url / sqlite_path. env defaults to os.environ.
    """

    def __init__(self, app: FastAPI, config: Mapping[str, Any] | None = None, *, env: Mapping[str, str] | None = None,
                 engine: Engine | None = None):
        import os
        env = os.environ if env is None else env
        self.cfg = FoundationConfig.from_dict(config, env)
        self.now = lambda: int(time.time())  # tests may replace it
        self.layout = default_layout
        self.admin_nav: list[tuple[str, str]] = []  # extension point: (label, path) links in the portal nav
        self.telemetry = None  # extension point (F3)
        self.db = Db(self.cfg, env, engine)
        self.db.migrate()
        self.audit = Audit(self)
        self.throttle = Throttle(self)
        self.auth = AuthService(self)
        self.auth.bootstrap()
        app.state.foundation = self
        app.add_exception_handler(AuthRequired, _auth.auth_required_handler)
        app.add_middleware(CsrfMiddleware, fd=self)
        app.include_router(_auth.build_router(self))
        app.include_router(_admin.build_router(self))

    def set_layout(self, layout) -> None:
        """Replace the page chrome: layout(title, body_html, nav) -> Safe. Handlers stay the foundation's."""
        self.layout = layout

    def page(self, title: str, body: Safe, status: int = 200, nav=None, no_referrer: bool = False) -> HTMLResponse:
        headers = {"Content-Security-Policy": CSP, "Cache-Control": "no-store", "X-Content-Type-Options": "nosniff"}
        if no_referrer:
            headers["Referrer-Policy"] = "no-referrer"
        return HTMLResponse(str(self.layout(title, body, nav)), status_code=status, headers=headers)

    def csrf_token(self, request) -> str | None:
        """The signed-in session's CSRF token, for X-CSRF-Token on non-browser clients."""
        u = current_user(request)
        return u.csrf_token if u else None
