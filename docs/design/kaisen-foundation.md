# Kaisen app foundation: sign-in, admin portal and telemetry out of the box (design, 2026-12-19)

Status: **F1 (library) shipped in 3e1ba12; F2 (wiring into builds) built, uncommitted, review fixes K205/K206/K208 done; F3 (telemetry, data browser) not started.** Design reviewed 2026-12-19 (APPROVE WITH CHANGES). Section 10 is binding: where it and sections 3-7 disagree, section 10 wins.** Chas (2026-12-19): "the next thing to add into Kaisen is the ability
to support telemetry, authentication (login), admin portal, etc. out of the box ... I want people to be able to build
larger apps on Kaisen."

## 1. Problem

Every Kaisen app that needs accounts makes up its own sign-in. The model writes password hashing, sessions, CSRF and
roles from scratch on every build, which burns turns and leaves security-critical code different on each build
(K-series findings on generated apps keep coming back to it). No app has an admin view or any way to see whether it is
used or failing, so a larger app has to build all of that before it builds the actual product. The eval's two larger
briefs (Kanban with auth, Small CRM) spend most of their turns on login and CRUD plumbing.

## 2. Decision: a platform-maintained foundation shipped as files in the project

The foundation is a small library that PicoPaaS maintains and tests. A build opts in through `kaisen.json` and the
platform writes the library into the project under `foundation/`. The builder imports it and builds the product on top.

| Option | Verdict |
|---|---|
| **A. Vendored files under `foundation/`, written by the platform, read-only to the builder** | **Chosen.** Exports, GitHub pushes and self-hosting keep working with no PicoPaaS dependency (the "bring your own cloud" direction). The code is readable in the project. The builder can't weaken it. No runtime image change and no re-pin |
| B. Library baked into the runtime image | Exported apps break outside PicoPaaS. Every fix needs a re-pin. Rejected |
| C. Platform-hosted auth and telemetry service that apps call | New always-on service, new cost, tenant data in the platform DB, a large trust boundary. Rejected |
| D. Prompt-only "write auth like this" guidance | It's what we have today. Doesn't stop drift or bugs. Rejected |

The builder can still write its own sign-in when the brief asks for something the foundation doesn't do (OAuth with a
named provider, say). The foundation is the default for any brief that mentions accounts, login, users, roles or admin.

## 3. Scope of version 1

Python first, on FastAPI, because it's what we test best and the builder already writes most server apps in it. A Node
(Express) port is phase 4 and is only built if the eval shows builders reaching for Node often enough.

### 3.1 Sign-in (`foundation.auth`)

- Accounts: email (or username) and password. Hashing with `hashlib.scrypt` (standard library, n=2^15, r=8, p=1, 16-byte
  salt), constant-time compare, a dummy hash for unknown accounts so timing doesn't reveal which emails exist.
  Passwords 10 to 256 characters.
- Sessions: a random 32-byte token in cookie `__Host-session` (Secure, HttpOnly, SameSite=Lax, Path=/), stored as
  sha256 in the app's database. 14-day idle expiry, 30-day absolute. Sign-out deletes the row. A password change or
  admin reset deletes every session of that account.
- CSRF: every unsafe method (POST, PUT, PATCH, DELETE) that carries the session cookie needs either the per-session
  token in a form field / `X-CSRF-Token` header, or a same-origin `Origin`/`Sec-Fetch-Site` header. Enforced in
  middleware, not per route, so a forgotten route is still covered.
- Sign-in throttling: 10 failures per account per 15 minutes and 30 per client address per 15 minutes, counted in the
  database (survives restarts; preview may run 2 replicas). Client address from `X-Forwarded-For`'s rightmost hop the
  platform proxy adds, never the leftmost.
- Sign-up policy from `kaisen.json`: `"closed"` (admin creates accounts, the default), `"invite"` (admin issues
  single-use invite links, 7-day expiry, stored hashed) or `"open"`. No email sending in version 1 (there's no mail
  service), so there is no self-service password reset: an admin resets the password and gets a one-time reset link to
  hand over.
- Roles: `admin` plus any role names the app declares (`"roles": ["editor", "viewer"]`, max 8). Route helpers
  `current_user`, `require_user`, `require_role("editor")` as FastAPI dependencies. Unauthenticated HTML requests
  redirect to `/login?next=` (relative paths only); API requests (`Accept: application/json` or under `/api/`) get 401.
- Pages: `/login`, `/logout`, `/signup` (when allowed), `/invite/{token}`, `/reset/{token}`, `/account` (change
  password, sign out other sessions). Plain server-rendered HTML with Jinja2 autoescape, a small stylesheet, works at
  360 px, overridable look through CSS variables. The app can replace any page template but not the handlers.
- First admin: at deploy, the platform generates a random password and sets it as the app secret
  `KAISEN_ADMIN_PASSWORD` (a `KAISEN_` name, so the builder and user secrets can't touch it). On startup, if no admin
  account exists, the foundation creates `admin` with that password and marks it "must change password". The build page
  shows the build's owner a "Sign in as admin" line with a reveal-once copy button (same pattern as API keys). A
  first-visitor-becomes-admin flow is deliberately not offered: previews are public URLs.
- Exported apps: README tells the operator to set `KAISEN_ADMIN_PASSWORD` (or `FOUNDATION_ADMIN_PASSWORD`, which wins
  outside PicoPaaS). The foundation refuses to create the first admin from a password shorter than 16 characters.

### 3.2 Admin portal (`foundation.admin`, mounted at `/admin`, role `admin` only)

- Users: list, search, create, disable/enable, change role, reset password (one-time link), sign out everywhere,
  issue and revoke invites.
- Data: the app registers its tables with `admin.register(table, list_columns=..., search=..., editable=...,
  readonly=...)`. The portal gets list with paging and search, detail, edit and delete for registered tables only, with
  column types driving the inputs. Nothing is browsable unless registered; the foundation's own tables (sessions, hashes,
  throttle rows) can't be registered.
- Audit: every admin action and every sign-in, failed sign-in, sign-up and password change goes to an `audit` table
  (actor, action, target, client address, time). 90-day retention, pruned on startup and daily.
- Telemetry pages (3.3).
- The portal sends `Content-Security-Policy: default-src 'self'; frame-ancestors 'none'; form-action 'self'`, uses no
  inline script and no third-party URLs.

### 3.3 Telemetry (`foundation.telemetry`)

All in the app's own database. No platform service, no new cost, nothing leaves the app.

- Requests: middleware counts requests per route template (not raw path, so ids don't explode cardinality), status
  class and latency buckets, aggregated in memory and flushed as one row per route per minute. 7-day retention, max 200
  distinct routes (the rest roll into `other`).
- Errors: unhandled exceptions recorded with type, route template, a hash of the traceback for grouping, a redacted
  traceback (values of known secret env vars removed, same idea as `app/kaisen/redact.py`), first and last seen, count.
  No request bodies, no headers, no query strings. 500 distinct groups kept.
- Events: `telemetry.track("signup_completed", plan="free")`, names `[a-z0-9_.]{1,64}`, up to 8 string or number
  properties, 200 characters each; daily counts per event name kept 90 days, raw events 7 days, max 100 000 rows.
- Active users: distinct signed-in accounts per day (account id only, no address stored with it).
- Portal pages: requests and error rate over 24 h and 7 d, slowest routes, error groups with the redacted traceback,
  event counts, daily active users. Server-rendered charts (inline SVG built on the server, no JS library).
- `GET /__foundation/health` answers 200 with no data (the platform health path). `/metrics` is not exposed in
  version 1.

### 3.4 Database

The foundation needs a database: `"database": "mysql"` or `"postgres"`, or a volume with SQLite. It uses SQLAlchemy
Core 2.x with a small migration table of its own (`foundation_schema`, numbered migrations run at startup under a
database lock so two replicas don't race). App tables stay the builder's business; the builder may use the same
engine (`foundation.db.engine`) and the prompt shows it how.

## 4. How a build turns it on

```json
{"runtime": "python", "start": "uvicorn main:app --host 0.0.0.0 --port $PORT", "database": "postgres",
 "foundation": {"version": 1, "signup": "invite", "roles": ["editor"], "admin": true, "telemetry": true}}
```

- `checks.py` adds the `foundation` key: requires runtime `python`, a database or a volume, `version` from a supported
  list. Write-time WARNINGs explain each problem, like the other manifest checks.
- When `kaisen.json` gains `foundation` (or its `version` changes), the platform writes the library into
  `foundation/` in the build's files, plus a lock file `.kaisen-foundation.json` (version, sha256 of every file). This is
  the same pattern as `.kaisen-uploads.json`.
- `foundation/` and `.kaisen-foundation.json` are reserved like `uploads/`: `write_file`, `edit_file` and
  `delete_file` refuse them with a message naming the extension points. The builder reads them with `read_file`.
- The builder wires it up in a few lines:

```python
from fastapi import FastAPI, Depends
from foundation import Foundation, require_user, require_role

app = FastAPI()
fd = Foundation(app)             # sign-in pages, session + CSRF middleware, /admin, telemetry
fd.admin.register(fd.db.table("notes"), list_columns=["title", "owner_id", "created_at"], search=["title"])

@app.get("/api/notes")
def notes(user = Depends(require_user)): ...
```

- `requirements.txt` must include the foundation's pinned dependencies; the platform appends any that are missing when
  it writes the files (and the write-time check warns if the builder later removes one). The package steward treats them
  as platform-owned (never asks the builder to upgrade them; the platform bumps them with the foundation version).
- At boot, the runtime (`boot.py`) checks `foundation/` against `.kaisen-foundation.json` and refuses to start on a
  mismatch. This is optional hardening, since the builder can't write there anyway. It needs a runtime re-pin, so it's
  phase 3, not phase 1.
- `deploy.py` sets `KAISEN_ADMIN_PASSWORD` (generated once per build, kept encrypted in `kaisen_build_secrets` style
  storage, never sent to the model, redacted from transcripts and logs like build secrets).
- Upgrades: a new foundation version is offered on the build page ("Foundation 2 is available") and applied in a run
  so the builder can fix any break, never silently on deploy.

## 5. Prompt and reviewer

- Builder prompt gets a short "App foundation" section: use it whenever the brief has accounts, roles or an admin need;
  never write your own password hashing or sessions alongside it; protect every non-public route with `require_user` /
  `require_role`; register the app's tables with the admin; call `telemetry.track` for the brief's key actions; the
  health path stays public. The detailed API reference lives in `foundation/README.md`, which the builder reads, so the
  system prompt stays short.
- The builder has to test admin-only routes but must never see the admin password. A new tool parameter
  `http_request(as_admin=true)` makes the worker sign in with the stored password on the builder's behalf and use that
  session, so the password never enters the transcript. Ordinary users the builder creates through `/signup` or an
  invite in its own requests work as today (cookies kept per step).
- Reviewer prompt: the foundation is trusted platform code (don't review it); check that every route that reads or
  changes private data has `require_user`/`require_role`, that ownership checks exist where users must only see their own
  rows, and that no second sign-in system exists.

## 6. Larger apps beyond the foundation

The foundation removes the biggest chunk of plumbing. Two harness changes go with it and are measured by the eval:

- Raise `KAISEN_MAX_STEPS_PER_RUN` from 4 to 6 for builds with the foundation on (caps on spend still apply), since a
  larger app has more features to verify one by one.
- A "Data model" block at the top of `PLAN.md` (tables, columns, owner column) that survives fresh contexts, so a long
  build keeps the schema straight.

Not in scope: background workers or cron (still one web process), email sending, OAuth/social sign-in, multi-tenant
organisations, file storage helpers beyond the existing bucket.

## 7. Threat model (for the security review)

| Threat | Control |
|---|---|
| Builder (prompt-injected brief) weakens auth | File tools only: `foundation/` reserved at storage level (10.2 item 1), so mistakes and drift can't touch it. Builder code runs in the same process and **can** bypass the library; against a malicious builder the controls are the reviewer, tenant isolation and the web gate (10.1) |
| Builder forgets to protect a route | Default `/api/*` protection is not possible generically; the reviewer check plus an eval check (anonymous request to each data endpoint must be 401/redirect). Recorded as a residual |
| First admin takeover on a public preview | No first-visitor flow; random 24-byte password set by the platform as a `KAISEN_` secret; must-change on first sign-in |
| Admin password reaches the model | Never in a prompt, tool result or transcript; `as_admin` sign-in done by the worker; value added to the build's redaction set |
| CSRF on admin portal | Middleware-level token or same-origin check on all unsafe methods; SameSite=Lax; portal CSP and `frame-ancestors 'none'` |
| Credential stuffing | DB-backed throttles per account and per client address; generic error text |
| Spoofed client address via `X-Forwarded-For` | Rightmost proxy-added hop only (Traefik config gives us exactly one) |
| Telemetry leaks secrets or personal data | No bodies, headers or query strings; tracebacks redacted against secret env values; bounded rows and retention |
| Telemetry fills the 50 MB database | Row caps per table, retention pruning, `other` bucket for routes; documented sizes (target under 5 MB at caps) |
| Open redirect via `next=` | Relative paths only, must start with a single `/` |
| Exported app with weak admin password | Refuses fewer than 16 characters for the first admin |
| Supply chain of foundation deps | Pinned, few (fastapi, jinja2, sqlalchemy, the DB driver), bumped only with a foundation version; package-steward watches them in this repo |

## 8. Phases

| Phase | What | Ships with | Needs |
|---|---|---|---|
| F0 | This design, security review | — | security-reviewer |
| F1 | `foundation` library v1 (auth, admin users, audit, health), its own test suite in this repo (`app/kaisen/foundation/`), SQLite + MySQL + PostgreSQL | platform image (files only, not used yet) | backend-dev |
| F2 | Builder integration: manifest key and checks, write the files and lock, reserved paths, deploy secret, `http_request(as_admin)`, prompt and reviewer sections, build page admin-password reveal, docs | platform image | backend-dev, frontend-dev, security-reviewer, tech-writer |
| F3 | Telemetry and admin data browser; boot-time hash check (boot check built 2026-12-20, awaits runtime re-pin) | platform image + runtime re-pin (Chas approval) | backend-dev, security-reviewer |
| F4 | Eval on the two larger briefs plus a new "members-only app" brief, then Node port if warranted | — | eval spend approval |

Each phase is a separate push. Nothing changes for existing builds: only a `kaisen.json` with `foundation` gets the new
files, so outputs of builds that don't opt in stay exactly as they are (the Go rewrite spec's parity baseline still
holds for them; the spec gets a short section on the foundation once F2 ships).

### F4 eval plan

Not run yet (spends money; waits for Chas's approval and a valid eval key). Prepared 2026-12-20.

- Briefs: Kanban board (v2), Small CRM (v1), Members-only notes (v1, new, the foundation is not named in the text).
  The first two keep their wording so runs stay comparable.
- Command (see KAISEN_OPS s7): `python scripts/kaisen_eval.py --project-id 37 --briefs "Kanban board,Small CRM,Members-only notes" --model haiku --max-usd 1.00`
  (test user project 37 only; model Haiku; the evaluator restores the project's settings afterwards).
- Baselines in `eval-data/`: the only saved Kanban board and Small CRM runs are from October 2026
  (`2026-10-30/eval2/sonnet`, `2026-10-31/haiku`, `2026-10-31/haiku-rerun2`, older harness and briefs; Kanban is
  version 2 now). The December dirs (`20261129-*` to `20261219-*`) hold Habit tracker only. Compare cost, steps and
  checks against `2026-10-31/haiku-rerun2`, noting the harness has changed since; this run is the new baseline.
- Metrics to read in the Behaviour table: `foundation` (did the builder add the `kaisen.json` key unprompted, which
  version), `own_auth` (files outside `foundation/` with scrypt/bcrypt/passlib/argon2 or a sessions table: a second
  sign-in system means the builder ignored the library), `anon_protected` (anonymous data checks that came back
  401/redirect vs leaked; any leak is a finding), plus cost, steps, runs, first-deploy-OK minutes, checks passed and
  the PLAN/test columns against the baseline. The admin password is hidden by design, so admin-only pages are only
  checked anonymously.

## 9. Open questions (also in QUESTIONS.md)

1. Default sign-up policy: `closed` (proposed) or `invite`?
2. Show the admin password to every member of the build's project, or only the build's creator (proposed after the
   security review: creator only)?
3. Node port: wait for eval evidence (proposed) or build alongside Python?

## 10. Security review (security-reviewer, 2026-12-19)

**Verdict: APPROVE WITH CHANGES.** The direction (vendored, platform-written, opt-in, database-backed, no new service) is
sound and removes a real class of per-build auth bugs. Do not start F1/F2 until items 1 to 6 are folded into this design;
7 to 12 can be settled in the phase that builds them. Findings are logged as K193 to K197 in the private log.

### 10.1 What the foundation does and does not protect

The builder's own code runs in the same process as the foundation, with the app's environment and database engine. So
"the builder can't weaken it" holds for the file tools only. Hostile or injected builder code can monkeypatch the library,
read `KAISEN_ADMIN_PASSWORD` from the environment, write straight to the session table, or shadow a dependency with a
root-level module named like one (`hashlib.py`, `jinja2/`, `sitecustomize.py`). The foundation defends against builder
mistakes and drift, plus end-user attackers. Against a malicious builder the controls are the reviewer, tenant isolation
and the web gate. Section 7 must say this; the first row ("Builder weakens auth") currently overclaims. The boot hash
check (phase 3) does not change it.

### 10.2 Required changes, ranked

1. **Reserved paths must be enforced where files are stored, not only in the tools (K195, MED).** Today
   `is_reserved_upload_path` runs only in `builder.py` write/edit/delete. `snapshots.restore` deletes every file row and
   re-adds the snapshot's, so a restore (or any GitHub import or reset path) can drop, downgrade or replace `foundation/`
   without passing the check. Required: one storage-level helper (actor `platform` vs `model`) that every writer uses,
   including restore, import, rename and any future route; case-insensitive on the first segment after `normpath`, as
   for uploads. After restore or import the platform re-runs the foundation writer. Verify against hashes embedded in the
   platform image, not against `.kaisen-foundation.json` inside the build (a lock file in the tampered tree proves
   nothing). Restore must not silently downgrade the foundation version. Add tests per path: write, edit, delete, restore,
   import, case variants, `./foundation/x`, trailing-slash and `foundation.py` next to the package.
2. **CSRF: sibling tenant apps are same-site (K193, MED).** All previews share one registrable domain, so
   `SameSite=Lax` and `Sec-Fetch-Site: same-site` both admit a request from another tenant's app. Required: accept only
   `Sec-Fetch-Site: same-origin` (or `none` for navigations) or an `Origin` whose scheme, host and port equal the
   request's; never `same-site`. Make the rule "token AND/OR strict origin", and when both headers are absent, reject
   unsafe methods. Apply it to every unsafe method regardless of whether a session cookie is present (the draft only
   covers requests carrying the cookie, which leaves login CSRF and signup). `/logout` must be POST. Keep `__Host-`.
   Rotate the session id on sign-in (fixation). Add a step-up (current password) for password reset, role change and
   admin creation, because XSS in the builder's own pages is same-origin with `/admin` and the portal CSP does not cover
   those pages.
3. **Telemetry and audit can fill the 50 MB database (K194, MED).** Caps are in rows, not bytes: 100 000 events of 8 x
   200 characters is up to about 160 MB, and the audit table has no cap, so an unauthenticated attacker can fill it with
   failed sign-ins. A full database stops sign-in, sessions and the app itself, and the quota poll may then revoke
   writes. Required: byte budgets per table (target total under 5 MB, enforced on write), audit and throttle rows
   aggregated per (address, minute) instead of one row per attempt, caps on users, invites and sessions per account,
   telemetry and audit writes best-effort in their own try block so they never fail a request, and a prune that runs
   when a table passes its budget, not only at startup and daily. Store tracebacks as type plus frames (file, line,
   function) only: SQLAlchemy exception text includes statements and bound parameters (emails, hashes), so never store
   `str(exc)`, and redact before the length cap.
4. **`as_admin` and the admin password lifecycle (K196, MED).**
   - The first-admin password is marked must-change, so the worker's sign-in would land on the change form, and once the
     owner changes it the stored value is stale. Use a separate per-build test account (role admin, random password,
     never shown, created only while the preview is not marked web-used, disabled on export, promotion or web use) for
     `as_admin`, and leave `admin` to the human. Never have the worker change a password.
   - The worker sends the password and receives the session cookie from the builder's own code, so the builder can
     capture both. The password is already in that process's environment, so this adds little; the session token and
     CSRF token are the new exposure. Add both to the per-step redaction set and never print cookie values (the jar
     already shows names only). Confirm `KAISEN_ADMIN_PASSWORD` and the test password are in `logs.snapshot_secrets`
     (today it covers app secret env vars, so storing them as secret env vars is enough; add a test, including the
     K186 push and download paths and the K189 clip-order rule).
   - Fixed behaviour for the tool: host from `live_app` only, sign-in path hard-coded, redirects never followed, `next`
     ignored, builder (not reviewer) only, counts against the `Limited` budget, one sign-in per step, results reuse the
     jar. A failed sign-in must not retry in a loop (the per-account throttle would lock the human out; the lockout is
     itself a DoS on `admin`, so exempt the platform test account from the account lock but not from the address one).
   - Confirm in tests that a foundation build already counts as holding app credentials (database or volume), so the
     K185/K190 web gate keeps web use and the admin password apart. `KAISEN_` names are excluded from the user-secret
     count, so do not rely on the password for that.
   - Startup must not recreate `admin` from the env password whenever "no admin exists" (a deleted or demoted admin plus a
     redeploy resurrects a credential the owner may have retired). Create it only when the foundation tables are empty,
     and record that it ran.
5. **Redirects, address and hashing details (K197, LOW).**
   - `next=`: "starts with a single `/`" is not enough; browsers treat `/\host` and `/<tab>/host` like `//host`. Reject
     backslashes, control characters and any value whose parsed result has a scheme or netloc, and compare after
     percent-decoding. Same helper for `Location` in every redirect the foundation issues.
   - Client address: "rightmost `X-Forwarded-For` hop" is right only behind exactly one trusted proxy. Traefik here
     (`externalTrafficPolicy: Local`, forged header dropped) gives that, but a CDN (planned) makes the rightmost hop an
     edge address, and a direct or exported deployment has no proxy at all, so the header is attacker-controlled. Make
     it a setting: `trusted_proxies` count, default 0 = socket peer, set to 1 by the platform deploy. In-cluster callers
     (the worker's `http_request`) share the Traefik address bucket; keep the address limit generous and the account
     limit primary, as in the platform's own login.
   - `hashlib.scrypt` with n=2^15, r=8 needs about 32 MiB and fails at the default `maxmem`; set `maxmem` explicitly,
     cap concurrent hashes with a semaphore (384 MB app limit) and check the address throttle before hashing, or
     sign-in becomes a CPU and memory DoS.
   - `checks.py` should warn on root modules that shadow the standard library or the foundation's dependencies, and on
     `requirements.txt` lines that add an index URL or a VCS source (the platform appends pinned dependencies, but the
     builder still owns the rest of the file).
6. **Do not log the failed-attempt target in clear (privacy).** Audit rows keep address and account; set the retention
   below 90 days for failed sign-ins (for example 14) and document it.

### 10.3 Smaller items for F1/F2

7. Reset and invite links: tokens hashed at rest, single use, 24 h reset expiry, `GET` shows a form and only `POST`
   consumes (link scanners), `Referrer-Policy: no-referrer` on those pages, and token pages excluded from telemetry
   route names.
8. Sign-up policy `open`: reserve `admin`, the test account name and role names; signup can't carry a role; per-address
   signup limit; same response for taken and free emails where the policy allows; normalise case.
9. Disable, role change and password change delete that account's sessions; the must-change flag is enforced
   server-side on every `require_user` route, not only in the portal.
10. Admin data browser (F3): table and column names come only from `register()`, never from request input; foundation
    tables carry a reserved prefix and are refused by name, not by object identity; `editable` is an allow-list, so mass
    assignment is impossible; escape table and event names in the inline SVG charts.
11. Telemetry: cardinality guard on route templates must treat unmatched paths (404s) as `other`; `track()` properties are
    builder-supplied and may carry personal data, so say so in `foundation/README.md` and keep the 7-day raw retention.
12. Raising `KAISEN_MAX_STEPS_PER_RUN` to 6 raises spend per run; keep the existing spend caps as the gate and measure in F4.

### 10.4 Conflicts with existing findings

No conflict with the admin-key work (K187, K188, K191): the foundation's "admin" is an app-level role and must not be
named or reachable like the platform admin. It interacts with K185 and K190 (web gate and secret counting, see item 4),
K186 and K189 (redaction of the password in push, download and transcripts; item 4), and the restore/import path noted
under K195. Open decision for Chas: whether the default `closed` sign-up and a build-owner-only reveal stand (they are
the safer options, so this review recommends yes to both).

### 10.5 F1 code review (security-reviewer, 2026-12-19)

**Verdict: APPROVE WITH CHANGES.** Section 10 is largely honored: strict same-origin CSRF on every unsafe method (no cookie needed),
session rotation, hashed tokens, GET-shows/POST-consumes, throttle before hashing, explicit scrypt maxmem, aggregated and byte-budgeted
audit, aggregated throttle, step-up on the portal's sensitive actions, reserved names, a clean `safe_next`, and an escaping page builder
(every attribute and child goes through `html.escape`; `Safe` is the only bypass and is exported, so the README must say never to wrap
request data in it). No SQL is built from request input; identifiers come from the fixed `fd_` tables or `Db.table`. Items 1 to 3 must be
fixed before F2 wires it into builds; 4 to 7 can ride with F2. Logged as K198 to K204 in the private log.

1. **First admin can never be created (K198, MED).** `_first_admin` returns when `fd_users` is non-empty. The test account is created
   in the same startup and a signup can precede the owner setting the password, so the common sequence "preview first, admin password
   later" ends with no admin and no way back (the marker also blocks recreation). Gate on the marker plus "no user with role admin that
   is not the test account"; document a recovery path (explicit, owner-only, audited). Same hole: the last-admin guard is check-then-write.
2. **DB TLS (K199, MED).** PostgreSQL `verify-ca` is weaker than what the platform ships elsewhere (templates use `verify-full` with the
   same CA text from `db.ca_cert`); use `verify-full` (hostname checks stay on, as the builder prompt requires for MySQL). The MySQL path
   is right (pinned CA via `cadata`, hostname check on, strict-X509 cleared as `app/db_tls.py` does), but `DB_TLS=off` for MySQL is
   unnecessary: the platform only emits `DB_TLS` for PostgreSQL and owns the `DB_` names, so remove the MySQL off switch. In
   `_url_from_env`, any `DB_TLS` value selects PostgreSQL; key off `DATABASE_URL`/scheme, not that. PG `require` without a CA matches the
   platform's no-CA server mode and is acceptable. The CA temp file is never removed (low).
3. **`csrf_exempt_prefixes` (K200, MED).** Empty by default it is inert (`str.startswith(())` is False), but it is read from the config
   dict that builder code writes, so `"/"` or `"/admin"` silently disables CSRF for sign-in and the portal, and `"/api"` also matches
   `/apiary`. Required: reject any prefix that is not `/segment/` form or that overlaps `/login /logout /signup /invite /reset /account
   /admin /__foundation`; apply the exemption only when the request has no session cookie (a bearer-token API). Add tests for each.
4. **Test account (K201, LOW/MED).** Disabling it on a later start is right, but the hash stays valid and the portal's enable button
   (no step-up) brings back a builder-known admin. On disable overwrite `pw_hash` with an unusable value; refuse enable, role change and
   delete of `is_test` rows in the portal. Also add step-up to disable/enable of admins. It currently counts toward `admin_count`.
5. **Hashing and throttling (K202, LOW/MED).** The semaphore waits forever, so many sign-in attempts from many addresses occupy the
   whole thread pool, which also serves every other route. Use a timed acquire and return 503. Failures are counted after hashing, so a
   parallel burst clears the "count before hash" check once per thread; record the attempt first and clear it on success.
6. **Address bucket (K203, LOW).** `trusted_proxies=0` is right as a library default, but behind Traefik every visitor then shares one
   address, so 30 failures or 5 sign-ups lock out everyone. F2 must set 1 and test it. Account lockout of a named user by anyone
   (10 failures) is accepted as designed; the admin recovery path in item 1 matters more for that reason.
7. **Pruning (K204, LOW).** Over budget, prune deletes oldest rows of any kind; evict failed sign-ins and expired throttle rows first so
   admin actions and live lockouts survive a distributed flood. Tests cover the budget but not kind priority.

Smaller notes: WebSocket scopes bypass the CSRF middleware (no websocket routes today; say so in the README). A request with neither
`Sec-Fetch-Site` nor `Origin` and no session (curl, the worker's `http_request`) is rejected on `/login`, so the `as_admin` tool must send
`Origin`; add that to the F4 tool spec. With `trusted_proxies=0` an `https` Origin will not match the plain-http scheme Traefik forwards,
so browsers without `Sec-Fetch-Site` fail closed; keep it 1 on the platform. Dependencies and Python 3.11 compatibility are covered by
the package tests. Decided as acceptable: missing admin password is a warning (but see item 1), `KAISEN_ADMIN_PASSWORD` in process
env (section 10.1), lazy `dummy_hash`, `verify_password` refusing stronger-than-current parameters.

### 10.6 F1 fix re-review (security-reviewer, 2026-12-19)

**Sign-off for K198 to K204 (code review only).**
- K198: first admin is created when no enabled non-test admin exists and the marker is absent; the check is a `FOR UPDATE` read that
  opens its transaction. Recovery is `FOUNDATION_ADMIN_RESET=1` plus a password env: it runs once per distinct password (a stamp of
  `sha256("reset:"+password)` in `fd_meta`), so a restart loop or a stale env var does not repeat it; it ends the admin's sessions,
  forces a password change and writes an audit row. The inputs are environment variables (owner or platform), never request data, so an
  end user can't trigger it. Residual (accepted): the stamp is an unsalted hash of a 16+ character password stored in the app database;
  setting the same password as before resets `admin` once to that known value; a builder with env access can do the same by design.
- K199: PostgreSQL uses `verify-full` with the CA; MySQL has no off switch; the engine for `DB_*` parts comes from `database_engine`,
  never from `DB_TLS`; the CA temp file is removed.
- K200: prefixes must be whole-segment, no dot segments, may not overlap the protected paths, and apply only without a session cookie.
- K201: test hash is `!disabled`; portal can't enable, change role or delete the test account; step-up added to disable/enable.
- K202: slot wait 5 s then 503; attempts counted before hashing and undone on success.
- K203: `trusted_proxies` can be set from `FOUNDATION_TRUSTED_PROXIES`; F2 must still set it to 1 (assert in the F2 deploy test).
- K204: failed sign-in rows are evicted first; last-admin guard uses the locking read first in its transaction. Remaining: add the
  `@pytest.mark.mysql` two-session test required by K174 for the guard if not present (tenant library, not the platform suite).

### 10.7 F2 code review (security-reviewer, 2026-12-19)

**Verdict: APPROVE. No must-fix.** The 134 foundation tests pass. Logged as K205 to K208 (all LOW, private log).

- **Reserved paths (K195):** verified closed. The only file writers are the builder tools (write, edit, delete, all through
  `_guard`), `snapshots.restore` and `fork_build` (both through `admit_files` plus `sync`). There is no GitHub import,
  rename or other route that stores files. Hashes come from the platform copy loaded at import, never from the build.
  Re-adding the key after removing it makes `sync` overwrite library files and delete other reserved paths (case
  variants, `foundation.py`), so a tree prepared while the key was off cannot survive. A broken manifest keeps the lock
  file, so the paths stay protected.
- **Passwords:** stored as reserved `KAISEN_` secret rows; `buildsecrets.rows` hides them from list, describe, names,
  cap and delete; the name check keeps the human from setting them; they are in `load_for_build` (download, push, logs,
  transcripts) and in the rollback-safe deploy transaction.
- **Reveal route:** creator only, membership 404, read keys refused, disabled keys handled by the auth dependency, audit
  row, `no-store`. Gap: see K206.
- **as_admin:** host from `live_app`, fixed path, no redirects, one attempt per step (set before the request), reviewer
  excluded by type, session and CSRF cookie values added to the step redaction set, Origin only for the builder.
  Accepted limit: a CSRF token printed in page HTML (not a cookie) is not masked; it is useless without the session.
- **Web gate:** foundation requires a database or volume, so with the gate on a web-used build never deploys. With the
  gate off it still receives the admin password. Decision: leave it; it is the same class as `DATABASE_URL`, which that
  setting already admits (K207 records it as accepted).
- **Deleting clashing files:** acceptable, but see K208.
- **Without `foundation`:** the diff is a no-op for those builds (guards read the manifest, `sync` returns early, secrets
  query only adds a name filter); the identity tests pass.

### 10.8 F3 review (security-reviewer, 2026-12-20)

Code review only (no suite run). Scope: telemetry, telemetry pages, data browser, throttle-bucket fix, F2 follow-ups K205, K206, K208.
Verdict: approve with two must-fix items (K209, K210). Findings in the private log as K209-K213.

What holds: request cardinality (matched templates only, 404 and unmatched go to `other`, method is not part of the key, 200-route cap, minute rows merged to hourly, row-count trim); error groups keep type and frames only (no message, no locals, no source lines; hash over type, route and frames; 500-group cap plus byte trim); `track()` validation and byte-budgeted trims; SVG and HTML built only through the escaping `tag()`; data browser identifiers only from `register()`, `fd_` refused by name (case-insensitive), `editable` is an allow-list and the primary key is never updated, DB errors are not echoed; middleware wraps all of its work in try/except; counters guarded by a lock. The throttle fix is correct (undo targets the bucket the hit went into, `None` is a no-op) and the regression test covers it. K205, K206, K208 are implemented as described.

Fixed in the working tree (with tests): default `list_columns` skipped nothing, so a table registered without `list_columns` showed password-hash-like columns in its first six (K209); `$` in the event, property and table name patterns accepted a trailing newline (now `\Z`, K211).

Open: delete works on any registered table, including view-only ones (K210); string primary keys are not URL-quoted in links (K212); small items K213 (sync DB calls on the event loop for first-request route load and `track()`, rollup race between two flushers, `json.loads` RecursionError on admin input, `before_foundation` snapshots can rotate out restore points).

### 10.9 Boot check review (security-reviewer, 2026-12-20)

Verdict: approve. Per 10.1 this is drift defence, and it does that job.

- The expected hash comes from the platform (`appfoundation.lock_sha256`, from the platform's HASHES) and travels as the
  reserved `KAISEN_FOUNDATION_SHA256` env. User env and build secrets with `KAISEN_` names are filtered or rejected, so
  neither can set or override it. Non-foundation specs are unchanged (tested).
- The check runs right after extraction and the upload check, before install, tests and start. Symlinked files or
  directories, unlisted files, missing files and a case variant of `foundation/` are refused. Messages carry names, not content.
- Hard links add nothing: content is hashed, not inodes. Unset env with a lock present only warns, which is fine for
  an older platform (the runtime pin and the platform ship separately).
- Residuals: K214 (shadowing variants beyond `foundation.py`), K215 (no re-check after install/tests, same uid), K216
  (the hash comes from the installed lock version, so a stale lock file in a build fails the boot until sync runs).

Lead follow-up (2026-12-20): K214 fixed in boot.py with tests. K216 is mitigated on the deploy path: `deploy_build` calls `appfoundation.sync` before bundling and `sync` compares contents, so a library change under the same version is written into the build (and its lock) before the bundle and `KAISEN_FOUNDATION_SHA256` are computed.
