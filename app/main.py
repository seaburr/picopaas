import os
import time
from contextlib import asynccontextmanager
from pathlib import Path
from typing import Optional

import hmac

from fastapi import Depends, FastAPI, HTTPException, Request
from fastapi.exceptions import RequestValidationError
from fastapi.openapi.docs import get_redoc_html, get_swagger_ui_html
from fastapi.openapi.utils import get_openapi
from fastapi.responses import Response, FileResponse, HTMLResponse, JSONResponse, PlainTextResponse, RedirectResponse
from fastapi.staticfiles import StaticFiles

from sqlalchemy import or_

from html import escape as html_escape

from sqlalchemy.orm import Session

from app import config, logging_setup, platform_settings, seo
from app import models, metrics
from app.body_limit import BodyLimitMiddleware, invalid_body
from app.dependencies import _user_from_request
from app.db import Base, engine, get_db
from app import banner as banner_module
from app.static_cache import StaticCacheMiddleware
from app.routers import root as root_router
from app.routers import advice, admin, admin_abuse, admin_diag, admin_security, admin_docs, docs as docs_router, api_keys, app_ops, apps, auth, hooks as hooks_router, sleep as sleep_router, backups, bootstrap as bootstrap_router, admin_settings, projects as projects_router, kaisen as kaisen_router, kaisen_uploads as kaisen_uploads_router, notifications as notifications_router, jobs as jobs_router, spec, templates, usage, wiring

logging_setup.configure()
if config.K174_GUARD:
    from app import db_locking
    db_locking.install_guard()

# No Alembic auto-run here: migrations are applied explicitly (`alembic upgrade head`).
# create_all is a no-op against tables that already exist, which keeps the SQLite
# test suite (in-memory, no migrations run) working without duplicating schema logic.
Base.metadata.create_all(bind=engine)

@asynccontextmanager
async def lifespan(_app: FastAPI):
    # Scheduler/bootstrap are opt-in so tests and `uvicorn --reload` stay inert.
    sched = None
    if os.environ.get("RECONCILER_ENABLED") == "1":
        from app import scheduler

        scheduler.rotate_encrypted_data()
        scheduler.bootstrap_db_server()
        scheduler.bootstrap_pg_server()
        sched = scheduler.start_scheduler()
        from app import abuse_flows

        abuse_flows.start_stream()  # leader-only follow of the Hubble flow stream (no-op unless ABUSE_FLOWS_ENABLED)
    try:
        yield
    finally:
        if sched is not None:
            from app import abuse_flows

            abuse_flows.stop_stream()
        if sched is not None:
            sched.shutdown(wait=False)


# The built-in docs URLs are off: /docs, /redoc and /openapi.json are registered below and answer only to a signed-in
# active user (anyone else gets the same 404 as an unknown path). The repo is public, so this is hygiene, not a control.
app = FastAPI(title="PicoPaaS API", lifespan=lifespan, docs_url=None, redoc_url=None, openapi_url=None)

app.include_router(auth.router)
app.include_router(bootstrap_router.router)
app.include_router(apps.router)
app.include_router(projects_router.router)
app.include_router(kaisen_router.router)
app.include_router(kaisen_uploads_router.router)
app.include_router(kaisen_uploads_router.admin_router)
app.include_router(notifications_router.router)
app.include_router(app_ops.router)
app.include_router(jobs_router.router)
app.include_router(hooks_router.router)
app.include_router(sleep_router.router)
app.include_router(advice.router)
app.include_router(advice.admin_router)
app.include_router(backups.router)
app.include_router(usage.router)
app.include_router(wiring.router)
app.include_router(api_keys.router)
app.include_router(spec.router)
app.include_router(templates.router)
app.include_router(admin.router)
app.include_router(admin_settings.router)
app.include_router(banner_module.public_router)
app.include_router(banner_module.admin_router)
app.include_router(admin_diag.router)
app.include_router(admin_security.router)
app.include_router(admin_abuse.router)
app.include_router(backups.admin_router)
app.include_router(admin_docs.router)
app.include_router(docs_router.router)
app.include_router(root_router.router)


# Never in the served schema, for anyone: platform-admin and root routes (filtered by path prefix, so a new admin
# router is covered without touching this).
HIDDEN_SCHEMA_PREFIXES = ("/admin", "/root")


def _schema_refs(node, acc: set) -> None:
    if isinstance(node, dict):
        ref = node.get("$ref")
        if isinstance(ref, str) and ref.startswith("#/components/schemas/"):
            acc.add(ref.rsplit("/", 1)[1])
        for v in node.values():
            _schema_refs(v, acc)
    elif isinstance(node, list):
        for v in node:
            _schema_refs(v, acc)


def public_openapi() -> dict:
    """The OpenAPI document minus every /admin and /root path, and minus the component schemas only they used."""
    if app.openapi_schema is None:
        full = get_openapi(title=app.title, version=app.version, routes=app.routes)
        full["paths"] = {p: v for p, v in full["paths"].items() if not p.startswith(HIDDEN_SCHEMA_PREFIXES)}
        comps = full.get("components", {}).get("schemas", {})
        used: set = set()
        _schema_refs(full["paths"], used)
        todo = list(used)
        while todo:  # keep schemas referenced by kept schemas, too
            more: set = set()
            _schema_refs(comps.get(todo.pop(), {}), more)
            todo.extend(more - used)
            used |= more
        if comps:
            full["components"]["schemas"] = {k: v for k, v in comps.items() if k in used}
        app.openapi_schema = full
    return app.openapi_schema


app.openapi = public_openapi  # type: ignore[method-assign]


def _docs_user_or_404(request: Request, db) -> None:
    user = _user_from_request(request, db)
    if user is None or user.status != "active":
        raise HTTPException(status_code=404, detail="Not Found")  # same body as an unknown path


@app.get("/openapi.json", include_in_schema=False)
def openapi_json(request: Request, db=Depends(get_db)):
    _docs_user_or_404(request, db)
    return JSONResponse(app.openapi(), headers={"Cache-Control": "no-store"})


@app.get("/docs", include_in_schema=False)
def swagger_docs(request: Request, db=Depends(get_db)):
    _docs_user_or_404(request, db)
    return get_swagger_ui_html(openapi_url="/openapi.json", title=f"{app.title} - Swagger UI")


@app.get("/redoc", include_in_schema=False)
def redoc_docs(request: Request, db=Depends(get_db)):
    _docs_user_or_404(request, db)
    return get_redoc_html(openapi_url="/openapi.json", title=f"{app.title} - ReDoc")


@app.get("/healthz")
def healthz():
    return {"status": "ok"}


@app.get("/metrics", include_in_schema=False)
def metrics_endpoint(request: Request, db=Depends(get_db)):
    """Prometheus metrics (app/metrics.py). `Authorization: Bearer $METRICS_TOKEN`, or a platform-admin browser session."""
    token = config.METRICS_TOKEN
    given = request.headers.get("authorization", "")
    ok = bool(token) and given.startswith("Bearer ") and hmac.compare_digest(given[7:].encode(), token.encode())
    if not ok:
        user = _user_from_request(request, db)
        if user is None or not user.is_platform_admin or user.status != "active" or \
                getattr(request.state, "auth_via", None) != "cookie":
            return JSONResponse({"detail": "Not found."}, status_code=404)  # don't advertise the endpoint
    body, ctype = metrics.render(db)
    return Response(body, media_type=ctype, headers={"Cache-Control": "no-store"})


# --- Frontend (Vue SPA, built by `frontend/` into ../static — see
# frontend/vite.config.ts outDir and docs/ARCHITECTURE.md "Platform service") ---
#
# `static/` doesn't exist until `npm run build` has been run (it's gitignored),
# so both the mount and the fallback route below degrade gracefully when it's
# missing — tests and a bare `uvicorn app.main:app` don't need a frontend build.
_STATIC_DIR = Path(__file__).resolve().parent.parent / "static"
_INDEX_HTML = _STATIC_DIR / "index.html"
_API_PREFIXES = ("auth", "apps", "projects", "invites", "admin", "kaisen", "api", "healthz", "metrics", "static")

if _STATIC_DIR.is_dir():
    app.mount("/static", StaticFiles(directory=_STATIC_DIR), name="static")

# Paths a browser may navigate to that must NOT be swapped for the SPA.
_NAV_PASSTHROUGH = ("/.well-known/", "/kaisen/bundles/", "/static/", "/healthz", "/metrics", "/docs", "/redoc", "/openapi.json")


# The same URL serves the SPA (navigation) and JSON (fetch), so caches must key on these request headers.
_VARY = "Sec-Fetch-Mode, Accept"


def _spa_response() -> FileResponse:
    """index.html: revalidate every time (it names the hashed asset files) and vary on navigation-vs-fetch,
    so a browser never replays the HTML for a fetch() or the JSON for a page load (UX-1)."""
    return FileResponse(_INDEX_HTML, headers={"Cache-Control": "no-cache", "Vary": _VARY})


def _prefers_json(request: Request) -> bool:
    """Accept lists application/json first (or only JSON-ish types) and not text/html first."""
    accept = request.headers.get("accept", "")
    first = accept.split(",", 1)[0].split(";", 1)[0].strip().lower()
    return first == "application/json" or first.endswith("+json")


def _is_browser_navigation(request: Request) -> bool:
    """A top-level page load (typing a URL, refresh, link click), as opposed to the SPA's own fetch() calls,
    API clients, or curl. Browsers send Sec-Fetch-Mode: navigate on navigations and never on fetch().
    A request that explicitly prefers JSON is never a navigation, whatever else it sends."""
    if _prefers_json(request):
        return False
    mode = request.headers.get("sec-fetch-mode")
    if mode is not None:
        return mode == "navigate"
    return request.headers.get("accept", "").startswith("text/html")


@app.middleware("http")
async def spa_on_navigation(request: Request, call_next):
    """SPA pages share paths with API routes (/admin, /admin/health, /apps/...). On a browser navigation, serve
    index.html instead of the API's JSON so refreshes and deep links work; API callers are unaffected."""
    if (
        request.method in ("GET", "HEAD")
        and _INDEX_HTML.is_file()
        and not request.url.path.startswith(_NAV_PASSTHROUGH)
        and _is_browser_navigation(request)
    ):
        return _spa_response()
    return await call_next(request)


def _host(request: Request) -> str:
    return request.headers.get("host", "").split(":")[0].lower()


def _snow_tag() -> str:
    """The snow script tag while holiday snow is active (a session of its own: the page middleware has none), else ""."""
    gen = app.dependency_overrides.get(get_db, get_db)()
    db = next(gen)
    try:
        on = platform_settings.snow_active(db)
    except Exception:  # noqa: BLE001
        on = False
    finally:
        gen.close()
    return '<script src="/static/snow.js" data-autostart defer></script>' if on else ""


def _page(name: str, canonical_path: Optional[str] = None):
    """A static public page. {{ABUSE_LINK}} and {{ABUSE_FOOTER}} in it are filled from the abuse contact setting;
    {{ROBOTS_META}} is noindex unless canonical_path is given (an indexable apex page: index + canonical link);
    {{SITE_URL}}, {{LOGO_URL}} (and the *_JSON forms for the JSON-LD script) come from the apex host in config."""
    f = _STATIC_DIR / name
    if not f.is_file():
        return None
    html = f.read_text(encoding="utf-8")
    if "{{" not in html:
        return FileResponse(f)
    email = html_escape(_abuse_email(), quote=True)
    link = f'<a href="mailto:{email}">{email}</a>' if email else "the platform operator"
    footer = f' &middot; Report abuse: {link}' if email else ""
    site, logo = seo.apex_url("/"), seo.apex_url("/static/icon-512.png")
    for key, val in (
        ("{{ABUSE_LINK}}", link), ("{{ABUSE_FOOTER}}", footer), ("{{ROBOTS_META}}", seo.robots_meta(canonical_path)),
        ("{{SITE_URL}}", html_escape(site, quote=True)), ("{{LOGO_URL}}", html_escape(logo, quote=True)),
        ("{{SITE_URL_JSON}}", seo.json_in_script(site)), ("{{LOGO_URL_JSON}}", seo.json_in_script(logo)),
    ):
        html = html.replace(key, val)
    html = html.replace("{{SNOW}}", _snow_tag())
    headers = {"Cache-Control": "no-cache"}
    if canonical_path is not None:
        headers[_INDEXABLE_MARK] = "1"  # read and removed by robots_and_noindex
    return HTMLResponse(html, headers=headers)


def _to_platform(request: Request) -> RedirectResponse:
    url = f"https://{config.PLATFORM_HOST}{request.url.path}"
    if request.url.query:
        url += f"?{request.url.query}"
    return RedirectResponse(url, status_code=301)


_FALLBACK_404 = "<!doctype html><title>Not found</title><h1>404</h1><p>No app lives at this address.</p>"


def _is_unknown_app_host(host: str) -> bool:
    """A subdomain of APP_DOMAIN that isn't the platform, apex or a legacy host. Real apps are routed by their
    own Ingress and never reach this service, so anything arriving here is an app that doesn't exist."""
    d = config.APP_DOMAIN.lower()
    return (
        host.endswith("." + d)
        and host != config.PLATFORM_HOST
        and host != config.APEX_HOST
        and host not in config.LEGACY_HOSTS
    )


_SUSPENDED_TTL = 10.0
_suspended_cache: dict[str, tuple[float, bool]] = {}
_FALLBACK_SUSPENDED = "<!doctype html><title>Suspended</title><h1>503</h1><p>This app is suspended.</p>"


def _is_suspended_host(host: str) -> bool:
    """Is there a suspended (not deleted) app with this hostname? Cached ~10s; hostname is a unique index."""
    now = time.monotonic()
    hit = _suspended_cache.get(host)
    if hit and now - hit[0] < _SUSPENDED_TTL:
        return hit[1]
    label = host[: -(len(config.APP_DOMAIN) + 1)]
    gen = app.dependency_overrides.get(get_db, get_db)()
    db = next(gen)
    try:
        row = (
            db.query(models.App.status)
            .filter(or_(models.App.hostname == label, models.App.platform_subdomain == label), models.App.deleted_at.is_(None))
            .first()
        )
        result = row is not None and row[0] == "suspended"
    except Exception:
        result = False
    finally:
        gen.close()
    if len(_suspended_cache) > 1000:
        _suspended_cache.clear()
    _suspended_cache[host] = (now, result)
    return result


# The 404/suspended pages shown on unknown app hosts load the logo from their own host (CSP img-src 'self'), so these
# public icons, and nothing else from /static, are served there too.
_PAGE_ICONS = frozenset({"/static/icon-32.png", "/static/icon-64.png", "/static/icon-180.png"})


def _unknown_app_page(host: str = ""):
    headers = {"Cache-Control": "no-store"}
    if host and _is_suspended_host(host):
        f = _STATIC_DIR / "suspended.html"
        if f.is_file():
            return FileResponse(f, status_code=503, headers=headers)
        return HTMLResponse(_FALLBACK_SUSPENDED, status_code=503, headers=headers)
    f = _STATIC_DIR / "404.html"
    if f.is_file():
        return FileResponse(f, status_code=404, headers=headers)
    return HTMLResponse(_FALLBACK_404, status_code=404, headers=headers)


@app.middleware("http")
async def host_routing(request: Request, call_next):
    """Legacy hosts 301 to the platform host; the apex serves the landing/privacy pages and redirects the rest
    (so apex/login works); the platform host also serves /privacy. Registered after spa_on_navigation, so it runs first."""
    host = _host(request)
    path = request.url.path
    if host in config.LEGACY_HOSTS:
        return _to_platform(request)
    if _is_unknown_app_host(host):
        if request.method in ("GET", "HEAD") and path in _PAGE_ICONS:
            icon = _STATIC_DIR / path.removeprefix("/static/")
            if icon.is_file():
                return FileResponse(icon, headers={"Cache-Control": "public, max-age=86400"})
        return _unknown_app_page(host)
    if host == config.APEX_HOST:
        if path.startswith(("/static/", "/healthz")):
            return await call_next(request)
        page = {"/": "landing.html", "/privacy": "privacy.html"}.get(path)
        if page and request.method in ("GET", "HEAD"):
            return _page(page, path if _public_indexable() else None) or await call_next(request)
        if path in seo.SEO_FILES and request.method in ("GET", "HEAD") and _public_indexable():
            return _seo_file(path)
        return _to_platform(request)
    if host == config.PLATFORM_HOST and path == "/privacy" and request.method in ("GET", "HEAD"):
        return _page("privacy.html") or await call_next(request)
    return await call_next(request)


_SAFE_METHODS = ("GET", "HEAD", "OPTIONS")


@app.middleware("http")
async def csrf_guard(request: Request, call_next):
    """Tenant apps live on sibling subdomains of the platform host, so they are SAME-SITE and SameSite=Lax cookies
    are still sent on their cross-origin requests. Reject state-changing requests that authenticate by session
    cookie (no Authorization header) unless the browser says they came from the platform's own origin."""
    if (
        request.method not in _SAFE_METHODS
        and request.cookies.get(config.SESSION_COOKIE_NAME)
        and not request.headers.get("authorization")
    ):
        origin = request.headers.get("origin")
        site = request.headers.get("sec-fetch-site")
        bad = False
        if origin is not None:
            from urllib.parse import urlsplit
            bad = (urlsplit(origin).netloc.lower() != request.headers.get("host", "").lower())
        elif site is not None and site not in ("same-origin", "none"):
            bad = True
        if bad:
            return JSONResponse({"detail": "Cross-site request blocked."}, status_code=403)
    return await call_next(request)


def _csp() -> str:
    # Checked against the real build (static/): one module script plus the classic same-origin theme-init.js (runs before
    # first paint, no inline script), one stylesheet, no eval, no external fonts or scripts.
    # style-src needs 'unsafe-inline' for the <style> blocks / style attributes on the static pages and
    # Vue's style bindings.
    # img-src: data: for the select-arrow SVG in the CSS; the platform host because the apex landing/privacy pages load
    # icons from it.
    return (
        "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; "
        f"img-src 'self' data: https://{config.PLATFORM_HOST}; font-src 'self'; connect-src 'self'; "
        "object-src 'none'; base-uri 'self'; form-action 'self'; frame-ancestors 'none'"
    )


def _add_security_headers(response, path: str) -> None:
    response.headers["Strict-Transport-Security"] = "max-age=31536000; includeSubDomains"
    response.headers["X-Content-Type-Options"] = "nosniff"
    response.headers["X-Frame-Options"] = "DENY"
    # FastAPI's /docs and /redoc pull Swagger/ReDoc from a CDN with inline scripts; a strict CSP would break them.
    # A route that sets its own, stricter CSP (Kaisen upload content, docs/design/kaisen.md 16) keeps it.
    if path not in ("/docs", "/redoc") and "content-security-policy" not in response.headers:
        response.headers["Content-Security-Policy"] = _csp()


app.add_middleware(BodyLimitMiddleware)
app.add_exception_handler(RequestValidationError, invalid_body)
app.add_middleware(StaticCacheMiddleware)  # compress + cache /static and HTML only, never JSON
app.middleware("http")(metrics.middleware)  # inside robots_and_noindex (security headers) but sees every routed request


@app.middleware("http")
async def robots_and_noindex(request: Request, call_next):
    """Outermost middleware (registered last): /robots.txt on every host, and X-Robots-Tag on every response.
    Only affects responses from this service, never tenant apps (served by their own pods)."""
    if request.url.path == "/robots.txt" and request.method in ("GET", "HEAD"):
        if _host(request) == config.APEX_HOST and _public_indexable():
            response = PlainTextResponse(seo.robots_txt(), headers=_seo_cache())
            response.headers[_INDEXABLE_MARK] = "1"  # robots.txt itself is fetchable; nothing to index
        else:
            response = PlainTextResponse(seo.BLOCK_ALL_ROBOTS)
    else:
        response = await call_next(request)
    if response.headers.get(_INDEXABLE_MARK):
        del response.headers[_INDEXABLE_MARK]  # indexable apex page/file: no noindex header (the page's meta says index)
    else:
        response.headers["X-Robots-Tag"] = "noindex, nofollow"
    _add_security_headers(response, request.url.path)
    if response.headers.get("content-type", "").startswith("application/json"):
        # API responses are per-user and live: never cache them, and key whatever cache exists on the headers
        # that decide between the SPA and the JSON for the same URL.
        # (a route that set its own policy, e.g. app/http_cache.py's private revalidation, keeps it)
        if "cache-control" not in response.headers:
            response.headers["Cache-Control"] = "no-store"
        have = [v.strip() for v in response.headers.get("vary", "").split(",") if v.strip()]
        seen = {v.lower() for v in have}
        have += [v for v in (x.strip() for x in _VARY.split(",")) if v.lower() not in seen]
        response.headers["Vary"] = ", ".join(have)
    return response


# RFC 9116. Renew SECURITY_TXT_EXPIRES yearly; tests/test_security_txt.py fails 30 days before it passes.
SECURITY_TXT_EXPIRES = "2027-12-23T00:00:00.000Z"


_INDEXABLE_MARK = "x-pp-indexable"  # internal response marker, always stripped by robots_and_noindex


def _seo_cache() -> dict:
    return {"Cache-Control": f"public, max-age={config.SEO_FILE_MAX_AGE_S}"}


def _public_indexable() -> bool:
    """The public_pages_indexable setting (False when unreadable), using a session of its own (middleware has none)."""
    gen = app.dependency_overrides.get(get_db, get_db)()
    db = next(gen)
    try:
        return platform_settings.public_pages_indexable(db)
    except Exception:  # noqa: BLE001
        return False
    finally:
        gen.close()


def _seo_file(path: str) -> Response:
    """sitemap.xml / llms.txt on the apex (only called while indexing is on)."""
    if path == "/sitemap.xml":
        body, media = seo.sitemap_xml(), "application/xml"
    else:
        body, media = seo.llms_txt(_abuse_email()), "text/plain"
    return Response(body, media_type=media, headers={**_seo_cache(), _INDEXABLE_MARK: "1", "Content-Type": f"{media}; charset=utf-8"})


def _abuse_email() -> str:
    """The abuse contact setting ("" when unset or unreadable), using a session of its own (middleware has none)."""
    gen = app.dependency_overrides.get(get_db, get_db)()
    db = next(gen)
    try:
        return platform_settings.abuse_contact(db)
    except Exception:  # noqa: BLE001
        return ""
    finally:
        gen.close()


@app.get("/.well-known/security.txt", include_in_schema=False)
def security_txt(db: Session = Depends(get_db)):
    contact = platform_settings.abuse_contact(db)
    if not contact:
        raise HTTPException(status_code=404, detail="No abuse contact is published.")
    body = (
        f"Contact: mailto:{contact}\n"
        f"Expires: {SECURITY_TXT_EXPIRES}\n"
        "Preferred-Languages: en\n"
        f"Canonical: https://{config.PLATFORM_HOST}/.well-known/security.txt\n"
    )
    return PlainTextResponse(body, headers={"Cache-Control": "public, max-age=300"})


@app.get("/{full_path:path}")
def spa_fallback(full_path: str):
    """Serve the built SPA for any non-API path, falling back to index.html
    (client-side routing) for everything frontend/src/router doesn't know
    about either — same as any other single-page app host."""
    if full_path.startswith(_API_PREFIXES):
        raise HTTPException(status_code=404, detail="That API path doesn't exist. Check the URL against the API docs at /guide/api.")
    if _INDEX_HTML.is_file():
        return _spa_response()
    raise HTTPException(status_code=404, detail="frontend not built: run `npm run build` in frontend/")
