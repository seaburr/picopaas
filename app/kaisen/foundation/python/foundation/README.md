# foundation v1 (sign-in, sessions, admin portal, audit, telemetry, data browser)

Platform-maintained. Don't edit these files; use the extension points below. Needs Python 3.11+, FastAPI,
SQLAlchemy Core 2.x (pinned in `foundation/requirements.txt`; keep those lines in your `requirements.txt`).
No templates dependency: pages are built with a small helper where every value goes through `html.escape`.

## Wire it up

```python
from fastapi import FastAPI, Depends
from foundation import Foundation, require_user, require_role

app = FastAPI()
fd = Foundation(app, {"signup": "closed", "roles": ["editor"], "trusted_proxies": 1, "sqlite_path": "/data/app.db"})

@app.get("/api/notes")
def notes(user=Depends(require_user)):          # 401 JSON for /api/* or Accept: application/json, else redirect to /login?next=
    return {"owner": user.username}

@app.get("/editor")
def editor(user=Depends(require_role("editor"))):  # admin always passes; other roles get 403
    ...
```

- Config (the `foundation` object of `kaisen.json`, passed in): `signup` = `closed` (default) | `invite` | `open`;
  `roles` = up to 8 extra role names (`admin` and `user` always exist); `trusted_proxies` = how many proxies sit in front
  (default 0: the socket address; the platform sets env `FOUNDATION_TRUSTED_PROXIES=1`, which wins over the config:
  the rightmost `X-Forwarded-For` hop; with 0 behind a proxy everyone shares one address bucket);
  `database_url` or `sqlite_path` (a path on the volume); `csrf_exempt_prefixes` = whole-segment prefixes like `/hooks/`
  skipped by CSRF for requests without a session cookie (webhooks that authenticate themselves); `/`, `/admin/` and the
  foundation's own paths are refused at start-up. Unset database config falls back to the environment.
- Database: `DATABASE_URL` (`mysql://` or `postgres://`) or `DB_HOST`/`DB_PORT`/`DB_NAME`/`DB_USER`/`DB_PASSWORD`, with TLS
  verified against `DB_CA_CERT` (PEM text; PostgreSQL uses `verify-full`, `DB_TLS=off` is honored for PostgreSQL only). With separate `DB_*` parts and no `DATABASE_URL`, set `database_engine` (`mysql` or `postgres`) in the config. Migrations run at start under a
  database lock (a `fd_foundation_schema` table); the foundation's tables all start with `fd_`.
  Advanced: `Foundation(app, config, engine=my_engine)` uses an engine you built yourself instead of the environment; your code
  then owns the connection and its TLS (there is no setting to switch verification off). `fd.db.engine` is a SQLAlchemy Engine you may use for your own tables; `fd.db.table("notes")` reflects one. Names starting
  with `fd_` are refused.
- Environment: `FOUNDATION_ADMIN_PASSWORD` (wins) or `KAISEN_ADMIN_PASSWORD` creates the first account `admin` (role admin,
  must change the password at first sign-in) only when the foundation tables are empty and it has never run; it is
  recorded, so a retired admin is not recreated by a restart. It runs when no enabled non-test admin exists and the marker
  isn't set (an earlier sign-up or the test account doesn't block it). Shorter than 16 characters: start-up fails.
  Recovery (locked out, no admin left): set `FOUNDATION_ADMIN_RESET=1` with a new `FOUNDATION_ADMIN_PASSWORD`, redeploy;
  `admin` is recreated or reset (enabled, role admin, must change, sessions ended) once per distinct password and audited.
  Remove both variables afterwards.
  `KAISEN_FOUNDATION_TEST_PASSWORD` (platform use) keeps a separate admin account `fd-platform-test`; unset it and the
  account is disabled. It isn't locked by failed attempts but is still limited per address.

## Pages and routes (all server-rendered, work at 360 px)

`/login`, `POST /logout`, `/signup` (policy `open`), `/invite/{token}`, `/reset/{token}`, `/account`,
`/admin` (users), `/admin/invites`, `/admin/audit`, `/admin/telemetry`, `/admin/data` (once a table is registered), `/__foundation/health` (public, `ok`), `/__foundation/style.css`.
Override the look with CSS variables (`--fd-accent`, `--fd-bg` ...) or `fd.set_layout(fn)` where
`fn(title, body_html, nav) -> Safe`. You can't replace the handlers.

- There is no email. An admin resets a password in `/admin/users/{id}` and hands over a one-time link (24 h, works once;
  opening it only shows a form, submitting it consumes it). Invites: one-time, 7 days.
- Password reset, role change, deleting a user and creating an admin ask for the admin's own password again.
- Passwords are 10 to 256 characters, hashed with scrypt (n=2^15). Sessions: `__Host-session` cookie (Secure, HttpOnly,
  SameSite=Lax), 14 days idle, 30 days absolute, new id on every sign-in, ended by disable, role change, password change
  or reset.
- Throttles: 10 failures per account and 30 per address per 15 minutes (counted in the database); sign-up and
  invite/reset submissions are limited per address.

## CSRF: what your own routes must send

Every POST, PUT, PATCH and DELETE of the whole app is checked, with or without a cookie:
`Sec-Fetch-Site` must be `same-origin` or `none`, else (older browsers) `Origin` must equal the request's origin, else the
header `X-CSRF-Token` must carry the session's token (`fd.csrf_token(request)`) for non-browser clients. `same-site` is
refused: other apps on this domain are same-site. Browser `fetch()` from your own pages just works.

## Extension points

- `fd.audit.record("my_action", actor=user.username, target="thing")` writes an audit row (best-effort, never raises).
- `fd.admin_nav.append(("Label", "/admin/page"))` adds a link to the portal; protect your page with `require_role("admin")`.
- `foundation.register_migration(100, fn)` runs `fn(connection)` once, before `Foundation()`; numbers 100 and up.
- `fd.telemetry.track("signup_completed", plan="free")` counts a product event (see Telemetry below).
- `fd.admin.register("notes", list_columns=["title", "owner"], search=["title"], editable=["title"], readonly=["created_at"])`
  adds a table to `/admin/data` (see Data browser below). Call it after the table exists.
- `fd.now` is the clock (tests only).

## Telemetry

On by default (`"telemetry": false` in the foundation config turns it off; `track` then does nothing). Everything stays in
the app's own database (`fd_tel_*` tables); nothing leaves the app. Page: `/admin/telemetry` (admin only, server-drawn SVG
charts, no JavaScript).

- Requests: counted per route template (`/items/{id}`, never the raw path), status class and latency bucket. Unmatched
  paths (404s) and any route past the 200th distinct one count as `other`. Rows are one per route per minute, merged into
  hourly rows after 2 hours, kept 7 days. `/__foundation/*` isn't counted.
- Errors: an unhandled exception is stored as type, route template and frames (file, line, function), grouped by a hash,
  with first/last seen and a count; at most 500 groups, dropped after 30 days unseen. **The message, request data and
  variables are never stored** (driver messages carry SQL and parameters). Values of `KAISEN_*`, `FOUNDATION_*`,
  `DB_PASSWORD`, `DATABASE_URL` and `S3_SECRET_KEY` (8+ characters) are removed from everything stored.
- Events: `fd.telemetry.track("signup_completed", plan="free")`. Names are 1-64 of `a-z 0-9 _ .`; up to 8 properties
  named `[a-z][a-z0-9_]{0,31}`; values are strings (cut at 200 characters) or finite numbers; anything else raises
  `ValueError` (a code bug), a failed write never does. Daily counts per name are kept 90 days (at most 100 distinct names,
  then `other`); raw events 7 days. **Properties are yours to choose and may hold personal data (emails, names): keep them
  minimal; don't put secrets or free text in them.**
- Active users: distinct signed-in account ids per day (no address), kept 30 days; counted on requests that look up the
  session (`require_user`, `require_role`, `current_user`).
- Every table has a byte budget enforced on write (requests 0.7 MB, errors 0.8, raw events 0.5, event counts 0.2, active
  users 0.2; with audit and throttle the foundation stays under 5 MB); the oldest rows go first. All telemetry writes are
  best-effort and never fail a request. Counters are flushed once a minute and at shutdown, so a hard kill loses up to a
  minute.

## Data browser

`/admin/data` lists the tables the app registered with `fd.admin.register(table, list_columns=, search=, editable=, readonly=)`.
Nothing else is browsable, and names starting with `fd_` are refused.

- `list_columns`: shown in the list (default: the first 6 non-binary columns). `search`: text/integer columns the search box
  matches. `readonly`: shown in the detail page, never changed. Columns named nowhere stay hidden (put password hashes and
  tokens there).
- `editable`: the allow-list of columns an edit or create form can write; nothing else is ever written, whatever the
  request says. Without `editable` the table is view and delete only (no create, no edit). Inputs follow the column type
  (number, checkbox-like true/false select, date, datetime, enum select, text area, JSON). A blank value on a nullable
  non-text column is NULL.
- The table needs a single-column primary key. Table and column names come from `register()` only, never from a request.
- `deletable=True` (default off) adds the delete button and route; deleting asks for the admin's own password. Pass it only
  when admins really need to delete rows. String primary keys travel in URLs as base64url, so any characters are safe.
- Every change is audited as `data_edit`, `data_create` or `data_delete` with the admin, table, primary key and the names
  of the changed columns, never values. Edits need no password; CSRF protection applies as everywhere. Deeply nested JSON (over 32 levels) is refused with a 400.
- The database's own error text is never shown (it can contain values).

## What the foundation does NOT protect against

Your code runs in the same process as the foundation, with the same database engine and environment. A hostile or
prompt-injected builder can bypass or patch it; the controls against that are the reviewer, tenant isolation and the
platform's web gate. The foundation covers mistakes, drift and attackers on the internet, not a malicious author.
It also does not: protect a route you forgot to put behind `require_user` / `require_role`; check that a user may see a
given row (do ownership checks yourself); hide whether a username exists (sign-up and invite answer "can't be used" for
taken and reserved names alike, but that is the one place a name can be probed); stop an admin; defend against XSS in
your own pages (they're same-origin with `/admin`, hence the password prompts for risky actions); work over plain
http on a non-local host (the cookie is `Secure`, `__Host-` prefixed); or make `trusted_proxies` safe when it's wrong:
set it to the real number of proxies in front, otherwise the address throttle can be dodged or can lock everyone out.
The audit log stores addresses and account names (failed attempts store a hash, not the name tried) and keeps failed
sign-ins 14 days and the rest 90; all foundation tables have byte budgets and are pruned when they pass them.

Also: never wrap request data in `foundation.Safe` (it marks markup as already escaped). WebSocket connections skip the
CSRF middleware; the foundation has none, so check `Origin` yourself if you add one. Non-browser clients (curl) must send
`Origin` (or `Sec-Fetch-Site`) on `/login`. When no hash slot frees up within 5 seconds, sign-in answers 503.

## Known limits

Telemetry and data pages run their small database statements on the request thread pool or the event loop (best-effort, a few
statements per request); a very slow database slows requests. Platform snapshot rotation around foundation updates is
documented in docs/design/kaisen-foundation.md (K208).
