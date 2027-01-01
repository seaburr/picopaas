# PicoPaaS API

Base URL: `https://platform.picopaas.xyz`. JSON in, JSON out. FastAPI also serves interactive docs at
`/docs` and `/redoc` and the schema at `/openapi.json`, but only to a signed-in active user (browser session or any API
key); everyone else gets the same 404 as an unknown path. The schema never lists `/admin` or `/root` routes (documented here only).

## API key budget

Every request an API key authenticates (any scope) counts against that key:
`API_KEY_RATE_PER_MINUTE` (default 120) and `API_KEY_RATE_PER_HOUR` (default 3000). Over either: 429 with
`Retry-After` and "This API key made too many requests (N per minute|hour). Try again in S seconds."; the first refusal
in a window writes audit row `api_key.rate_limited` (target: the key's owner, detail `key_id=<id> window=...`).
Browser sessions aren't counted. Bearer tokens matching no key are counted (one global per-minute row) and throttled per client IP:
`INVALID_API_KEY_IP_MAX_PER_MINUTE` (30) and `INVALID_API_KEY_IP_MAX_PER_HOUR` (300). Past either, a wrong key gets 429 with `Retry-After`; a valid key from the same address is never blocked.

## Endpoint index

Auth levels are defined under Authentication; **owner** = active and the app is yours (administrators can also use routes marked "owner or admin"). API keys work wherever a user is accepted except where marked "session only".

| Method | Path | Auth |
|---|---|---|
| GET | `/healthz` | public |
| POST | `/auth/register`, `/auth/login`, `/auth/logout` | public |
| GET | `/bootstrap` | user |
| GET | `/auth/me` | user |
| PATCH | `/auth/me` | user |
| POST | `/auth/change-password` | user |
| POST, GET, DELETE | `/api/keys`, `/api/keys`, `/api/keys/{key_id}` | active (create and revoke: session only) |
| GET | `/templates` | active |
| POST, GET | `/apps`, `/apps` | active |
| POST | `/apps/spec` | active |
| POST | `/apps/{app_id}/move` | project owner of both projects |
| POST, GET | `/projects`, `/projects` | active |
| GET, PATCH, DELETE | `/projects/{project_id}` | member (PATCH, DELETE: project owner) |
| GET | `/projects/{project_id}/members` | member |
| PATCH, DELETE | `/projects/{project_id}/members/{user_id}` | project owner, session only (DELETE of yourself = leave) |
| POST | `/projects/{project_id}/leave` | member, session only |
| POST, GET | `/projects/{project_id}/invites`, `/projects/{project_id}/invites` | project owner (POST: session only) |
| DELETE | `/projects/{project_id}/invites/{invite_id}` | project owner, session only |
| POST | `/invites/{token}/accept` | active, session only, rate limited |
| GET, PATCH | `/admin/projects`, `/admin/projects/{project_id}` | admin (PATCH is **web login only** and sets the project's app limit). GET with no query parameter: the shared projects as a plain list. With `q` (case-insensitive substring of name or an owner's email, max 100), `limit` (1..`ADMIN_PROJECTS_PAGE_MAX`, default `ADMIN_PROJECTS_PAGE_DEFAULT`), `offset` and/or `include_personal=true`: `{items [AdminProject], total, limit, offset}`. Both forms set `X-Total-Count`. |
| GET, PUT | `/admin/projects/{project_id}/features` | admin; PUT is **web login only**. PUT `{kaisen_web_search?: bool, kaisen_uploads?: bool, kaisen_browser_errors?: bool}` (omitted = unchanged); both return `{project_id, name, kaisen_web_search, kaisen_uploads, kaisen_browser_errors}`. 404 unknown project, 422 bad body. Audit `kaisen.web_search_flag` / `kaisen.uploads_flag` / `kaisen.browser_errors_flag`. `AdminProject` rows carry `kaisen_web_search_enabled` (default true), `kaisen_uploads_enabled` and `kaisen_browser_errors_enabled` (both default false). |
| GET, PATCH, DELETE | `/apps/{app_id}` | owner |
| POST | `/apps/{app_id}/rotate-credentials` | owner |
| PUT, DELETE | `/apps/{app_id}/domain` | owner |
| POST | `/apps/{app_id}/domain/verify` | owner |
| GET | `/apps/{app_id}/logs`, `/pods/{pod}/events`, `/events`, `/metrics-history`, `/advice`, `/image-history` | owner or admin |
| GET | `/apps/{app_id}/database/usage`, `/storage/usage` | owner or admin |
| POST | `/apps/{app_id}/storage/delete` | owner or admin |
| POST | `/apps/{app_id}/storage/presign` | owner or admin; PUT needs a full-scope key |
| POST | `/apps/{app_id}/restart`, `/check-image`, `/rollback` | owner or admin |
| POST | `/apps/{app_id}/sleep`, `/wake` | owner (members; no admin override) |
| GET, POST, DELETE | `/apps/{app_id}/deploy-hook` | GET: active; POST (create or rotate) and DELETE: session only |
| POST | `/hooks/deploy/{token}`, `/hooks/deploy` | public: the deploy-hook token is the credential (path, or `Authorization: Bearer`) |
| GET, POST | `/apps/{app_id}/jobs`; GET, PATCH, DELETE `/apps/{app_id}/jobs/{job_id}`; GET `/apps/{app_id}/jobs/{job_id}/logs` | project member (not admins); writes need a full-scope key |
| POST, GET | `/apps/{app_id}/runs`; GET `/apps/{app_id}/runs/{run_id}`, `/runs/{run_id}/logs` | project member (not admins); POST needs a full-scope key |
| GET, POST, PATCH | `/apps/{app_id}/backups` | owner or admin; POST and PATCH need a full-scope key |
| DELETE | `/apps/{app_id}/backups/{run_id}`, `/apps/{app_id}/backups/sets/{set_id}` | owner or admin; needs a full-scope key |
| POST | `/apps/{app_id}/backups/sets/{set_id}/download` | owner or admin; full-scope key |
| POST | `/apps/{app_id}/backups/{run_id}/restore` | project member or admin; not a read-scope key (details in the Backups section) |
| POST, GET | `/apps/{app_id}/backups/{run_id}/download`, `/apps/{app_id}/backups/exports`, `/apps/{app_id}/backups/exports/{export_id}` | owner or admin; POST needs a full-scope key |
| GET, PUT | `/admin/apps/{app_id}/backups` | admin; PUT needs a full-scope key (lock backups off for an app, per-app ceiling) |
| POST | `/admin/backups/{run_id}/restore` | admin, full-scope key |
| POST, GET | `/admin/platform-backups/{run_id}/download`, `/admin/platform-backups/exports/{export_id}` | admin, **browser session only** (403 with an API key, any scope); POST also needs the admin's current password |
| GET | `/admin/users`*, `/admin/apps`, `/admin/advice`, `/admin/audit`*, `/admin/audit/export`*, `/admin/settings`*, `/admin/db-servers`, `/admin/health`, `/admin/health/backups`, `/admin/health/logs[/pods|/download]`, `/admin/backups`, `/admin/docs/admin-guide` | admin (*browser session only: 403 with any API key) |
| PATCH | `/admin/users/{user_id}` | admin (API key allowed; app_limit only, capped) |
| POST | `/admin/users/{user_id}/approve`, `/unsuspend`, `/restore-all`, `/reset-password`, `/promote`, `/demote`, `/reject` | admin, **web login only** (403 "This admin action needs a web login, not an API key." with any key) |
| DELETE | `/admin/users/{user_id}` | admin, **web login only** |
| PATCH | `/admin/users/{user_id}` | admin, **web login only** (sets the user's app limit) |
| DELETE, PUT, PATCH | `/admin/apps/{app_id}`, `/admin/apps/{app_id}/replicas`, `/admin/apps/{app_id}/resources` | admin, **web login only**: keys can stop, only a web login changes or restores |
| DELETE | `/admin/apps/{app_id}` | admin (API key allowed) |
| PUT | `/admin/settings`, `/admin/banner`, `/admin/projects/{project_id}/kaisen-uploads` | admin, **web login only** |
| POST, PATCH, DELETE / PUT, DELETE | `/admin/db-servers[/{server_id}]` / `/admin/apps/{app_id}/platform-host` | admin, **web login only** (a db server receives every new tenant database and its password; since 2026-11-17) |
| POST | `/admin/apps/{app_id}/suspend` | admin; web login or a full-scope admin key (see "Kill switch" below). With a key: 409 for an app a platform admin owns or co-owns, 429 past the per-key hourly stop cap |
| POST | `/admin/apps/{app_id}/unsuspend` | admin, **web login only** |
| POST | `/admin/projects/{project_id}/suspend` | admin; web login or a full-scope admin key (key: 409 for a project a platform admin owns or co-owns, 429 past the hourly stop cap) |
| POST | `/admin/projects/{project_id}/unsuspend` | admin, **web login only** |
| GET, PUT | `/admin/projects/{project_id}/kaisen-uploads` | admin (older alias of `/features`, uploads flag only; see Kaisen file uploads) |
| GET, DELETE | `/admin/kaisen/uploads`, `/admin/kaisen/uploads/summary`, `/admin/kaisen/builds/{id}/uploads/{uid}` | admin (search by hash: browser session only; platform totals; takedown) |
| GET | `/admin/suspensions` | admin (browser session only) |
| PUT | `/admin/apps/{app_id}/replicas` | admin |
| PATCH | `/admin/apps/{app_id}/resources` | admin |
| GET | `/api/banner` | none (public) |
| GET, PUT | `/admin/banner` | admin |

## Authentication

| Method | How |
|---|---|
| Session cookie | `POST /auth/login` or `/auth/register` sets an HttpOnly `__Host-session` cookie (plain `session` in dev) (JWT, 7 days, `SameSite=Lax`, `Secure` outside dev). The UI uses this. |
| API key | `Authorization: Bearer pp_sk_...` (created under **Account → API keys**, browser only). A `full` key works on every endpoint that accepts a user; a `read` key is limited to safe methods (see API keys below). The cookie is checked first. |

Auth levels used below:

- **public**: no auth.
- **user**: any logged-in, non-deleted user (pending and suspended included).
- **admin**: role `platform_admin`; anyone else gets `403` "This needs administrator access." (API keys of an
  administrator work too; a `read` key can only call the GET endpoints.)
- **active**: user with status `active`. Pending gets `403` "Your account is waiting for administrator approval..."; anything
  else gets `403` "Your account is suspended and your apps are stopped...".

Missing auth is `401` "You're logged out. Log in again, or check that your API key (PICOPAAS_TOKEN) is valid and not revoked."

Error `detail` strings are written for people and may be reworded; match on the status code, not the text.

Request bodies reject unknown fields (422). Common errors: 401 not logged in, 403 forbidden, 404 not found
(also for other people's apps), 409 conflict, 422 validation, 502 an upstream service (registry, database server,
bucket) failed.

An example call that works with an API key:

```bash
curl -sS https://platform.picopaas.xyz/apps -H "Authorization: Bearer $PICOPAAS_TOKEN"
```

## Scripting the API

The UI and the API share a host. Don't send a browser-style `Accept: text/html` or `Sec-Fetch-Mode: navigate` header on GET, or you may get the UI's HTML instead of JSON.

## Health

| Method | Path | Auth | Response |
|---|---|---|---|
| GET | `/healthz` | public | `{"status": "ok"}` |
| GET | `/metrics` | `Authorization: Bearer $METRICS_TOKEN` (env, for a Prometheus scraper) or a platform-admin browser session; anyone else gets 404 | Prometheus text format: `picopaas_http_requests_total{method,path,status}` and `picopaas_http_request_duration_seconds` (histogram) and `picopaas_http_requests_in_flight` (`path` is the route template, e.g. `/apps/{app_id}`; unknown URLs are `unmatched`); gauges `picopaas_users`, `picopaas_apps`, `picopaas_database_servers{type="mysql"\|"psql"}`, `picopaas_volumes`, `picopaas_blob_storage_buckets`, `picopaas_databases`, `picopaas_cluster_nodes` (from the cached Health snapshot; 0 while warming), `picopaas_cluster_nodes_max` (`MAX_NODES`, 0 when unset). Per process (each replica reports its own HTTP counters). |

## Conditional GETs (ETag)

`GET /auth/me`, `/projects`, `/apps` and `/apps/{id}` send a weak `ETag` (hash of the body plus the caller's user id) and `Cache-Control: private, no-cache`. Send it back as `If-None-Match` and an unchanged response is a `304` with no body; the browser revalidates every time and never shares the entry. Other JSON responses stay `no-store`.

## Auth (`/auth`)

| Method | Path | Auth | Body | Response |
|---|---|---|---|---|
| POST | `/auth/register` | public | `{email, password, accept_terms}` (email valid, password 8 to 256, `accept_terms` must be `true` else 422) | 201 `User`; sets cookie. The first user is `platform_admin`/`active`; later ones are `user`/`pending`. Enumeration-safe: registering an existing email also returns 201 with a `pending` `User` and a cookie, but the cookie authenticates nobody (`/auth/me` is 401) and nothing changes. No email is sent. |
| POST | `/auth/login` | public | `{email, password}` | 200 `User`; sets cookie. 403 "Your access request wasn't approved. Contact the platform administrator if you think this is a mistake." (no cookie) when the password is CORRECT and the account is `rejected`; a wrong password or unknown email stays the generic 401, so it reveals nothing. 401 "Email or password is wrong..." (same for unknown emails and deleted users; failures are audited as `login.failed`). |
| POST | `/auth/logout` | public | none | 204; clears cookie. |
| GET | `/bootstrap` | user (any status, session or API key) | none | `{me, projects, banner}`: exactly what `GET /auth/me` (`MeOut`), `GET /projects` and `GET /api/banner` return, in one round trip for the app shell's first load. A pending or suspended account gets its `me` and `projects: []` (`/projects` is 403 for it). 401 anonymous. `Cache-Control: no-store`. |
| GET | `/auth/me` | user | none | `User` plus `max_apps`, `app_limit_effective`, `features` and `limits` |
| PATCH | `/auth/me` | user (session or API key, same as change-password) | `{timezone?: string \| null, theme?: "dark" \| "light", onboarding_dismissed?: boolean}`. An omitted field is unchanged. `timezone`: an IANA name such as `America/New_York`, or `UTC`; an explicit `null` clears it (the browser's timezone is used). `theme` and `onboarding_dismissed` (the getting-started dialog was dismissed) are never `null`. | 200 `MeOut`. 422 "Unknown timezone" for a name not in the tz database, 422 for any other `theme` (including `null`). Unknown fields are rejected. Audited as `user.update_profile` (the detail has the resulting timezone, theme and onboarding_dismissed). |
| POST | `/auth/change-password` | user (any status) | `{current_password, new_password}` (new: 8 to 256, must differ) | 204. 400 if `current_password` is wrong; 422 for a bad new password. Clears `must_change_password` and ends every other session of the account; a browser session gets a new cookie and goes on. API keys keep working. Audited as `user.change_password`. |

`User`: `id, email, role ("user"|"platform_admin"), app_limit, status ("pending"|"active"|"suspended"|"deleted"|"rejected"),
created_at, must_change_password, timezone` (IANA name or `null` = use the browser's timezone), `onboarding_dismissed` (`false` by default), `theme` (`dark` by default, or `light`; the UI applies it and keeps a per-browser copy). New users get `app_limit` 1. `must_change_password` is set by an admin password
reset and is informational only (the server doesn't block other calls).

`/auth/me` adds:
- `max_apps`: the ceiling on `app_limit` for this account (`max_apps_per_admin` for platform admins, else `max_apps_per_user`). `app_limit_effective`: the number of apps this user may have
  (administrators are exempt on create).
- `features: {databases, storage, volumes, db_engines}`: `volumes` is true when persistent volumes are enabled
  (`VOLUMES_ENABLED`). `databases` is true when a new database could be placed now (an `active`
  database server with a free slot; draining and full servers don't count). `db_engines` lists the engines with room
  now, a subset of `["mysql", "pg"]` (`databases` is true when it's non-empty); use it for the engine picker. `storage` (blob storage) is true when the platform has bucket
  credentials configured. Hide the matching option when a flag is false.
- `limits: {cpu_limit_m, mem_limit_mi, cpu_request_m, mem_request_mi, image_mb, db_mb, bucket_mb, ephemeral_mi, egress_mbit,
  volume_max_gi, volume_default_gi, volume_override_max_gi, volume_default_mount_path, override: {cpu_min_m, cpu_max_m, mem_min_mi, mem_max_mi}, owner_controls}`: the platform defaults (`image_mb`, `db_mb`, `bucket_mb`
  and `ephemeral_mi` (scratch disk) are per-app defaults an administrator can raise) and the CPU/memory range an
  administrator may override per app. `owner_controls` is what a new app's resource sliders need: an object keyed `cpu_limit_m`, `mem_limit_mi`, `ephemeral_limit_mi`, `storage_quota_mb`, each a `ResourceControl` `{value, owner, min, max}` (no admin override exists yet: `value` = `max` = the platform default, `owner` is `null`, `min` is the owner floor from `app/config.py`).

## API keys (`/api/keys`, active)

Keys have one of two access tiers (`scope`): **`full`** (default; everything your account can do) or **`read`**
(only safe methods `GET`/`HEAD`/`OPTIONS`; a mutating request returns **403**). Key management is
**browser-session only**: an API key at any scope can't create or revoke keys (a leaked key can't mint more or
change a scope). Pre-existing keys are `full`.

| Method | Path | Response |
|---|---|---|
| POST | `/api/keys` | Optional body `{"name": "...", "scope": "read"\|"full"}` (name trimmed, printable, max 64, blank = unnamed; scope defaults `full`; unknown fields and other scope values rejected 422). 201 `{id, key, prefix, name, scope, created_at}`. The raw `key` is shown **once**. **Session only** (403 with an API key). 409 once you have `MAX_ACTIVE_API_KEYS_PER_USER` (25) active keys; revoking one frees a slot. Each key has its own request budget (120/minute, 3000/hour, then 429 with `Retry-After`). |
| GET | `/api/keys` | Your keys as `{id, prefix, name, scope, created_at, last_used_at, revoked_at}`, newest first. `last_used_at` updates at most every 5 minutes. |
| DELETE | `/api/keys/{key_id}` | 204. Revokes (idempotent). **Session only** (403 if called with an API key). 404 if not yours. |
| GET | `/admin/users/{user_id}/api-keys` | Admin only. That user's keys in the `GET /api/keys` row shape (newest first, never the secret or hash). 404 unknown user. |
| DELETE | `/admin/users/{user_id}/api-keys/{key_id}` | Admin only, **session only** (403 with an API key). 204, idempotent; 404 if the key isn't that user's. Audit `apikey.admin_revoke`; the user isn't notified (their next call gets 401). `GET /admin/users` rows also carry `api_key_count` (active keys). |

## Templates (`/templates`, active)

`GET /templates` returns the static one-click starter catalog, a list of `{id, name, description, image, port,
wants_db, db_engine, wants_storage, env{KEY: value}, secrets[{key, hint}], health_check{path, timeout_seconds}|null,
volume{size_gi, mount_path, required}|null, resources{cpu_limit_m, mem_limit_mi, ephemeral_limit_mi, storage_quota_mb}|null, notes, docs_url, upstream_docs_url}` (`env` values may be `${{ ref }}` references; `resources` suggests owner-slider values (names as in `AppCreate.resources`; any field may be absent, `null` = no suggestion): IT-Tools and Excalidraw ship `{cpu_limit_m: 100, mem_limit_mi: 96, ephemeral_limit_mi: 64}` and `static-site` `{cpu_limit_m: 100, mem_limit_mi: 64, ephemeral_limit_mi: 64}`; the others have `null`. `secrets` are
names to create as empty secret env vars, `hint` says how to generate the value; `docs_url` is the example README, `upstream_docs_url` the app's official docs). Today:
`ghost`, `wordpress`, `directus`, `grafana`, `grafana-pg`, `n8n`, `shlink`, `miniflux`, `forgejo`, `memos`, `vikunja`, `umami`, `ntfy`, `it-tools`, `excalidraw`, `vaultwarden`, `wikijs`, `wakapi`, `pocket-id`, `status`, `static-site`. A template is a prefilled `POST /apps` body; nothing is created.

## Apps (`/apps`, active)

`App` response: `id, owner_id, name, hostname (full, e.g. clever-robin-a1b2c.picopaas.xyz), image, port,
image_digest, auto_update, image_checked_at, image_update_error, want_db, db_engine (`mysql`|`pg`), want_storage, health_check_enabled, health_check_path, health_check_timeout_seconds, replicas, volume, status, status_detail, status_reason, retry_at, created_at, last_event, resources, quota, custom_domain, platform_subdomain, platform_host, env[]`.
`replicas` is set by an administrator only (default 1). `volume` is null, or `{size_gi, mount_path, phase}` (`phase` is the
PVC phase, `Pending` or `Bound`, null until the first deploy). Request one with `volume: {size_gi?, mount_path?}`
on `POST /apps` and `PATCH /apps/{id}` (defaults `1` GiB and `/data`; behind `VOLUMES_ENABLED`, else 422
`Persistent volumes aren't enabled on this platform.`). `mount_path` must be absolute, without `..`, not `/` and not under
`/proc /sys /dev /etc /usr /bin /sbin /lib /tmp /run`, at most 255 characters. Rules: `size_gi` is capped at `limits.volume_max_gi`
(422) and only grows (shrinking is 422; an administrator-granted value can be re-sent); `volume: null` is 422 (volumes are never
detached; delete the app); an app with replicas above 1 can't get a volume (409), and a volume app can't scale above 1
(409, also on `PUT /admin/apps/{id}/replicas`); at `VOLUMES_MAX_TOTAL` platform volumes, adding one is 409.
A volume app rolls with the `Recreate` strategy (a short gap per deploy). Changing size or mount path re-deploys. `platform_subdomain` / `platform_host` are an admin-assigned fixed label and its full host (for example `blog.picopaas.xyz`), or null; the generated `hostname` keeps working. `db_engine` is only meaningful when `want_db` is true.
`custom_domain` is null when none is attached, else `{host, status (pending|active|error), verified_at, error, challenge_host, challenge_token, cname_target}` — the last three are the DNS records the user must create. `status_detail` is a sentence for people; `status_reason` is a machine code for `error` (for example `image_pull`, `crash_loop`, `oom`, `not_ready`, `disk`, `timeout`, `root_image`, `config`, `quota`, `env_invalid`, `unreadable_secrets`, `db_capacity`, `db_failed`, `storage_failed`, `unknown`); it's null unless `status` is `error`.
`sleeping` (bool, on every app output) is true from the moment Sleep is accepted until Wake; `status` is then `sleeping` (unless the app is `suspended` or `error`).
`updating` (bool, on every app output, also `app` in the Kaisen build detail) is true when `status` is `pending` (queued) or `deploying` AND the app has reached running before (it has an image-history entry) AND it has no persistent volume: the old version keeps serving while the new one starts (rolling update, no downtime). False on a first deploy, for volume apps (they restart, with real downtime) and in `error`. `status` itself is unchanged.
`quota` is `{db, storage, volume}`, each `{size_bytes, limit_bytes, over_quota}` or null when the app has no such resource; it comes from the last quota poll (DB every 60s, blob storage every 5 min), with no live calls. `volume` is the measured used bytes (`df` of the mount, taken by a tiny `MODE=stat` Job about every 15 min and by every volume backup; limit = volume size); null with no volume or before the first measurement. `last_event` is `{id, at, kind, message, dismissed_at}` for the newest restart event (`disk`, `evicted`, `oom`, `crashed`) if under 24 hours old and not dismissed, else null. `running_since` (only `GET /apps/{id}`, else null) is the ISO start time of the longest-running Running pod, null when none runs (the client computes uptime, so the ETag stays stable). `image_update_error` is null once the owner dismissed it, until a different error is recorded.

Alert dismissal (owner only; others 404): `POST /apps/{id}/alerts/{kind}/dismiss`, `kind` = `event` (hides `last_event`) or `image_update` (hides `image_update_error`); returns the app. A dismissal lasts until a new occurrence (a new restart event or a different update error). Per event: `POST` / `DELETE /apps/{id}/events/{event_id}/dismiss` dismiss / restore it and return it; `GET /apps/{id}/events` items carry `id` and `dismissed_at`. `GET /apps/{id}/logs` also returns `uptime_seconds` and per-pod `pod_info[].started_at` / `uptime_seconds`. `retry_at` is when an app in `error` will next be retried (or null). `resources` is
`{cpu_request_m, cpu_limit_m, mem_request_mi, mem_limit_mi, ephemeral_limit_mi, db_max_connections, db_quota_mb,
storage_quota_mb, image_size_mb, egress_mbit, overridden, exceeds_platform_caps, defaults}`: the effective per-app values (platform
defaults unless an administrator overrode them) and `defaults` (the platform default of each field for this app's DB engine).
Each `env` item: `{key, value, is_secret, undecryptable}`. Secret values are returned as `********`. If a stored
value can't be decrypted (platform key changed) `undecryptable` is true and `value` is empty.

Statuses: `pending, deploying, running, error, suspended, deleted`.

| Method | Path | Body | Response / notes |
|---|---|---|---|
| POST | `/apps` | `AppCreate` | 201 `App` (status `pending`). 403 "You've reached your limit of N apps..." (`app_limit_effective` from `/auth/me`; administrators exempt); 422 for image or env problems; 409 if no hostname could be reserved (retry). |
| GET | `/apps` | none | List of `App`, newest first. |
| GET | `/apps/{app_id}` | none | `App`; 404 "We can't find that app..." (also for other people's apps). |
| PATCH | `/apps/{app_id}` | `AppUpdate` | `App` (owner only; others, including administrators, get 404). 403 "This app is suspended by an administrator..." Changing image, port, env or health check sets status `pending` and redeploys. |
| DELETE | `/apps/{app_id}` | none | 204. Soft delete; the reconciler tears down the namespace, database and bucket. 403 if suspended. Owner only (administrators use `DELETE /admin/apps/{app_id}`). |
| POST | `/apps/{app_id}/rotate-credentials` | `{"target": "db"\|"storage"}` | `App` (status `pending`). 409 "Your database is still being created..." or the blob storage equivalent (also when the app has no database or bucket); 502 "Couldn't rotate the credentials, so the old ones still work..."; 403 if suspended. |
| GET | `/apps/{app_id}/database/usage` | none | Live `{size_bytes, limit_bytes, over_quota}`. 404 without a database; 502 if the DB server is unreachable. Owner or admin. |
| GET | `/apps/{app_id}/storage/usage` | none | Live `{size_bytes, limit_bytes, over_quota, objects, top_prefixes[{prefix, size_bytes, objects}]}` (top 5 first-path-segment prefixes). 404 if no bucket. Owner or admin. |
| POST | `/apps/{app_id}/storage/delete` | `{"prefix": "..."}` or `{"all": true}` (exactly one; 422 otherwise) | `{deleted, size_bytes, truncated, over_quota}`. Deletes with the platform's credentials (an over-cap app's own key is read-only), at most 5000 objects per call (`truncated` = more remain). Re-measures; once under the cap the read-write key is restored at once. Audit-logged as `app.storage.delete`. Owner or admin. |
| GET | `/apps/{app_id}/events` | none | Recent events, newest first, at most 20: `[{at, kind, message}]`. `kind` is `disk` (over the app's local scratch disk, 250 MB by default), `evicted` (other eviction), `oom` (out of memory) or `crashed` (non-zero exit; the message has the code) or `rollback` (a new image failed to start and the previous version was restored) or `restore` (an owner restore finished or failed). Recorded once per occurrence by the reconciler. Owner or admin; others get 404. |
| GET | `/apps/{app_id}/logs?tail=N&pod=NAME` | none | `{lines[], pod, note, pods[], sections[{pod, lines[], note, restarts}], pod_info[{name, created_at, phase, ready, current}]}`. `pods`/`pod_info` list live (non-finished) pods only, current first, then Running, then newest; Succeeded/Failed (e.g. Evicted) pods are left out unless no live pod exists, then the newest finished one is shown so crash logs stay reachable. `pod_info` has one entry per pod in `pods`; `current` is true for running, ready pods of the newest rollout (false for old, terminating or crash-looping pods). Multi-pod aware: with no `pod`, every pod is read; `sections` is per pod, `pods` lists the names you can pass as `?pod=` (unknown name: 404), and `lines` is the flat view grouped under `=== pod NAME ===` headers (`pod` is null when several pods are merged, the name when one). `tail` is per pod, 1 or more, default 200, capped at 1000. `lines` is empty and `note` explains why when there's no pod or the logs can't be read. Owner or admin. |
| GET | `/apps/{app_id}/pods/{pod}/events?format=text\|json` | none | Kubernetes Events about one pod, oldest first. Default `text/plain` download (`Content-Disposition: attachment; filename="<app-name>-<pod>-events.txt"`): a first `#` line noting Kubernetes keeps events about 1 hour, then one line per event: `<ISO time>  <type>  <reason>  x<count>  <message>`. `?format=json` returns `[{at, type, reason, count, message}]`. 404 if the pod isn't one of the app's pods. Owner or admin. |
| GET | `/apps/{app_id}/metrics-history` | none | `{points[{ts, cpu_m, mem_mi, pods, per_pod{POD:{cpu_m,mem_mi}}}], cpu_limit_m, mem_limit_mi, replicas, pods, cpu_capacity_m, mem_capacity_mi}`. Point `cpu_m`/`mem_mi` are SUMS over `pods` pods; `cpu_limit_m`/`mem_limit_mi` are PER POD. Draw usage against `cpu_capacity_m`/`mem_capacity_mi` (= max(replicas, latest pods) x per-pod limit); a past point's own capacity is `point.pods x` per-pod limit. `per_pod` is empty on older samples. Owner or admin. |
| GET | `/apps/{app_id}/wiring` | none | The data behind the App health diagram, from cached rows only (no cluster or storage calls). Owner, member or admin; others 404. `{app: {id, name, status, health (healthy\|unhealthy\|suspended\|sleeping\|starting), image, url, replicas, cpu_m_limit, memory_mb_limit (per pod), last_deploy_at, latest_cpu_m, latest_memory_mb (both summed over pods), latest_pods, latest_cpu_m_per_pod, latest_memory_mb_per_pod (per-pod average, comparable with the per-pod limits), series[{ts, cpu_m, memory_mb, pods}] (oldest first, at most `WIRING_SERIES_POINTS`, 30), restarts}, nodes[{id, kind (db\|bucket\|volume\|backups\|domain\|app), label, status, detail{}, link{page (settings\|health\|backups), anchor, app_id}}], edges[{from, to, kind (uses\|backed_up_to\|routes\|references), label}]}`. The app itself is `app:<id>` in `edges` but not in `nodes`. Nodes: `db` and `bucket` (status `ok` or `over_quota`; detail engine, used and cap bytes), `volume`, `backups` (only when the feature is on and there's something to back up; status `disabled`, `pending`, `ok`, `stale` or `failing`), one `domain:<host>` per address (`detail.type` `default`, `platform` or `custom`; status `serving`, `pending_dns` or `failed`; a custom domain also carries the DNS record hosts and CNAME target, never the ownership token), and `app:<id>` for other apps it references. `references` edges are derived from a non-secret env var whose value contains the hostname of another app the caller can see (label = variable name); secret values are never read, and at most 200 hostnames are looked up per request. |
| GET | `/apps/{app_id}/advice` | none | Rule-based advice for one app (read-only; no audit entry, cluster call or LLM): `{findings[{rule, severity (critical|warning|info), title, evidence, action}]}`, critical first. `evidence` always carries the number, unit, window and limit measured. Owner or admin; others get 404. Suspended apps and apps under 1 hour old get `[]`. Admin-only rules (`app.stuck_error`) are left out. `action` is `null` or one of: `{kind:"set_resource", label, field, from, to, unit ("MB"|"m"), restarts_app}` (the owner may raise this limit within the ceiling; after a confirm the client sends `PATCH /apps/{id}` with `{"resources": {<field>: <to>}}`, `field` being `mem_limit_mi`, `cpu_limit_m`, `ephemeral_limit_mi` or `storage_quota_mb`; normal validation, rate limit and audit apply; MiB for memory and scratch disk, MB for the bucket quota), `{kind:"rollback", label, digest, restarts_app}` (after a confirm `POST /apps/{id}/rollback` with `{"digest": <digest>}`), `{kind:"link", label, to}` (`to` is an in-app route: `/apps/{id}/edit`, `/apps/{id}#logs`, `#h-versions` or `#h-backups`). At a ceiling (platform cap, or a quota only an admin can raise) `action` is `null` and the text says what to reduce or delete. Rule ids: `mem.oom`, `mem.near_limit`, `cpu.saturated`, `restart.loop`, `restart.flapping`, `disk.scratch`, `db.near_quota`, `bucket.near_quota`, `volume.near_full`, `addon.unused`, `image.mutable_tag`, `image.rejected`, `health.none`, `health.failing`, `backup.failing`. Thresholds are the `ADVISOR_*` values in `app/config.py`. |
| POST | `/apps/{app_id}/restart` | none | `App`. Owner or admin. 409 if suspended. Re-resolves the image tag first ("pull latest"); a new image that fails the checks is skipped and the old one restarted (`image_update_error` is set). |
| POST | `/apps/{app_id}/check-image` | none | `App`. Owner or admin. Re-resolves the tag now and redeploys if it changed and passes the checks. 502 if the registry can't be reached; 409 if suspended. |
| POST | `/apps/{app_id}/sleep` | none | `App` with `status: "sleeping"` and `sleeping: true`. Owner (project members; platform admins use suspend instead). Scales the app to zero pods; the database, bucket, volume, domains and app slot stay (a sleeping app still counts against the app limit). The change is applied within about 15 seconds; until then `status` already reads `sleeping`. Idempotent (a second call is a no-op and isn't audited again). 409 if suspended; 403 while the project is suspended. Audit `app.sleep`. Scheduled jobs are paused while asleep once scheduled jobs ship (the reconciler reads `app.sleeping`). The app's address answers 503 while asleep. |
| POST | `/apps/{app_id}/wake` | none | `App`, `sleeping: false`, status `pending` then `deploying`/`running`. Owner. Re-checks the project's app limit first: 409 "This project is over its limit of N apps..." if the limit dropped while asleep. 409 if suspended (a suspended app can't be woken; an administrator restores it, and a restored app that was asleep stays asleep). Idempotent on an awake app. Audit `app.wake`. |
| GET | `/apps/{app_id}/deploy-hook` | none | `{enabled, prefix, created_at, last_triggered_at}`. Never the token. Members and admins; others 404. |
| POST | `/apps/{app_id}/deploy-hook` | none | 201 `{enabled, prefix, created_at, last_triggered_at, token, url}`. Creates the hook, or rotates it: the old token stops working at once. `token` (`pp_dh_` + 64 hex) and `url` (`<platform>/hooks/deploy/<token>`) are shown only in this response; only a SHA-256 is stored. Browser session only (an API key gets 403, so a leaked key can't mint a second credential) and project owners only (403 for plain members). The hook records its creator and is revoked automatically when they are removed from the project or stop being an owner (a suspended creator makes it answer 409 until restored). 403 if the app is suspended. Audit `app.deploy_hook_create` / `app.deploy_hook_rotate`. |
| DELETE | `/apps/{app_id}/deploy-hook` | none | 204. Revokes the hook (idempotent). Session only. Audit `app.deploy_hook_revoke`. |
| POST | `/hooks/deploy/{token}` and `/hooks/deploy` | none (the token) | Public; no cookie or key. The token goes in the path, or in `Authorization: Bearer <token>` on `/hooks/deploy` (preferred: keeps it out of URLs). Optional JSON body `{"tag": "v1.2.3"}` or `{"digest": "sha256:<64 hex>"}` (not both, nothing else): the app moves to that tag or digest **of its existing image repository** (the repository can't be changed; anything else is 422). With no body it re-resolves the app's current tag like `check-image`. Runs the normal image checks (public, non-root, size cap) and then the normal rollout, so the health gate and auto-rollback apply. 200 `{result: "updated"\|"unchanged"\|"filled"\|"pinned", image, status}`; 422 when the new image fails the checks or the body is invalid; 502 when the registry is unreachable; 409 with a message when the app, its project or its owner is suspended, or the app is asleep (wake it first; the hook never wakes an app). Every unknown, malformed or revoked token gets the same `404 {"detail":"Not found."}`. Limits (`DEPLOY_HOOK_*` in `app/config.py`): 30 calls per client IP per minute, 10 unknown tokens per client IP per 10 minutes, 12 calls per hook per minute (429 with `Retry-After`). Audit `app.deploy_hook_trigger` (actor `deploy-hook:<prefix>`, never the token). The token is scrubbed from platform logs. |
| GET | `/apps/{app_id}/registry-logins` | none | `[{host, username, saved_at, in_use}]`: the registries this app has a login for. Tokens are never returned. |
| PUT | `/apps/{app_id}/registry-login` | `{username, token}` | The list above. Preview. Saves the login for the registry of the app's current image, after reading the image with it (422 if that fails; the old login stays). At most 30 logins per user and hour (429). `POST /apps`, `PATCH /apps/{id}` and `POST /apps/spec` take the same object as `registry_login`, next to the image it's for. |
| DELETE | `/apps/{app_id}/registry-logins/{host}` | none | 204. 409 while the app's image can't be pulled without it. |
| GET | `/apps/{app_id}/image-history` | none | `[{digest, image_ref, created_at, current}]`: the last 5 image versions that reached `running`, newest first; `current` marks the deployed one. Owner or admin. |
| POST | `/apps/{app_id}/rollback` | `{"digest": "sha256:..."}` | `App` (status `pending`, redeploys that version). Owner or admin. 400 if the digest isn't in the history; 409 if suspended. The version you left isn't auto-updated back to until a newer image appears. A failed rollout of a never-healthy image also rolls back automatically (event `rollback`, audit `app.auto_rollback`). |
| | | | **Change custom domains only via these endpoints (or the UI); the platform reverts hand edits to the routing.** |
| PUT | `/apps/{app_id}/domain` | `{"host": "blog.example.com"}` | `App`. Attaches or replaces a custom domain; generates the ownership token and returns it in `custom_domain`. 422 for an invalid host or one of our own domains; 409 if the host is attached to another app; 403 if suspended; 404 if custom domains are disabled platform-wide. Owner only. |
| POST | `/apps/{app_id}/domain/verify` | none | `App`. Checks the ownership TXT and that the host resolves to the platform LB, or that every A/AAAA answer is a Cloudflare proxy address (orange cloud). On success `custom_domain.status` is `active` and the app requeues (cert issues, host served). On failure: 200 with `custom_domain.error` set, status still `pending`. 400 if no domain is set. |
| DELETE | `/apps/{app_id}/domain` | none | `App`. Detaches the custom domain; if it was live the app requeues to tear down the custom Ingress and cert. The generated subdomain is unaffected. |
| POST | `/apps/spec` | `{spec, secrets}` | Create-or-update from YAML; see below. |

`AppCreate`:

| Field | Type | Default | Constraints |
|---|---|---|---|
| `name` | string | required | 1 to 255 |
| `image` | string | required | 1 to 512 |
| `port` | int | required | 1024 to 65535 (non-root containers can't bind lower ports) |
| `want_db` | bool | `false` | |
| `db_engine` | `"mysql"` or `"pg"` | `"mysql"` | Engine hosting the database when `want_db` is true; can't be changed later. Offer only engines in `features.db_engines`. In a YAML spec: `resources.db_engine`. |
| `want_storage` | bool | `false` | |
| `env` | list of `EnvVar` | `[]` | no duplicate keys |
| `health_check_enabled` | bool | `false` | |
| `health_check_path` | string | `/healthz` | max 255; see the path rules in USER_GUIDE.md |
| `health_check_timeout_seconds` | int or null | `null` | 1 to 90. Probe timeout for both probes (null = readiness 3 s, liveness 5 s). The probe period is raised to at least the timeout. In a YAML spec: `healthCheck.timeoutSeconds`. |
| `auto_update` | bool | `true` | redeploy when the image tag changes (ignored for digest refs) |
| `resources` | `OwnerResources` or null | `null` | Owner-chosen limits, at most the app's ceilings. See below. |

`allow_sensitive_paths` (bool, default `false`, also on `AppUpdate` and `AppOut`): lets paths like `/.env` reach the app; see USER_GUIDE.md "Sensitive paths are blocked".

`AppUpdate`: optional `name, image, port, env, health_check_enabled, health_check_path, health_check_timeout_seconds (null resets), auto_update` (same constraints).
`want_db`, `db_engine` and `want_storage` can't be changed (and `replicas` is admin-only). `env`, when sent, replaces the whole list; send a secret back with
value `********` to keep it.

`EnvVar` (input): `{key, value, is_secret=false}`. `key` matches `^[A-Z_][A-Z0-9_]*$`. A `value` may mix plain text
with up to 16 `${{ ref }}` references (single-pass substitution, values inserted as is without encoding, never
re-scanned; every `${{` must start a valid, available ref, else 422); a value is at most 8 KiB (UTF-8 bytes, as stored, else 422); allowed refs: `db.host, db.port, db.name, db.user, db.password, db.url, db.ca_cert,
db.ca_cert_body, db.ca_file, db.tls, storage.endpoint, storage.region, storage.bucket, storage.access_key, storage.secret_key, app.url, app.host`. `app.host` is `app.url` without the scheme (for example `clever-robin-ab12c.picopaas.xyz`). `app.url` is always available (the app's public URL — an active custom domain or reserved subdomain if set, otherwise `https://<hostname>.<domain>`). `db.ca_file` is `/etc/picopaas/db-ca.pem` (the platform mounts the DB server's CA there) or an empty string when the server has no CA. `db.*` needs
`want_db`, `storage.*` needs `want_storage`.

Image checks on create, update (when `image` is sent) and spec: the registry must serve it, either to everyone or with the app's login (422 "Couldn't find that image, or it's private..."), the USER must be non-root (422; a named user runs as UID 10001), and the summed compressed layers at most the app's image limit (512 MB by default, `limits.image_mb`; an administrator can
raise it per app) (422 "Image is N MB; the limit is 512 MB...").

### Floating tags (`:latest`)

The image is resolved to a manifest digest (linux/amd64 for multi-arch images) on create and update, and the
Deployment runs `repo@sha256:...`; `image_digest` is that digest, `image` keeps the tag you typed. Every
10 minutes the platform re-resolves tags of apps with `auto_update=true` (not suspended, not digest refs). A changed
digest is re-checked (size, non-root); if it passes, the app goes `pending` and rolls out (audit `app.image_updated`). If it
fails, the previous version keeps running and `image_update_error` explains why until a good image is pushed.
`image_checked_at` is the last successful registry check. To pin, use a digest reference (`repo@sha256:...`) or set
`auto_update=false` and deploy changes yourself with `check-image`, `restart` or a PATCH.

### `POST /apps/spec`

Request: `{"spec": "<YAML, max 64KB>", "secrets": {"NAME": "value"}}` (`secrets` optional; each key must be in the
spec's `secrets` list).

Spec fields: `apiVersion: picopaas/v1`, `name`, `image`, `port` (1024 to 65535), `resources{db, db_engine (mysql|pg), storage, volume{sizeGi (1 to 10, default 1), mountPath (default /data)}, cpuM, memoryMi, scratchMi, storageMb (owner resources, see "Owner resources")}`,
`healthCheck{enabled, path, timeoutSeconds (1 to 90)}`, `allowSensitivePaths` (bool), `env{}`, `secrets[]`.

Response: 200 `App` plus `created: bool` (200 for create and update). The app is matched by
`(you, spec.name)` and updated declaratively if it exists: env, secrets and health check become exactly what
the spec says (missing ones are removed; a listed secret not resupplied keeps its value).
Errors: 422 for YAML/spec errors (message lists `field: problem` in plain words, e.g. `port: is required`),
values given for undeclared secrets, missing secret values, trying to remove a database or bucket from an existing
app, trying to change the `resources.db_engine` of an existing app, removing `resources.volume` from an app that has one, an invalid volume request (see `POST /apps`; 409 when out of volume capacity), an owner resource outside its range (`resources: ...` with the allowed range), or an invalid `${{ }}` reference; 403 when the app is suspended or the app limit is reached, 429 with `Retry-After` when an existing app's owner resources changed too often (see "Owner resources"). On create the app
limit is checked first, so at the limit the 403 precedes any image or env error. YAML format: USER_GUIDE.md section 4.

## Projects (`/projects`)

Every account has a **personal project** (created at signup; can't be shared, renamed or deleted). Shared projects let
several people manage the same apps. "Owner" in the app routes means any member of the app's project. Non-members get 404 for
everything about a project (ids can't be probed); a member lacking the owner role gets 403 on owner-only actions.
API keys act as the user and membership is checked on every request (remove someone and their keys lose access at once). Keys
can't manage members (session only: invites, role changes, removal, leave, accept).

`Project`: `id, name, slug, is_personal, role` (the caller's: `owner` | `member`)`, member_count, app_count, app_limit` (admin
override or null)`, app_limit_effective, created_at`. `Member`: `user_id, email, role, added_at`. `Invite`: `id, email, role,
created_at, expires_at`; the create response adds `token` (shown once) and `path` (`/invite/<token>`).

| Method | Path | Body | Response / notes |
|---|---|---|---|
| POST | `/projects` | `{"name"}` (1 to 80) | 201 `Project`, caller is owner. 403 past `MAX_PROJECTS_PER_USER` owned shared projects. 409 "You already have a project named X." when the caller already belongs to a live project with that name (case-insensitive, trimmed; only the caller's projects count). Audit `project.create`. |
| GET | `/projects` | none | The caller's projects, personal first. |
| GET, PATCH | `/projects/{id}` | PATCH `{"name"}` (owner) | `Project`. 409 for a personal project, or for the same duplicate-name rule as create (renaming to its own name is fine). |
| DELETE | `/projects/{id}` | none | 204, owner. 409 while the project has apps or if personal. Audit `project.delete`. |
| GET | `/projects/{id}/members` | none | List of `Member`. |
| PATCH | `/projects/{id}/members/{user_id}` | `{"role": "owner"\|"member"}` | `Member`. 409 if it would leave no owner. Audit `project.role_change`. |
| DELETE | `/projects/{id}/members/{user_id}` | none | 204. Owners remove anyone; a member may remove only themselves. 409 for the last owner. Audit `project.remove`. |
| POST | `/projects/{id}/leave` | none | 204, same as removing yourself. |
| POST | `/projects/{id}/invites` | `{"email"?, "role"? = "member"}` | 201 invite with `token`. Without `email` it's a link any logged-in, approved account can use and `role` must be `member` (422 for `owner`, which needs an `email`). 409 if that email is already a member; 403 past `MAX_PENDING_INVITES_PER_PROJECT`. No email is sent: share the link. Audit `project.invite`. |
| GET | `/projects/{id}/invites` | none | Open (unexpired, unused, unrevoked) invites, no tokens. |
| DELETE | `/projects/{id}/invites/{invite_id}` | none | 204. Audit `project.invite_revoke`. |
| POST | `/invites/{token}/accept` | none | `Project`. Token is single use and expires after 7 days (410 when used, expired or revoked; 404 unknown). Pending and suspended accounts get 403, as does an email-bound invite used by another account; 409 if already a member; 403 if the project has `MAX_PROJECT_MEMBERS`. 429 after `INVITE_ACCEPT_MAX` attempts per user or IP per hour. The token is stored only as a SHA-256 hash. Audit `project.join`. |

Project audit entries carry `project=<id>` in `detail`.

Apps: `POST /apps` and `POST /apps/spec` take an optional project (`project_id` / the spec's `project:` slug; default your personal
project; 404 for non-members). Each project has its own active-app limit: a personal project uses your account limit
(`app_limit_effective`), a shared one uses `PROJECT_DEFAULT_APP_LIMIT` or the admin override, never above `MAX_APPS_PER_USER`. `GET /apps` lists
every app you can manage; `?project_id=` narrows it (404 for non-members). `App` includes `project_id`. `POST /apps/{id}/move` with
`{"project_id"}` needs the owner role in both projects, respects the target's app limit, 409 on a name clash (audit `app.move`).
`POST /apps/spec` also accepts `project` in the body (the CLI's `--project`); if the spec has `project:` too they must agree (422). With neither, it targets your personal project.

## Backups (owner or admin)

Off unless the administrator enabled `BACKUPS_ENABLED` (see ADMIN_GUIDE). Covers the app's database (`db`), blob storage bucket (`bucket`) and
persistent volume (`volume`, only while the admin has set `BACKUP_KEY_SCOPED=1`; otherwise a `volume` kind is 422 "Volume backups need a bucket-scoped backup key; ask the admin." and a default backup simply leaves the volume out).
**One backup is a set**: everything one trigger produced (manual click, scheduled slot, final backup), as one run per kind linked by `set_id`. Use the set endpoints
(`backups[]`, `sets/{set_id}/download`, `DELETE sets/{set_id}`); the per-run endpoints keep working for single parts. Scheduled backups are opt-in (`enabled` starts false unless the operator sets `BACKUP_DEFAULT_ENABLED=1`); a manual `POST` works either way. Owners restore `db` and `bucket` runs via `.../restore` below; the admin route restores into any app.

| Method | Path | Body | Returns |
|---|---|---|---|
| GET | `/apps/{app_id}/backups` | none | `{feature_enabled, configured, enabled (always false while `admin_disabled`), admin_disabled, admin_disabled_reason, admin_disabled_message, max_held, held, manual_per_hour, export_per_hour, storage_full, cap_override, schedule, state, kinds[{kind, last_backup_at, last_status, last_error, last_bytes, repo_bytes}], last_backup_at, last_success_at, last_status, last_error, next_backup_at, repo_bytes (this app's backup storage in use), cap_bytes (its effective ceiling: the admin's per-app override, else `backup_max_bytes_per_app`), backups[], volume_backups{has_volume, available, note}, runs[]}`. `backups[]` holds the app's 30 newest backups, each `{id, trigger (scheduled, manual, final), created_at, finished_at (null while a part is queued or running), status, size_bytes, parts[{run_id, kind (db, bucket, volume), status, bytes_added, error, snapshot_expired_at}], export}`. `status` is `running` (any part queued or running), `succeeded` (all parts), `partial` (some failed: see each part's `error`), `failed` (all), or `deleting`; deleted backups aren't listed. `size_bytes` is the new data the succeeded parts stored (restic deduplicates; later backups add little). `export` is the set's latest live package download `{id, status (queued, running, ready), available_until}` or null; `failed_export` `{id, error, at}` is the latest download that failed in the last hour (only when `export` is null). `volume_backups.note` explains why a volume is left out. `runs[]` is the same parts flat (each also has `set_id`). `state` is `disabled` (scheduled backups off), `pending`, `ok`, `stale` or `failing`. A run is `{id, kind, trigger (scheduled, manual, final, restore), status (queued, running, succeeded, failed), created_at, started_at, finished_at, bytes_added, repo_bytes, snapshot_id, snapshot_expired_at (set once retention removed the snapshot: listed, not restorable; admin restore also answers 409), error, source_run_id, export}`, newest first (30). `export` is the run's latest live download `{id, status (queued, running, ready), available_until (once ready)}` or null; `failed_export` as on a backup. Works with `feature_enabled: false` when backups are off. Read-scope keys may call it. |
| POST | `/apps/{app_id}/backups` | `{kinds?: ["db"\|"bucket"\|"volume"]}` (default: everything the app has and can back up) | 202, a list of queued runs (one set; each run has `set_id`). 422 backups off, or nothing to back up; 503 enabled but not configured; 403 a platform admin disabled backups for the app ("Backups for this app were disabled by a platform admin. Existing backups are kept."); 409 a run is already queued or running, or this app's backup storage is full ("Backup storage for this app is full (X of Y)."; the oldest backup is rolled off, try again shortly); 429 (with `Retry-After`) past `backup_manual_per_hour` manual backups per app per hour ("You can start N backups per hour for this app.") or past 5x that across the account's apps. Audit `backup.create` (`trigger=manual set=<id> kinds=...`). Not for read-scope keys (403). |
| POST | `/apps/{app_id}/backups/sets/{set_id}/download` | none | Prepare the whole backup as one `.tar.gz` package: `MANIFEST.json` (`{format, app, set_id, created_at, engine, picopaas_version, parts[{kind, file, snapshot, bytes, sha256}]}`) plus `database.sql.gz` or `database.pgdump`, `blob-storage.tar.gz`, `volume.tar.gz` (volume files under `volume/`) for the parts that succeeded. 202 in the export shape below with `set_id` set, `run_id` 0 and `kind: "package"`; poll `GET .../exports/{export_id}` like a single-run download (fresh 10-minute presigned URL per call, file kept one hour). Counts as one of the 3 downloads per app per hour. Asking again while a package is live returns it. 404 unknown, deleted or another app's set; 409 a part is still running, the set is being deleted or another download is being prepared; 410 repository purged; 422 no part succeeded; 429 limit; 503 not configured. A volume over `BACKUP_VOLUME_EXPORT_MAX_BYTES` (1 GiB) fails the Job with "the volume backup is too big to download as one file". Audit `backup.download` (`set=<id> kinds=... export=<id>`). Not for read-scope keys. |
| POST | `/apps/{app_id}/backups/{run_id}/restore` | `{confirm: string}` (the app's exact name; no other fields) | Owner restore: puts a succeeded `db` or `bucket` run back into the same app, replacing the database's tables or the bucket's contents. Any project member or admin; 404 for anyone else or an unknown run. 202 with the queued restore as a `BackupRunOut` (`kind`, `trigger: "restore"`, `status: "queued"`, `source_run_id`, `set_id`, ...) plus `safety_run_id`: a one-part manual backup of the same kind runs first and the restore starts only when it succeeds (otherwise it fails with "nothing was restored"). The safety backup counts toward `manual_per_hour`. At most `OWNER_RESTORES_PER_DAY` (3) per app in a rolling 24 h (429 with `Retry-After`; "You can restore 3 times per day for this app. Try again in N minutes."). Errors: 422 wrong `confirm` ("Type the app's name exactly to confirm the restore."), run not succeeded, kind not `db`/`bucket`, nothing to restore into, backups off; 403 app or project suspended (also if suspended after queueing) or backups admin-disabled; 409 a backup or restore already queued or running, app being deleted, backup storage full, or the snapshot removed by retention (`snapshot_expired_at` set; "This backup's snapshot has been removed by retention; pick a newer one."; no slot used, no safety backup); 410 repository purged; 503 not configured. A restore that fails with "snapshot not found" doesn't count toward the daily limit and marks its source run expired. Poll `GET /apps/{id}/backups` (`runs[]`, trigger `restore`; the safety backup is a normal manual run). Audit `backup.restore_requested`, then `backup.restore_succeeded` / `backup.restore_failed`; the app gets a `restore` event. Volumes aren't restorable here. |
| DELETE | `/apps/{app_id}/backups/sets/{set_id}` | none | Delete the whole backup: each succeeded part's snapshot is forgotten and pruned (failed parts disappear). 202 `{set_id, status: "deleting"\|"deleted", delete_run_ids[]}`. The set shows `status: "deleting"` until the last Job ends, then disappears; if a part couldn't be deleted the set returns with the remaining parts and the app gets a `backup_failed` event. 404 unknown/deleted; 409 a part is queued or running, a download of it is being prepared, or another backup/restore/download/delete of the same kind is active; 410 repository purged; 403 read-scope key. A ready package of the set is removed with it. Audit `backup.delete` (`set=<id> runs=... kinds=...`), `backup.export_deleted`, then per part `backup.deleted` / `backup.delete_failed` (system, with `set=<id>`). |
| PATCH | `/apps/{app_id}/backups` | `{enabled?: bool, schedule?: "daily"\|"weekly"\|"off"}` | The same payload as GET. Audit `backup.config_changed`. 422 if backups are off or the app has no database or volume. 403 when a platform admin locked backups (turning them on, or a daily/weekly schedule); turning them off is always allowed. |
| POST | `/apps/{app_id}/backups/{run_id}/download` | none | 202 `{export_id, run_id, kind, status, filename, size_bytes, url, url_expires_in, available_until, error, created_at}`. `run_id` must be a succeeded `db`, `bucket` or `volume` run of this app (`.sql.gz` / `.pgdump` / `.tar.gz`). `status` is `queued`, `running`, `ready`, `failed` or `expired`; `url` is only set on `ready`. Asking again for a snapshot with a live export returns it. 404 unknown run; 409 another download is being prepared for this app; 410 repository purged; 422 backups off or the run isn't downloadable; 429 (with `Retry-After`) past `backup_export_max_per_hour` downloads in an hour ("You can prepare N backup downloads per hour for this app"; FAILED downloads don't count); 503 not configured. A failed export's `error` says why (including an out-of-date backup image). Audit `backup.download` (then `backup.export_succeeded` / `backup.export_failed`, actor system). Not for read-scope keys. |
| GET | `/apps/{app_id}/backups/exports` | none | List of the app's downloads that haven't expired (queued, running, ready, and failed ones from the last hour), newest first, in the download shape above with `url` always null. Call `GET .../exports/{export_id}` for a fresh 10-minute link, repeatable until `available_until` (one hour after the file was prepared). Scheduled and manual runs download alike. Read-scope keys may call it. Another user's app is 404. |
| GET | `/apps/{app_id}/backups/exports/{export_id}` | none | The same object. When `status` is `ready`, `url` is a fresh presigned GET valid `url_expires_in` (600) seconds and `filename` is the suggested name (`<app>-<kind>-backup<run>.sql.gz` / `.pgdump` / `.tar.gz`). The file is deleted at `available_until` (one hour after preparation); then `expired`. Read-scope keys may call it. |
| DELETE | `/apps/{app_id}/backups/{run_id}` | none | Delete one backup (its restic snapshot, then prune). 202 `{run_id, status: "deleting", delete_run_id}`. Only a succeeded `db`, `bucket` or `volume` backup (trigger `manual`, `scheduled` or `final`) that has a snapshot: 404 for an unknown run, another app's run or one already deleted, 422 for anything else (failed, queued, running, restore, export), 403 for a read-scope key. 409 while a backup, restore (into this app, or from this repo into another), download or delete is queued or running for that repo and kind, or a download of this run is still being prepared. A finished download of the run is removed with it (the link stops working; the export shows `expired`). While the Job runs the run shows `status: "deleting"` in `GET /apps/{app_id}/backups`; on success it leaves `runs[]` (kept internally as `deleted`), on failure it returns to `succeeded` and the app gets a `backup_failed` event. Audit `backup.delete` (you), then `backup.deleted` / `backup.delete_failed` (system). |

`PUT /admin/apps/{app_id}/backups` (admin, full-scope key): body (send only what changes) `{admin_disabled?: bool, reason?: string (required, max 255, when disabling; shown to the owner), max_bytes?: int|null (per-app storage ceiling, at least 1 MiB and not above `backup_max_bytes_total`; null clears it)}`. While disabled no scheduled or manual backup runs, the owner can't turn backups on, and existing backups are kept (still downloadable and deletable). Returns the same payload as `GET /apps/{id}/backups`. `GET /admin/apps/{app_id}/backups` returns that payload without changing anything. Audit `backup.admin_disabled` / `backup.admin_enabled` / `backup.ceiling_set`. Owner toggles are audited as `backup.config_changed`.

Retention (system audit rows): after each tick an app holding more than `backup_max_held_per_app` backups, or at its storage ceiling, has backups rolled off (`backup.rolled_off`) via the owner-delete machinery: failed and partial first (oldest first), then the oldest successful; the newest successful backup is never rolled off. A scheduled backup that can't start because the app or platform is at its ceiling is recorded as failed with the reason.

`GET /admin/security-alerts?status=open|all` (admin, browser session only; default `open`, newest first, at most 200): `[{id, kind, severity: high|medium|low, subject_type: user|api_key|project|null, subject_id, message, evidence{}, first_seen, last_seen, count, acknowledged_at, acknowledged_by}]`. `GET /admin/security-alerts/summary` (same auth): `{open}`. `POST /admin/security-alerts/{id}/acknowledge` (admin, browser session only): returns the alert; idempotent; 404 unknown; audited. `GET /admin/health` also carries `security_alerts_open`.

`GET /admin/abuse/summary` (admin, browser session only): `{open, by_kind{kind:{high,medium,low,total}}, by_severity, apps_flagged_24h, apps_flagged_7d}` for the app abuse kinds (`image_denylist`, `cpu_pinned`, `proxy_traffic`, `high_throughput`, `outbound_host_scan`, `outbound_port_scan`, `outbound_brute_force`, `outbound_blocked_ports`). `GET /admin/abuse/apps?status=open|all` (same auth; default `open`): one row per flagged app `{app_id, name, hostname, image, owner_id, owner_email, owner_status, project_id, project, status, open_kinds[{kind,severity}], max_severity, open_alerts, first_seen, last_seen, alerts[<=10]}`, at most 200, newest first. `GET /admin/abuse/apps/{app_id}`: the same identity fields plus `denylist_match`, `suspended_via`, `suspended_reason`, `owner_is_admin`, `alerts` (open and acknowledged, newest first, at most 50), `cpu_limit_m`, `cpu[{ts,cpu_m,pods,limit_m}]` (last 3 h), `traffic_sampling_enabled`, `traffic[{ts,rx_bytes,tx_bytes}]` (per-interval deltas, last 24 h; empty when sampling is off); 404 unknown. `POST /admin/abuse/apps/{app_id}/acknowledge-all` (admin, browser session only): `{acknowledged}`; audited `abuse.acknowledge_all`. Suspend and unsuspend use the existing `/admin/apps/{id}/...` and `/admin/users/{id}/...` routes. `/admin/abuse/apps` and `/admin/abuse/apps/{id}` responses include `deleted` (bool); the detail for a deleted app is read-only with empty `cpu`/`traffic`.

`GET /admin/backups` (admin): `{enabled, configured, cap_per_app_bytes, cap_total_bytes, total_repo_bytes, warning, counts{ok, pending, stale, failing, disabled}, apps[], retained[]}`; `retained` lists deleted apps whose repositories are still within their 14 days. `GET /admin/health` also carries a compact `backups` block.

`GET /admin/apps/{app_id}/backup-sets`, `POST /admin/apps/{app_id}/backup-sets/{set_id}/download` and `GET /admin/apps/{app_id}/backup-exports/{export_id}` (admin, **browser session only**: 403 with any API key): download any app's whole backup, including a retained deleted app's (invisible to its owner). The list returns `{app_id, app_name, owner_email, deleted, purge_after, purged, backups[]}` (backups in the same shape as `GET /apps/{id}/backups`); the POST returns 202 and the poll returns the same `BackupExportOut` as the owner path, with a 10-minute presigned `url` once `ready`. Same limits as the owner path (3 new downloads per app per hour, one active; 409/410/422/429/503 as there). 404 unknown app/set/export. Audit `backup.download` (detail ends `admin`, plus `deleted_app`) and `backup.download_link` per link handed out (detail ends `admin`; never the URL).

`POST /admin/backups/{run_id}/restore` (admin, full-scope key): body `{target_app_id: int, overwrite_source?: bool}`. Restores a succeeded `db` or `bucket` run into the target app's database or bucket, replacing its contents; 202 with the queued run (`trigger: "restore"`, `source_run_id`), which belongs to the target app and shows in `GET /apps/{target}/backups`. 403 for non-admins and read-scope keys; 404 unknown run or target; 409 target is the source app (unless `overwrite_source` is true and that app is suspended) or the target has a backup/restore active; 410 the repository was purged; 422 backups off, the run didn't succeed, kind not restorable (`volume`), or the target lacks a database/bucket (or its bucket is over quota); 503 not configured. Audit `backup.restore`, then `backup.restore_succeeded` or `backup.restore_failed`.

## Background jobs

The platform reconciles apps, polls database and blob storage usage and re-checks image tags on its own schedule; no API endpoint triggers them.

## Admin (`/admin`, admin)

Every `/admin` route needs a `platform_admin` (401 logged out, 403 otherwise); unknown body fields are 422.
Admins can also operate on any app through the `/apps/{app_id}/...` routes marked "owner or admin".

### Users

`AdminUser`: `id, email, role, app_limit, app_limit_effective, app_count, status, created_at, terms_accepted_at`.

| Method | Path | Body | Response / notes |
|---|---|---|---|
| GET | `/admin/users` | none | List of `AdminUser` (not deleted), by id. |
| PATCH | `/admin/users/{user_id}` | `{"app_limit": int >= 0}` | `AdminUser`. 422 above the target's ceiling (`max_apps_per_admin` if the target is a platform admin, else `max_apps_per_user`). An admin's effective limit is at least `admin_default_app_limit`. |
| POST | `/admin/users/{user_id}/approve` | none | `AdminUser`. Works on a `pending` or `rejected` user (rejected: restores their personal project or creates a fresh one; keys revoked by the rejection stay revoked; audit `user.approve`, detail `from=rejected`). 409 for any other status. |
| POST | `/admin/users/{user_id}/reject` | none | 204. Only for a `pending` user (409 otherwise; platform administrators are refused). Sets status `rejected`, revokes their API keys, audit `user.reject`. The user can no longer log in (see `/auth/login`) and the email stays taken (no re-request); an admin can still list, `Approve` (unlock) or `DELETE` them. Suspend on a rejected user is 409. |
| POST | `/admin/users/{user_id}/suspend` | `{"reason": str, 1..SUSPEND_REASON_MAX, required}` | `AdminUser` (with `suspended_reason`, `suspended_at`). Suspends the personal project and its apps (unless the project is already suspended on its own) and stops the Kaisen runs they started. 400 for the main administrator. Audited with the reason. Web login or a full-scope admin key (see "Kill switch"). |
| POST | `/admin/users/{user_id}/unsuspend` | none | `AdminUser`. 409 unless suspended; restores only what the user suspension did (a personal project or app suspended on its own stays suspended). |
| POST | `/admin/users/{user_id}/reset-password` | none | `{temporary_password}`, shown once; sets `must_change_password` and ends the user's sessions (an administrator's own session goes on when they reset themselves). |
| POST | `/admin/users/{user_id}/promote` | none | `AdminUser` with `role: platform_admin`. 409 unless the user is `active`, or if they're already an administrator. Audited as `user.promote`. |
| POST | `/admin/users/{user_id}/demote` | none | `AdminUser` with `role: user`. 409 if they aren't an administrator, or if it would leave zero active administrators. Demoting yourself works only when another active administrator exists. Audited as `user.demote`. |
| DELETE | `/admin/users/{user_id}` | none | 204. Revokes their API keys and deletes their apps. 400 for any administrator (demote first); 409 for the last active administrator. |

All user routes return 404 for an unknown or deleted user. Each action is audited.
Suspending or deleting a user affects only their personal-project apps; apps in shared projects keep running (Kaisen runs the user started still stop). Deleting a user
is 409 while they're the only owner of a shared project that still has apps; an empty project they solely own is deleted.

`AdminProject`: `id, name, slug, is_personal, app_count, member_count, owner_emails, app_limit, app_limit_effective, status` (`active`|`suspended`), `suspended_reason, suspended_at, suspended_by_email`.
`GET /admin/projects` lists shared projects; `PATCH /admin/projects/{id}` `{"app_limit": int >= 0 | null}` sets the limit (422 above `max_apps_per_user`, null = default; 409 for personal projects, which follow the user's limit). Audit `project.update`.

| Method | Path | Body | Response / notes |
|---|---|---|---|
| POST | `/admin/projects/{project_id}/suspend` | `{"reason": str, 1..SUSPEND_REASON_MAX, required}` | `AdminProject`. Suspends every live app in it (`suspended_via: project`; apps already suspended keep their reason). 409 if already suspended (a personal project suspended only via its owner is taken over). 404 unknown. Audit `project.suspend`. |
| POST | `/admin/projects/{project_id}/unsuspend` | none | `AdminProject`. Restores (to `pending`) only the apps with `suspended_via: project`. 409 if not suspended, or if it's suspended because of its owner's account (unsuspend the user). Audit `project.unsuspend`. |
| GET | `/admin/suspensions` | none | List of `{type: user|project|app|api_key, id, name, owner_email, project_id, project_name, reason, suspended_at, suspended_by_id, suspended_by_email, app_count, via, cause_type, cause_id, is_personal}`, newest first. `via` is user|project|admin for apps; `cause_type`/`cause_id` (user|project, id) let the UI nest an app under what suspended it. A disabled key is a row with `type: api_key`: `id` is the key id, `name` its prefix, `owner_email`, `user_id`, `key_name`, `key_scope`, `reason`, `suspended_at` (when disabled), `suspended_by_*`, `via` (`admin`, or `user` when suspend-all disabled it). |

While a project is suspended, member routes allow GET and return 403 for everything else; the message includes the reason for project owners only. Backup downloads stay open. `ProjectOut` (`GET /projects`, `/projects/{id}`) carries `status`, `suspended_at` and, for owners only, `suspended_reason`.
`AdminAppOut` carries `suspended_via`, `suspended_reason`, `suspended_at`.


### Kill switch

Stop actions work with a web login **or a full-scope platform-admin API key**; restore actions are web login only (403 "This admin action needs a web login, not an API key." with any key), so a stolen admin key can halt things but never undo an admin's hold. Read-scope keys get 403 on every one of these. With an API key you can't target yourself, another platform admin, their keys or their personal project (403 "Stopping an administrator needs a web login, not an API key."); nobody can suspend or disable themselves (403). Every stop needs a `reason` (1..`SUSPEND_REASON_MAX`; optional only on `POST /admin/apps/{app_id}/suspend`, as before) and is audited with `via=session|api_key`. Keys and logins stop at the next request; apps stop when the reconciler next runs (up to 15 s).

| Method | Path | Body | Response |
|---|---|---|---|
| POST | `/admin/users/{user_id}/api-keys/{key_id}/disable` | `{"reason": str}` | `ApiKey` row (adds `disabled_at`, `disabled_reason`). The key then gets 401 "This API key was disabled by a platform admin." on every route. 409 if revoked or already disabled; 404 unknown. Audit `apikey.disable`. Stop action. |
| POST | `/admin/users/{user_id}/api-keys/{key_id}/enable` | none | `ApiKey` row. 409 unless disabled. Audit `apikey.enable`. Restore action (web only). |
| POST | `/admin/users/{user_id}/suspend-all?dry_run=false` | `{"reason": str}` | `{dry_run, user_id, email, projects[{id, name, is_personal, app_count, member_count, already_suspended}], apps[{id, name, project_id}], keys[{id, prefix, name, scope}], projects_suspended, apps_stopped, keys_disabled, kaisen_runs_signalled, skipped_projects[...]}`. Suspends the user, every project where they're an owner (shared ones too; co-members are stopped) and disables their active keys. With an admin API key, projects a platform admin owns or co-owns are skipped and listed in `skipped_projects`; 429 once the key is past `admin_key_stop_actions_per_hour` (0 = key stops off). With `dry_run=true` nothing changes and the response lists what would stop. Projects, apps and keys already suspended or disabled on their own are left alone. Audit `user.suspend_all`. Stop action. |
| POST | `/admin/users/{user_id}/restore-all` | none | `{user_id, email, projects_restored, apps_restored, keys_enabled}`. Unsuspends the user (if suspended), the shared projects suspend-all suspended and the keys it disabled; anything suspended or disabled separately stays. 409 when there's nothing to restore. Audit `user.restore_all`. Restore action (web only). |

`GET /api/keys` and `GET /admin/users/{user_id}/api-keys` rows carry `disabled_at` and `disabled_reason` (null when enabled).

### Apps

| Method | Path | Body | Response / notes |
|---|---|---|---|
| GET | `/admin/apps` | none | List of `AdminAppOut` for every live app. |
| POST | `/admin/apps/{app_id}/suspend` | optional `{"reason"}` | `AdminAppOut` (`suspended_via: admin`). |
| POST | `/admin/apps/{app_id}/unsuspend` | none | `AdminAppOut`; status goes to `pending`. 409 unless suspended. |
| DELETE | `/admin/apps/{app_id}` | none | 204. Works on suspended apps too. |
| PUT | `/admin/apps/{app_id}/platform-host` | `{"subdomain": "blog"}` | `App`. Adds a fixed `blog.<domain>` host (1 to 63 chars, normalised; 422 if invalid or reserved; 409 if another app uses it as a platform host or generated address). The app requeues. |
| DELETE | `/admin/apps/{app_id}/platform-host` | none | `App`. Removes the fixed host. |
| PUT | `/admin/apps/{app_id}/replicas` | `{"replicas": 1..3}` | `App`. The ceiling is `MAX_REPLICAS` (3). Rolls the pods; a suspended app picks it up on unsuspend. |
| PATCH | `/admin/apps/{app_id}/resources` | see below | `AdminAppOut`. |

All return 404 for an unknown or deleted app.

#### Owner resources (`resources`)

`resources` on `POST /apps` and `PATCH /apps/{id}` (and `cpuM`, `memoryMi`, `scratchMi`, `storageMb` in a spec) lets the owner choose limits below the ceiling: `{cpu_limit_m?, mem_limit_mi?, ephemeral_limit_mi?, storage_quota_mb?}`, strict integers, unknown fields 422. The ceiling is the platform default, or the administrator's per-app value (below); the floors are `OWNER_CPU_MIN_M`, `OWNER_MEM_MIN_MI`, `OWNER_EPHEMERAL_MIN_MI` and `OWNER_STORAGE_MIN_MB` in `app/config.py`, raised for memory and scratch to `OWNER_VOLUME_MEM_MIN_MI` / `OWNER_VOLUME_EPHEMERAL_MIN_MI` when the app has a volume, and never above the ceiling. On `PATCH`, an omitted field is unchanged and `null` goes back to the full ceiling; a value equal to the ceiling is stored as "follow the ceiling". The smaller of the owner's value and the ceiling runs.

- **422** with one entry per field in the standard validation shape (`loc: ["body", "resources", <field>]`, `msg` naming the allowed range). `storage_quota_mb` is refused on an app without a bucket, or below what the bucket holds (the message gives the minimum).
- **Effects.** A change to CPU, memory or scratch rolls the pods (status `pending`). A storage change re-checks the bucket quota at once. Admin changes to ceilings are unaffected by owner choices.
- **429** with `Retry-After` (600 seconds) after `OWNER_RESOURCE_CHANGES_PER_HOUR` (12) owner changes that altered a stored value on one app within an hour. Repeating current values and admin changes don't count. Applies to `PATCH /apps/{id}` and to re-applying a spec; the check runs after validation, before saving.
- **Spec.** `cpuM`, `memoryMi`, `scratchMi`, `storageMb` map to the four fields. On re-apply, omitted leaves the stored value (so Kaisen redeploys keep an owner's choice); `null` resets.
- **Audit.** `app.resources` with `old -> new` owner values (`cpu_limit_m=...,mem_limit_mi=...`).

`AppOut.resources` carries, besides the effective flat fields:

- `controls`: per field (`cpu_limit_m`, `mem_limit_mi`, `ephemeral_limit_mi`, `storage_quota_mb`; the last is `null` for an app without a bucket) a `ResourceControl` `{value, owner, min, max}`: `value` runs now (`min(owner, max)`), `owner` is the owner's own choice or `null` (full ceiling), `min` is the lowest allowed, `max` the ceiling. Draw a slider from `min` to `max`.
- `admin_values`: the raw administrator override of every overridable field (`null` = platform default), as stored. Prefill an admin dialog from this, not the effective flat fields, or an owner's lower choice would be saved as an administrator override. `exceeds_platform_caps` and `overridden` describe administrator changes only.

#### Per-app limit overrides

`PATCH /admin/apps/{app_id}/resources` takes any of these (omit = unchanged, `null` = platform default; unknown fields 422):

| Field | Range | Default |
|---|---|---|
| `cpu_request_m`, `cpu_limit_m` | 10 to 1000 | 64 / 200 |
| `mem_request_mi`, `mem_limit_mi` | 32 to 2048 | 128 / 384 |
| `ephemeral_limit_mi` (scratch disk) | 64 to 2048 | 250 |
| `db_max_connections` | 1 to 25 | 10 (MySQL), 5 (PostgreSQL) |
| `db_quota_mb` | 1 to 1024 | 50 |
| `storage_quota_mb` | 1 to 51200 | 100 |
| `image_size_mb` | 1 to 2048 | 512 |
| `egress_mbit` (outbound bandwidth, Mbit/s) | 1 to 160 | 20 |
| `volume_size_gi` (persistent volume, GiB) | 1 to 10 (`OVERRIDE_VOLUME_MAX_GI`), **grow-only**, app must already have a volume | 1 (user ceiling `VOLUME_MAX_GI`) |

422 if a request exceeds its limit (CPU or memory). Response (`AdminAppOut`): `id, name, hostname, status, owner_id,
owner_email, image, created_at, replicas, volume (`{size_gi, mount_path, phase}` or null), want_db, want_storage, db_engine (null without a database), platform_host,
custom_domain (the host string or null), exceeds_platform_caps, restarts_app, resources`. `resources` holds the
effective value of every field above plus `overridden`, `exceeds_platform_caps` and `defaults` (the platform default of
each field for this app's engine). `exceeds_platform_caps` and `restarts_app` are set only on the PATCH response.
Administrator values are ceilings for the owner's sliders (see "Owner resources"): the smaller applies, so lowering a ceiling under an owner's choice wins and raising it leaves the choice alone. In `resources`, the flat fields are effective values; `controls` / `admin_values` are as described there. `volume_size_gi` isn't nullable (a volume can't be reset or shrunk: 422) and growing it re-applies the claim without rolling pods (`restarts_app` false). `restarts_app` is true when the change alters the pod spec (CPU, memory, scratch disk, outbound bandwidth) so pods roll. Changing a quota
re-checks usage immediately (a raised quota restores a read-only database or bucket right away).
`AppOut.quota.*.limit_bytes` and `/apps/{id}/database|storage/usage` reflect the app's effective quotas.

### Recovery CLI

Not an HTTP API. Break-glass commands in the API pod (`kubectl exec -it deploy/<api> -- python -m app.manage ...`):
`grant-admin <email>` (promote an existing user and activate them), `list-admins`, `reset-password <email>` (prints a
temporary password once and sets `must_change_password`). They use the app's `DATABASE_URL` and audit as actor `manage-cli`.

### Root management key

`POST /root/admin-reset` with `Authorization: Bearer $ROOT_MANAGEMENT_KEY`, body `{email?}`. Off by
default: with no `ROOT_MANAGEMENT_KEY` env var (at least 32 characters, else the platform refuses to start) the route
is 404. It sets a random temporary password on one **active platform administrator** and returns
`{email, temporary_password}` once (`Cache-Control: no-store`), sets `must_change_password` and clears the failed-login
lockout for that email. `email` may be omitted when there's exactly one active administrator; with several, 409 lists their emails. 404 for an email that isn't an active administrator; 409 when there's none (use the recovery CLI). It
can't create, promote or unsuspend an account, and it leaves sessions and API keys alone. A wrong or missing key is 401
(audit `root.auth_failed`); after `ROOT_KEY_MAX_FAILS` (20) wrong keys per client IP in 15 minutes, wrong keys get 429
while the right key still works. Audit `user.reset_password` with actor `root-management-key` and `via=root-key`. A
session cookie or a `pp_sk_` API key is never accepted here.

### Audit log

`GET /admin/audit?limit=100` (1 to 1000, newest first): `[{id, at, actor_email, action, target_type, target_id, detail}]`.

`GET /admin/audit/export?format=csv|json` (default `csv`): up to 50,000 rows, newest first, same fields as above, as an attachment named `picopaas-audit-YYYYMMDD.csv|json`. CSV cells starting with `=`, `+`, `-`, `@`, tab or CR get a leading `'` (spreadsheet formula injection). The response is streamed (JSON is one array). Each download is audited as `audit.export` before streaming starts (`rows=` is the count to be sent, capped at 50,000). Rows older than `AUDIT_RETENTION_DAYS` (default 90; 0 = keep forever) are deleted daily by the leader, which writes one `audit.purge` row (actor `system`, detail `cutoff=<iso> rows=<n>`). Admin only.

### Database servers

`DbServer`: `id, name, host, port, status (active|draining|full), engine (mysql|pg), max_databases, used, pct, warn`
(`warn` is true at 80% or more).

| Method | Path | Body | Response / notes |
|---|---|---|---|
| GET | `/admin/db-servers` | none | List of `DbServer`. |
| POST | `/admin/db-servers` | `{name, host, port=3306, engine="mysql"\|"pg", admin_user, admin_password, max_databases, ca_cert?}` | 201 `DbServer` (status `active`). The port default is 3306 for either engine, so send 5432 for `pg`. `ca_cert` must be PEM (422). 409 if the name exists. The admin password is stored encrypted and never returned. Before saving, the platform connects as `admin_user` (TLS, `ca_cert` as in provisioning, 5 s timeout) and runs `SELECT 1`; on failure 422 with a classified detail (`Couldn't connect to host:port as user: authentication failed` / `connection timed out` / `connection refused` / `TLS handshake failed` / `host name could not be resolved`) and nothing is saved. |
| PATCH | `/admin/db-servers/{server_id}` | any of `{status, max_databases, ca_cert, admin_password}` (`ca_cert: ""` clears it; `admin_password` is write-only, min 1 char) | `DbServer`. 404 if unknown. `engine` can't be changed. Changing `admin_password` or `ca_cert` runs the same connection check as create (422 on failure, nothing saved, old password kept); the new password is stored encrypted, never returned, and the audit row says `admin_password=changed` without the value. Cached health metrics for the server are dropped. |
| DELETE | `/admin/db-servers/{server_id}` | | 204. 404 if unknown. 409 while any app database (including one of a deleted app not yet torn down) is on the server. Audited as `db_server.delete`. With no `pg` server attached, creating a PostgreSQL database (`POST /apps`, `POST /apps/spec`, Kaisen deploys) fails with 422 "PostgreSQL is not available. Contact your platform administrator."; MySQL is unchanged. A `pg` server that exists but is full or draining still accepts the request (the app then waits with `db_capacity`). `GET /auth/me` `features.db_engines` leaves out `pg` when no server has room, and `GET /templates` marks templates that need PostgreSQL `available: false` when no `pg` server exists. |

### Health

`GET /admin/health`: the platform dashboard payload. `generated_at, warming, metrics_available, errors[], cluster{node_count,
max_nodes, pods_total}, nodes[], apps[] (per app: status, pods, restarts, CPU and memory used, per-pod limits,
replicas, aggregate capacity, pod_usage[]), platform[] (pods in the platform namespaces), db_servers[] (`DbServer`
plus live metrics), users{total, active, pending, suspended, admins} (all non-deleted accounts, admins included; `admins` is a subset), pending_users[], workloads{apps_total, by_status, with_db,
with_storage, by_db_engine{mysql, postgres}}, statistics{apps_ever_deployed, kaisen_apps_ever_built, kaisen_runs_ever}`. `statistics` are lifetime counters that never go down: `apps_ever_deployed` is every app ever created (deleted ones and Kaisen previews included); `kaisen_apps_ever_built` counts Kaisen builds (deleted included) with at least one run finished `done`; `kaisen_runs_ever` is every Kaisen run started, whatever its outcome. The cluster snapshot is cached about 15 seconds; `warming` is true until the first one lands.

### Health: backups and logs

| Method | Path | Returns |
|---|---|---|
| GET | `/admin/health/backups?days=7` | `{enabled, configured, days, storage{used_bytes, cap_bytes, used_pct, apps_with_backups, over_cap, top_apps[{app_id, name, owner_email, deleted, purge_after (ISO, deleted apps only, else null), repo_bytes, db_bytes, volume_bytes, bucket_bytes, cap_bytes, full, admin_disabled}], warning, note}, failures[{run_id, app_id, app_name, app_deleted, owner_email, kind (db/bucket/volume), trigger, status, error, at, still_failing}], stuck[{... same fields, age_seconds}], sweeper{last_run_at, cleaned{counts by type}, errors[], orphan_repos[app ids]}}`. `sweeper` is the last orphan-sweep result (`last_run_at` null until the first sweep). `days` 1 to 30. Failures skip deleted apps; purged or empty deleted apps are omitted from `top_apps`. Sizes are the repository sizes recorded by each app's last backup (deduplicated; excluding download exports and bucket overhead). `still_failing` is false once a newer backup of that app and kind succeeded. |
| POST | `/admin/health/backups/platform-db/run` | Queue a backup of the platform's own database now (browser session; 202 `{run_id, status}`; 409 when not active or one is running). The same response of `GET /admin/health/backups` has `platform_db{enabled, active, interval_hours, keep{daily, weekly, monthly}, last_success_at, repo_bytes, stale, download_per_hour, failed_download, runs[{id, trigger, status, error, created_at, finished_at, bytes_added, repo_bytes, snapshot_id, downloadable, export}]}` (newest 10 backups; download rows aren't backups and never appear in `runs`, `last_success_at` or scheduling). `download_per_hour` is the current limit (setting `backup_export_max_per_hour`). `downloadable` is true for a succeeded run with a snapshot while backups and the export prefix are configured. `export` is `null` or the live download of that snapshot, `{id, status (queued|running|ready|failed|expired), available_until (ISO, only while ready)}`. `failed_download` is `null` or `{id, snapshot_id, error, failed_at}` for the newest failed download of the last hour when no newer live one exists.

#### Platform backup download

`POST /admin/platform-backups/{run_id}/download` (`run_id` = a succeeded `platform_db.runs[].id`) body `{password}`: the admin's own current password, re-entered on every request. **Browser session only** (403 with any API key). Wrong password: 403, counted by the `POST /auth/login` throttle (audit `platform_backup.download_refused`). Success: 202 `PlatformDownload` `{export_id, run_id, status, created_at, filename, available_until, url, size_bytes, error}`; poll `GET /admin/platform-backups/exports/{export_id}` (also session only) until `status` is `ready`. Each GET of a ready export returns a fresh presigned `url` valid for `min(BACKUP_EXPORT_URL_SECONDS (10 minutes), time left in the window)` and `filename` `picopaas-platform-db-<date>.sql.gz`; the download stays available `PLATFORM_EXPORT_READY_SECONDS` (15 minutes) after preparation, then the status is `expired` with no `url` (the stored object is swept hourly, within about `BACKUP_EXPORT_TTL_SECONDS`). A download belongs to the admin who started it (`requested_by`): GET by another admin, or of an older export with no owner, is 404 like an unknown id (audit `platform_backup.download_refused`, reason `other_admin`). Requesting a snapshot the same admin already has a live download for returns that one; another admin's ready download doesn't block yours. `GET /admin/health/backups` shows `platform_db.runs[].export` and `failed_download` only for the viewing admin. Errors: 404 unknown backup or download, 422 "didn't finish successfully" for a failed run, 409 while another platform download is being prepared, 429 with `Retry-After` at `backup_export_max_per_hour` new downloads per hour for the whole platform (failed ones don't count), 503 when backups or the export prefix aren't configured or the link can't be signed. Audit: `platform_backup.download` (per new download), `platform_backup.download_link` (per link issued; never the URL), `platform_backup.download_refused` (reason), and worker-written `platform_backup.export_succeeded` / `export_failed`. The file is a gzipped SQL dump of the whole platform database; see ADMIN_GUIDE "Download a backup". |
| GET | `/admin/health/logs/pods` | `{namespaces[], pods[{namespace, name, phase, ready, restarts, containers[]}]}`: pods in platform namespaces, discovered from the cluster (every namespace except `app-*`, `kube-*` and `default`). |
| GET | `/admin/health/logs?namespace=&pod=&container=&tail=200&since_seconds=&previous=false` | `{namespace, pod, container, previous, lines[], truncated}`. `tail` 1 to 2000, `since_seconds` 1 to 604800, output capped at 512 KiB (newest kept). |
| GET | `/admin/health/logs/download?...` | Same query, `tail` up to 10000 (default), capped at 5 MiB; `text/plain` attachment. Audited as `platform_logs.download` (namespace/pod, container, line count; never the content). |

Names are validated strictly (lowercase DNS-1123): a tenant (`app-*`) or system namespace is 403, an unknown pod or container 404, a malformed value 422.

### Advice

`GET /admin/advice` (admin): `{findings[{rule, severity, title, evidence, action, app_id, app_name, project_id, project_name, owner_email}]}` across all live apps (suspended apps and apps younger than 1 hour are skipped), critical first, then by app id. Same rules and wording as `GET /apps/{id}/advice` plus the admin-only `app.stuck_error` (app in `error` for at least 7 days; the age is a lower bound from the retry backoff). Read-only: `action` is always `{kind:"link", label:"Open app", to:"/apps/{app_id}"}` (no override or raise actions). A normal user gets 403, anonymous 401. The query count is constant in the number of apps.

### Admin guide

| Method | Path | Body | Returns |
|---|---|---|---|
| GET | `/admin/docs/admin-guide` | none | `{"markdown": "<docs/ADMIN_GUIDE.md>"}`. 404 if the guide isn't in this build. |

### Settings

Global platform settings (limit ceilings, defaults, backup limits). Env vars in `app/config.py` only set the
**default**; an admin override stored in the database wins, and "reset" returns to the default. Changes reach all
replicas within about 5 seconds. Every change is audited (`settings.update`).

| Method | Path | Body | Response / notes |
|---|---|---|---|
| GET | `/admin/settings` | | `{groups: [{name, settings: [{key, label, description, type ("int"/"bool"), unit, value, default, overridden, min, max, ceiling_key, default_key, row, row_label, column ("default"/"ceiling"), updated_at, updated_by}]}]}`. One Settings row per tunable: settings sharing a `row` are a Default/Ceiling pair (`ceiling_key` on the default, `default_key` on the ceiling); single-value settings have one column (rate limits and toggles under Default, pure bounds such as platform totals under Ceiling). Groups: Per-app limits, Accounts and volumes, Backups. |
| PUT | `/admin/settings` | `{settings: {key: value-or-null, ...}}` | Partial update; `null` resets that key to its default. Same shape as GET. 422 (string `detail`) for unknown keys, wrong type, out of `min`/`max`, or a broken rule (`default_*` <= its ceiling, e.g. `default_cpu_limit_m` <= `cpu_limit_max_m`; `cpu_limit_max_m` <= 1500 m and `mem_limit_max_mi` <= 2560 MiB, the node size caps, env `NODE_CPU_CAP_M`/`NODE_MEM_CAP_MI`; `volume_max_gi` <= `override_volume_max_gi`, `default_app_limit` <= `max_apps_per_user`, `admin_default_app_limit` <= `max_apps_per_admin`, `backup_max_bytes_per_app` <= `backup_override_max_bytes_per_app` and `backup_max_bytes_total`). Nothing is saved on error. |

Raising `max_apps_per_user` also raises `max_apps_per_admin` and `admin_default_app_limit` to at least the new value (admins never get fewer apps than users); lowering it leaves them alone.

Lowering a ceiling doesn't change values already set on apps; it limits future changes.

## Kaisen (Preview)

Every route below returns 404 when Kaisen is off (env `KAISEN_ENABLED` and the admin setting must both be on) and for callers outside the build's project. API keys work; read-scope keys can read but `can_run` is false. Settings edits need project owner.

| Method | Path | Body | Response / notes |
|---|---|---|---|
| GET | `/projects/{id}/kaisen` | | Settings: `{project_id, anthropic_key: {set, last4}, has_anthropic_key, model, effort, models[], efforts[], cap_run, cap_day, cap_build, github_token: {set, last4}, web_access, web_allowed_domains[], reviewer ("off"/"on"), reviewer_model, package_steward ("off"/"on"), plan_first (bool, default false: the default of "confirm the plan first" for new builds), can_edit, updated_at}` plus read-only helpers: `web_supported`, `web_models[]`, `web_project_enabled, web_disabled_reason ("Web search isn't enabled for this project." when a platform admin switched web search off; `web_access` then reads false and the UI should gray the control out), web_note`, `web_search_usd`, `web_domains_max`, `reviewer_modes[]`, `package_steward_modes[]` (`off`, `on`), `reviewer_default_model`, `improve_model` (the model `POST /kaisen/improve-brief` uses, `KAISEN_DEFAULT_MODEL`), `brief_max` (8000), `feedback_max` (4000), `instructions` (the project's standing instructions, "" when none; any member can read them), `instructions_max` (`KAISEN_INSTRUCTIONS_MAX`, 8192 characters), `instructions_updated_at`, `instructions_updated_by` (editor's email, or null). Secrets are never returned. |
| PUT | `/projects/{id}/kaisen` | any of `anthropic_key`, `clear_anthropic_key`, `model`, `effort`, `cap_run`, `cap_day`, `cap_build` (0 to 1000 USD), `github_token` (the project GitHub token), `clear_github_token`, `web_access` (bool), `web_allowed_domains` (list of bare domains, optional path, no scheme; empty = any site; at most `web_domains_max`), `reviewer` (`off`\|`on`, default off), `reviewer_model` (any model in `models`, which is `claude-haiku-5-5`, `claude-sonnet-5-6`, `claude-opus-5-6`; 5.5 Sonnet/Opus are refused with 422; default `claude-haiku-5-5`), `package_steward` (`off`\|`on`, default on; the steward uses `reviewer_model`), `plan_first` (bool, default false; the default for new builds, not a string), `instructions` (string, up to `instructions_max` characters; "" clears; trimmed) | Owner only. Blank or omitted secrets keep the saved value. 422 for an unknown model, effort, reviewer model or package_steward value, bad caps or a bad domain. Audit `kaisen.settings_update` (field names only) and, when the web settings change, `kaisen.web_access_update`. `instructions` is sent to the model on every run of every build in the project as its own system block after the platform prompt, framed as user text that can't override platform rules; 422 when over the cap, and 422 with the credential-block text (audit `kaisen.credential_blocked`, `field=instructions`) when it holds a provider token. A change writes audit `kaisen.instructions.update` (`scope=project length=N`, never the text). Default `model` is `claude-haiku-5-5`. A stored retired model (Sonnet/Opus 5.5) is read as its 5.6 successor; migration `b4e8c1d7a3f9` rewrote saved settings. `web_access: true` is refused with 403 while `web_project_enabled` is false. |
| GET | `/projects/{id}/kaisen/members` | | `{project_id, can_edit, members: [{user_id, email, role, cap_day, cap_build, spend_today_usd}]}`. Owners see every member; a member sees only their own row. `null` caps mean no limit. |
| PUT | `/projects/{id}/kaisen/members/{user_id}` | `{cap_day?, cap_build?}` (0 to 1000 USD, or `null` to clear; omitted fields are kept) | Owner only; returns the member's row. 404 if the user isn't a member, 422 for bad numbers. Limits are checked at run start (409 with a plain message) and mid-run, on top of the project caps; spend counts for the user who started the run; `cap_day` resets at 00:00 UTC. Audit `kaisen.member_limits_update`. |
| POST | `/projects/{id}/kaisen/test/{anthropic\|github}` | | `{ok, message}`; any member. `github` only reports whether a project token is saved (repository checks moved to the build, below). |
| GET | `/kaisen/builds?project_id=` | | List (all your projects when omitted): `{id, project_id, name, slug, status, app_id, app_hostname, app_status, file_count, cost_usd, last_run_at, last_error, open_questions, created_by: {id, email}, created_at, forked_from_id (null, or the build this one was forked from), plan_first (bool)}`. |
| POST | `/kaisen/builds` | `{project_id?, name (<=60), brief (<=8000), output?, start (bool, default true), plan_first? (bool or null; null/omitted takes the project default, true/false overrides it), browser_errors? (bool, default false; 403 when the project has not enabled browser errors)}` (`output` as in PUT output below). `improve_ids` (list of up to `KAISEN_IMPROVE_IDS_MAX` = 20 `improve_id` values from `POST /kaisen/improve-brief`): the caller's own unattached `improve` presses in the same project under `KAISEN_IMPROVE_ATTACH_HOURS` (24) old are attached to the new build, so its `spend.build_usd` and `cost_usd` include them; an id that doesn't qualify is skipped silently (never an error, never someone else's). `start: false` creates the build idle with no run and `start_error` null, even without an Anthropic key: attach uploads, then `POST /kaisen/builds/{id}/run` starts run 1 with the stored brief and claims the uploads. It counts against the same per-project build limit. Otherwise the first run queues at once when the project has an Anthropic key; the response adds `start_error` (null, or a plain reason when it stayed `idle`) | 201, build detail. Default project is your personal one. 403 at 20 builds per project. Audit `kaisen.build_create`. |
| GET | `/kaisen/builds/{id}` | | List fields plus `brief`, `moved` (null, or `{reason ("edited" or "by_hand"), message, url (the commit), app_id, app_name, stuck (why it can't return, or null)}` once it has moved out of Kaisen), `plan_first` (bool), `forked_from` (null, or `{id, name (null when the source build is deleted), snapshot_id (null, or the restore point it was forked from), secret_names [str] (names, never values, of the source's build secrets at the time of reading; empty when the source is gone)}`), `instructions {project, project_updated_at, project_updated_by, build, build_updated_at, build_updated_by, max}` (project instructions are read-only here; `build` is this build's notes; `*_by` is the last editor's email), `files [{path, size}]`, `runs` (last 10: `{id, kind (build/feedback/resume), mode (build/discuss), status, summary, request (the change request text of a `feedback` run, taken before the transcript is clipped and redacted; null for other kinds or once the transcript is trimmed), suggestions [str] (up to 3 "Next:" follow-ups), error, cost_usd, step (model turns so far, null before the first), last_tool (last tool called, or null), hang_retries (automatic hang retries so far), error_reason (null; `hung` after retries are used up; `starter_gone` when the run was stopped because the person who started it was deleted, suspended, rejected, not yet approved or removed from the project; `suspended` when the project was suspended. The UI must not offer Resume for the last two), notes [{text, at}] (watchdog and interrupt notes), review (null, or `{verdict (approve/changes/skipped), findings [str], model, note}`), packages (null, or the package steward's result: `{verdict (current/outdated/skipped), findings [str] (sentences written by the platform from registry data), requested [str] (packages kept at the exact version the brief or that run's change request names, written by the platform from registry data; they aren't findings, so a run with only these is `current` and has no fix round), model, checked (packages looked up), note, response [str] and files_changed (bool), both set once the builder finished the fix round}`; `null` when there was nothing to check), started_at, finished_at, transcript [{role, text}], transcript_trimmed}`), `inbox [{id, kind, text, status, answer, created_at}]`, `app {id, name, hostname, status, updating}`, `spend {build_usd, cap_build, month_usd}`, `output {mode, repo, branch, can_push}`, `tests` (null until a result exists, else `{status (pass/fail/timeout/running), ran_at, tail}`), `secrets [{name, value (masked), updated_at}]`, `has_anthropic_key`, `can_run`, `snapshots_kept` (restore points kept per build), `foundation` (null when `kaisen.json` has no `foundation` key, else `{enabled (false while the key has problems), version, signup (closed/invite/open), roles [str], admin_username, password_ready (bool; the password itself is never in the detail), reveal_path}`). Status: `idle`, `queued`, `running`, `waiting`, `done`, `stopped`, `error`. |
| GET, PUT | `/kaisen/builds/{id}/browser-errors` | PUT `{enabled: bool}` | Per-build browser-errors opt-in (see below). Returns `{browser_errors, browser_errors_project_enabled, browser_errors_enabled (effective: both on), browser_errors_disabled_reason (string or null), browser_errors_static_only: true}`. Members only; read-scope keys can GET. Turning it ON while the project flag is off: 403 "Browser errors aren't enabled for this project. A platform administrator can turn them on."; turning it off always works. Takes effect on the next preview deploy and forces a preview redeploy. Audit `kaisen.browser_errors_update`. The build detail carries the same object as `browser_errors`, and list items carry `browser_errors` (bool). |
| DELETE | `/kaisen/builds/{id}?delete_app=false` | | 204. Stops active runs and removes files and bundles; `delete_app=true` also deletes the live app (403 if suspended). An app that stays keeps the bundle it starts from until it's deleted too. Audit `kaisen.build_delete`. |
| POST | `/kaisen/improve-brief` | `{project_id?, brief (<=8000)}` | `{brief, model, usd, improve_id}`. One short model call. Each successful call is recorded as a `KaisenEvent` (`kind` "improve", no run or build until a build claims it through `improve_ids`), so its cost counts toward the project's today/month/last-30-day spend and daily cap and the member's daily limit. 409 before any model call when the project's daily cap (`Daily cap $X reached.`) or the member's daily limit is already reached (same wording as starting a run); 422 without an Anthropic key or with a secret-like brief; 429 past `KAISEN_IMPROVE_RATE_MAX` presses per hour; 502/504 model failures (not metered). Audit `kaisen.brief_improve`. |
| POST | `/kaisen/builds/{id}/fork` | `{name? (1..60, default "<source name> fork" trimmed to fit), snapshot_id? (a restore point of the source)}` | 201, the new build's detail (status `idle`, no runs, no app). Same project; any member who can run the build (read keys refused, non-member 404, suspended project 403). Copies the brief and the files (the restore point's, or the source's current ones). Doesn't copy runs, inbox, spend, the app, restore points, build secret values (names show under `forked_from.secret_names`), uploads, GitHub output settings or token, or test results. 404 for a snapshot of another build; 409 `A run is in progress. Fork from a restore point, or wait for it to finish.` when no `snapshot_id` is given and the source has an active run; 403 at the per-project build limit (same message as create). No model call, no spend. Audit `kaisen.fork` (`from=<id> snapshot=<id or ->`). On a fork with files and no runs, `POST .../feedback` works on the copied files, `POST .../run` starts run 1 with those files in the workspace (the model is told they're a copy), and Deploy creates its own app. |
| POST | `/kaisen/builds/{id}/run` | | Starts, or resumes a stopped/failed build. 422 without an Anthropic key, 409 if a run is active, the project is at a cap, or the code was changed outside Kaisen since its last push (`feedback` too, except `discuss`): the build has then moved out of Kaisen, see `move-out`. When GitHub doesn't answer, the run starts and the push checks again. A resume runs as the caller (`started_by`), so another active member can resume a run whose starter is gone; the stop reason is refused with 409 `This run can't be resumed: <reason>.` only while it still applies to the caller (e.g. the project is still suspended). Audit `kaisen.run`. Returns detail. |
| POST | `/kaisen/builds/{id}/runs/{run_id}/interrupt` | | Abandons the step in flight and requeues the run to retry from its last saved state. Any member of the build's project (same access as Run). 404 for another build's run, 409 when the run isn't `running`. Not counted against the automatic hang retries, but limited to 3 per build per hour (429 "This build was interrupted too often. Wait a while, or let the run finish."). Audit `kaisen.interrupt`. Returns detail. |
| POST | `/kaisen/builds/{id}/runs/{run_id}/stop` | | Ends a run that is `waiting` on a question: run `stopped`, `error` "Stopped by <email> while waiting for an answer.", its open question closed, a `stopped` notice added. No model call, nothing more is spent. History stays valid, so Resume, a change request or a restore work afterwards. Any member who can run the build (not read keys). 404 for another build's run, 409 `That run is not waiting on a question.` for queued, running or finished runs (Interrupt and the watchdog own those). Racing an answer: only one succeeds. Audit `kaisen.stop` (`run=<id>`). Returns detail. |
| PUT | `/kaisen/builds/{id}/instructions` | `{text (<= KAISEN_INSTRUCTIONS_MAX = 8192 characters; "" or blank clears)}` | This build's notes, sent to the model after the platform prompt together with the project instructions (a fork copies them). Any member of the project; read keys 403, non-member 404. Returns `{project, project_updated_at, project_updated_by, build, build_updated_at, build_updated_by, max}`. 422 over the cap or with a provider token (credential block, audit `kaisen.credential_blocked`, `field=instructions`). Audit `kaisen.instructions.update` (`scope=build length=N`) when the text changed. |
| POST | `/kaisen/builds/{id}/feedback` | `{text (<=4000), mode? ("build" (default) or "discuss")}` | New change run. 409 before a first run (a fork that has files is allowed without one). Audit `kaisen.run`. `mode: "discuss"` queues a read-only run that answers the question from the files: its only tools are list/read/search/read_reference and `finish` (the answer is the run's `summary`; `request` holds the question), it has no write, delete, deploy, preview request, question to the human, web, reviewer or package steward, takes no restore point, never deploys or pushes, and stops after `KAISEN_DISCUSS_MAX_TURNS` (6) model turns. Spend counts against the same caps. Works on a build that never ran. 409 while another run is active; 422 for any other `mode`. A later change request or Run ignores discuss runs (they are never resumed). The run shows `mode: "discuss"` in `runs`. Audit `kaisen.run` (`mode=discuss`). **Credential block:** `name` and `brief` of `POST /kaisen/builds`, this `text`, the answer `text` and the fork `name` get 422 "This text looks like it contains a credential (line N: kind), so it was not sent. ..." when they hold a provider token (Anthropic `sk-ant-`, OpenAI-style `sk-`, PicoPaaS `pp_sk_`, GitHub, AWS, Slack, Stripe, Google, DigitalOcean), a private-key header or a JWT, plain or base64-encoded (standard or URL-safe, any alignment, up to two layers). Nothing is stored or sent to the model; audit `kaisen.credential_blocked` (field and kind, never the value). |
| POST | `/kaisen/builds/{id}/inbox/{item_id}/answer` | `{text (<=4000)}` | Answer an open question; 409 if already answered. |
| POST | `/kaisen/builds/{id}/inbox/{item_id}/dismiss` | none | Close a notice (deploy, push, error, budget, refusal) for everyone in the project; returns the build. 409 for an open question (answer it). A successful deploy also closes the build's open deploy notices. |
| POST | `/kaisen/builds/{id}/deploy` | | Redeploys the current files as the build's app, in its project, with the usual app limits and errors. Audit `kaisen.deploy`. |
| GET | `/kaisen/builds/{id}/files/{path}` | | `{path, size, content, binary, truncated}` (redacted). |
| GET | `/kaisen/builds/{id}/snapshots` | | Restore points, newest first: `[{id, run_id, run_number (1-based position of the run in the build, or null), kind ("run_start"/"before_restore"/"pre_foundation"), created_at, files_count, bytes}]`. A snapshot is taken at each run start (build, change request, resume) and before each restore; empty or unchanged file sets (same hash as the newest snapshot) are skipped; the newest `KAISEN_SNAPSHOTS_KEPT` (5) are kept. Anyone in the project; read keys allowed. |
| GET | `/kaisen/builds/{id}/snapshots/{sid}/diff` | | `{from: "snapshot", to: "current", added [path], removed [path], changed [{path, diff}], truncated}`: unified diffs, redacted with the build secrets. Each file diff is cut at `KAISEN_DIFF_FILE_MAX_BYTES` (20 KB, ends `... diff truncated`); past `KAISEN_DIFF_MAX_BYTES` (200 KB) the remaining changed files have `diff: ""` and `truncated` is true. 404 for another build's snapshot. |
| GET | `/kaisen/builds/{id}/runs/{run_id}/diff` | | Same shape, `from: "before run #N"`, `to: "after run #N"`: that run's start snapshot against the next snapshot (the current files for the latest run). 404 when the run has no snapshot (`has_diff` false). |
| POST | `/kaisen/builds/{id}/snapshots/{sid}/restore` | | `{restored: true, files_count, before_restore_snapshot_id, missing_uploads [str]}`. `missing_uploads` are sorted upload paths (`uploads/<name>.<ext>`) the restored files refer to (`/uploads/<name>` or `uploads/<name>`) but the build no longer has as assets; empty when none, or when uploads are off for the project or platform. Members who can run the build (not read keys). Takes a `before_restore` snapshot first (so it's undoable; the id of the newest snapshot when the files were unchanged, null when there were no files), then replaces all files. Doesn't deploy; the preview is stale until Deploy. 409 `A run is in progress. Wait for it to finish, or answer or stop its question, then restore.` while a run is queued, running or waiting. Audit `kaisen.restore`. |
| GET | `/kaisen/builds/{id}/foundation-admin` | | `{username, password}`: the first sign-in of an app built on the app foundation. Web login only (any API key, read or full, gets 403) and only the build's creator (another member gets 403). 404 when the build has no `foundation` key or the preview hasn't been deployed yet. `Cache-Control: no-store`. The only place the password is returned. Audit `kaisen.foundation_admin_reveal` (`via=web`). |
| GET | `/kaisen/builds/{id}/download` | | `{slug}.tar.gz` with a `CONVERSATION.md` (your brief, change requests and answers, and Kaisen's text, questions and summaries; no tool calls, thinking or file contents); 409 with no files. |
| POST | `/kaisen/builds/{id}/push` | | Starts a push to the build's own repo with its selected token; returns **202** at once with the push job `{id, build_id, status (running/done/error), message, error_code, url, pr_url, created_at, finished_at}` (a push already running for the build is returned instead of a second one). If it would undo changes that were made outside Kaisen, it changes nothing, ends with the error `edited_outside` (`url` is the commit), and the build moves out of Kaisen. 422 if not set up. Audit `kaisen.push` (`repo=... push=<id>`). The result lands in the inbox. |
| GET | `/kaisen/builds/{id}/push/{push_id}` | | The same job view, for polling. A job still running after `KAISEN_PUSH_STALE_S` (the pod restarted) is reported as `error` / `interrupted`. 404 for another build's push. The build detail also carries the newest job as `push` (or null). `error_code` is one of `token_invalid`, `no_permission` (token lacks Contents: Read and write), `rate_limited`, `not_found`, `non_fast_forward`, `edited_outside`, `protected_branch`, `empty_repo`, `too_large`, `github_down`, `timeout`, `unreachable`, `bad_reply`, `bad_repo`, `interrupted`, `internal`, `github_error`. Messages are plain language, tokens redacted. |
| POST | `/kaisen/builds/{id}/check` | | For an open build page: looks whether the code was changed outside Kaisen, at most every 10 minutes per build, and moves the build out if it was. `{moved: bool}`. |
| POST | `/kaisen/builds/{id}/move-out` | | Moves the build out of Kaisen: its `status` becomes `moved`, and its app an ordinary one (`kaisen_build_id` null) with everything it has. 409 while a run is active. Audit `kaisen.move_out` (`app=<id>`; without a user and with the commit when Kaisen did it itself). Returns detail. From then on every change to the build answers 409, except `fork`, `check`, `return` and `DELETE`. |
| POST | `/kaisen/builds/{id}/return` | | Takes it back. Kaisen goes on from its own copy; if the branch has changes from outside, the build gets a new branch for its next push (`kaisen/<slug>-2`, or `<branch>-kaisen`). 409 with the reason if it hasn't moved, or its app has ever run another image than Kaisen's or is in another project now. Audit `kaisen.return` (`branch=`). Returns detail. |
| GET | `/apps/{id}/moved` | | For an app that Kaisen made and doesn't update any more: `{build_id, build_name, on_runtime, reason, message, url, stuck, repo, branch, health_path, dockerfile}`. `build_id` is null when the build was deleted. An app that's in another project than the build gets null for everything about the build. `on_runtime` is false once the app has its own image, and `reason`, `message`, `url` and `stuck` are as in the build's `moved`. 404 for any other app. |
| GET | `/kaisen/builds/{id}/output` | | `{mode ("download"/"github"), repo, branch, push_on_finish, open_pr, auth ("project"/"build"), token: {set, last4}, project_token_set, can_push}`; also the detail's `output`. Anyone in the project; read keys allowed. |
| PUT | `/kaisen/builds/{id}/output` | any of `mode`, `repo` (`https://github.com/owner/repo[.git]` or `owner/repo`), `branch` (blank = `kaisen/<slug>`), `push_on_finish`, `open_pr`, `auth`, `github_token` (build only, write-only), `clear_github_token` | Anyone who can run the build (members; not read keys). GitHub mode needs a repo and a token (project token for `project`, build token for `build`); 422 otherwise. Audit `kaisen.output_update` (field names only). |
| POST | `/kaisen/builds/{id}/output/test` | | `{ok, message}`: checks push access with the selected token. |
| GET | `/kaisen/builds/{id}/secrets` | | A JSON list `[{name, value (masked), updated_at}]`; values are never returned. |
| PUT | `/kaisen/builds/{id}/secrets/{NAME}` | `{value}` | Any project member who can run the build (not read keys). Creates or replaces; returns `{secrets, applies_on_next_deploy: true}`. 422: name not UPPER_SNAKE_CASE or over 64 characters, name starting with `KAISEN_` or `DB_` or one of the reserved names, value under 6 or over 4000 characters or containing `${{`, or more than 20 secrets. Fernet-encrypted at rest; the builder model sees names only; merged into the app's env on each deploy. Audit `kaisen.secret_set` (name only). |
| DELETE | `/kaisen/builds/{id}/secrets/{NAME}` | | Returns `{secrets, applies_on_next_deploy: false}`; the secret is also removed from the live app, which restarts. 404 if unknown. Audit `kaisen.secret_delete`. |
| GET | `/kaisen/spend?project_id=` | | `{project_id, last30_usd, month_usd, today_usd, cap_day}`. `last30_usd` is the rolling last 30 days (what the UI shows); `month_usd` is kept for compatibility. The build detail's `spend` carries both the same way. |
| GET | `/projects/{id}/kaisen/spend?window=1d\|7d\|30d` | `window` default `7d` | Any project member (read-scope keys allowed; others 404, anonymous 401, bad window 422). `{project_id, window, totals: {1d, 7d, 30d}, builds: [{build_id, build_title, build_deleted, app_id, app_name, usd, runs, last_run_at}], project_level: {usd, calls, last_at}, members: [{user_id, email, usd}], members_scope ("all" for owners, "self" for members), daily: [{date, usd}]}`. Rolling windows from UTC now; money in dollars rounded to cents. `builds` covers the chosen window, biggest first; `app_id`/`app_name` are null when the build has no app or it was deleted (the row stays). `project_level` is spend tied to no build (Improve brief). `daily` is the last 30 UTC calendar days, zero-filled. |

### Kaisen file uploads (switched off until an admin enables a project)

Uploads are per project: a platform admin turns them on for one project (`PUT /admin/projects/{id}/kaisen-uploads`), and a global kill switch (platform setting `kaisen_uploads_enabled`, default on) blocks **adding and replacing** only. Listing, reading, describing and deleting need neither. The flag is read-only for users and appears in `GET /projects/{id}/kaisen` and in the build detail (`uploads`): `uploads_enabled` (the flag AND the kill switch; the UI grays the section out when false), `uploads_project_enabled`, `uploads_platform_enabled`, `uploads_disabled_reason` (plain text or null), `uploads_not_enabled_label` ("Not enabled for this project yet") and `uploads_notice` (the one-line public-assets notice to show in the UI). Not a member: 404. Anonymous: 401. Read-scope keys: GET only. **Bodies are raw, not multipart**: send the file as the request body (`Content-Type: application/octet-stream`); `kind`, `filename` (a label only) and `description` are query parameters. The body is capped at 4 MiB while streaming (413), also for chunked uploads.

| Method | Path | Body / query | Notes |
|---|---|---|---|
| GET | `/kaisen/builds/{id}/uploads` | | `{uploads: [{id, kind ("asset"/"reference"), path, name, name_orig, mime, ext, size, width, height, description, version, sha256, run_id (the run the file was attached to; null until the next build, feedback or resume run claims every unbound upload), created_by, created_at, updated_at}], quota: {count, max_files, asset_bytes, asset_limit_bytes, ref_bytes, ref_limit_bytes, project_bytes, project_limit_bytes, user_bytes, user_limit_bytes, max_upload_bytes}, notice, uploads_enabled, ...}`. Never loads the file bytes. |
| POST | `/kaisen/builds/{id}/uploads?kind=asset\|reference&filename=&description=` | raw file | 201 `{...item, notes: ["Metadata removed", "Resized 4000x3000 to 2560x1920"]}`. **Assets**: PNG, JPEG, WebP (decoded and re-encoded in the secret-less image pod: metadata dropped, longest edge capped at 2560 px, 8 megapixels in, no animation) and SVG (sanitized in the same pod: no script, foreignObject, event handlers, animation, external links or fetching CSS; 512 KiB). They ship in the deployed app at `/uploads/<generated-name>` and are public once deployed. **References**: UTF-8 css/html/txt/md up to 100 KiB, scanned for secrets (422 naming the kind, never the value), never deployed, readable by the model through `read_reference`, sent to the AI provider when read. Stored names are generated (`uploads/<slug>.png\|jpg\|webp\|svg`, `references/<slug>.css...`); `filename` comes back only as `name_orig`. Errors: 403 not enabled / switched off / suspended project / quota ("This build already has 20 files", per-build 6 MB images and 1 MB references, per-project 40 MB, per-user 100 MB, platform 2 GiB), 409 name taken by a generated file, 413 too large, 415 type not supported, 422 corrupt, too many pixels, animated, secret found or blocked, 429 rate limit (30 per hour per user, project and IP, rejected tries count), 503 image pod busy or down, 504 timeout. Refusals state the limit and the file's value, e.g. "That image is 9.4 megapixels (4000 x 2350). The most allowed is 8 megapixels; resize it and try again."; quota refusals give used / limit / this file. A file with a credential-looking line gets 422 "... (line N: kind). Remove it and upload again; put secrets in Build secrets instead." Audit `kaisen.upload_add`; rejections `kaisen.upload_rejected` (reason class only). |
| PUT | `/kaisen/builds/{id}/uploads/{uid}?filename=&description=` | raw file | Replace: keeps the stored name and kind, `version` + 1; the type must stay the same (else 415). 409 while a run is active. Same limits as POST. Audit `kaisen.upload_replace`. |
| PATCH | `/kaisen/builds/{id}/uploads/{uid}` | `{description (<=200)}` | Edit the one-line description (angle brackets and newlines stripped; secret scan). Audit `kaisen.upload_describe`. |
| DELETE | `/kaisen/builds/{id}/uploads/{uid}` | | 204. Also works in a suspended project and with the switches off. Deletes every stored bundle of the build (they hold the bytes); the next deploy builds a fresh one (`uploads.changed_since_deploy` signals Deploy is due). 409 while a run is active. Audit `kaisen.upload_delete`. |
| GET | `/kaisen/builds/{id}/uploads/{uid}/content` | | The stored bytes for thumbnails and download: `Content-Type` from detection, `X-Content-Type-Options: nosniff`, `Cache-Control: private, no-store`, `ETag` = sha256, `Content-Security-Policy: default-src 'none'; sandbox` (SVG: `default-src 'none'; style-src 'unsafe-inline'; img-src data:; sandbox`). References: `text/plain; charset=utf-8` as an attachment. `Content-Disposition` carries the stored name only. |

The build detail's `uploads` object: `{count, asset_count, reference_count, asset_bytes, ref_bytes, max_files, asset_limit_bytes, ref_limit_bytes, changed_since_deploy, uploads_enabled, uploads_project_enabled, uploads_platform_enabled, uploads_disabled_reason, uploads_not_enabled_label, uploads_notice}`. Bundles (`/kaisen/bundles/...`), the download tarball and the GitHub push contain the assets (plus a `.kaisen-uploads.json` manifest `{path: {sha256, size}}` in the bundle and download) and never the references. Deleting a build deletes its uploads.

Admin (platform admins only; anonymous 401, others 403):

| Method | Path | Body / query | Notes |
|---|---|---|---|
| GET, PUT | `/admin/projects/{id}/kaisen-uploads` | PUT `{enabled: bool}` | `{project_id, name, kaisen_uploads_enabled}`. Works for personal and shared projects. 404 unknown project, 422 bad body. Audit `kaisen.uploads_flag`. `GET /admin/projects` rows carry `kaisen_uploads_enabled` too (shared projects only). |
| GET | `/admin/kaisen/uploads?sha256=&build_id=&limit=` | | **Browser session only** (403 with any admin API key, because rows carry user emails). Find uploads across builds by the stored or the as-received hash (64 hex characters, else 422). No bytes. Rows add `orig_sha256, build_id, project_id, build_deleted, created_by_email`. |
| GET | `/admin/kaisen/uploads/summary` | | `{platform_bytes, platform_limit_bytes, percent, warn (from 80%), files, blocklist_entries}`. |
| DELETE | `/admin/kaisen/builds/{id}/uploads/{uid}?reason=&suspend_app=false` | `reason` required (<=200) | Takedown: deletes the bytes, blocklists the stored and the original sha256 (exact match only, no perceptual matching), deletes all bundles of the build (the old public bundle URL answers 404), and with `suspend_app=true` suspends the live preview. Returns `{taken_down, build_id, sha256, app_suspended, needs_redeploy}`. Audit `kaisen.upload_takedown` (hash prefix, reason, no contents). A blocked file is refused later with a neutral 422. |

`kaisen.json` keys a build may use: `runtime`, `start`, `health`, `database` (`mysql`\|`postgres`), `bucket` (`true`), `volume` (`{"path"}`) and `test` (a command, up to 300 characters). A static runtime can't ask for a database, bucket or volume; a database engine, bucket or volume can't be removed once added; a volume needs volumes enabled on the platform. Otherwise the deploy fails with a plain message. The runtime runs `test` after the install and before the app starts (120 s limit, output tail only, no `KAISEN_`, `DB_`, `S3_` or `DATABASE_URL` variables); the result reaches the build's `tests` field from the reconciler's preview log snapshot; until the instance's runtime image supports it, `tests` stays null. With the reviewer on, a run's `review` is filled after the builder finishes (one fix round at most). Before it, with `package_steward` on and a dependency file or versioned CDN tag in the files, a package steward pass compares the dependencies with the npm and PyPI registries (the worker contacts only those two hosts) and fills `packages`; findings give the builder one fix round, in which `finish` takes `package_response` (entries `upgraded: ...` or `kept: <reason>`) next to `review_response`. The pass counts in the run's cost and caps, and is `skipped` rather than failing the run when a cap is reached or the registries can't be reached.

`/auth/me` carries `features.kaisen`, and `AppOut.kaisen_build_id` links a built app to its build. Preview pods fetch code from the unauthenticated `/kaisen/bundles/{token}.tar.gz` (256-bit token, rate limited, not in the OpenAPI schema); the URL is an encrypted spec secret on the app and only the newest bundle per build is valid. A Kaisen redeploy rewrites only `KAISEN_*`, `DB_*` and `DATABASE_URL`; other env vars on the app are kept.

## Scheduled jobs and one-off runs

Run a command in an app's own environment, on a schedule or once. The pod is the app's pod spec (same pinned image, env and
secrets, CPU, memory and scratch caps, non-root, no service-account token) in the app's namespace, so the app's egress rules
and quota apply. The command **replaces the image entrypoint** (`command` in Kubernetes terms); write `["sh", "-c", "..."]`
if you want a shell. The app's volume is not mounted. Only project members use these routes (platform admins get 404,
because the command runs with the app's secrets). Writes need a full-scope key, are refused with 409 when the app is
suspended, and are audited (`app.job.create|update|delete`, `app.run.create`; the audit detail carries the command with
secret patterns masked).

Quota: the app's ResourceQuota has headroom for exactly one extra app-sized pod, so one job pod (cron firing or run) runs next
to the app and its rollout surge pod. A second one at the same time fails with an "exceeded quota" reason instead of starving the app.
Limits are in `app/config.py` (`JOBS_MAX_PER_APP` 3, `JOB_MIN_INTERVAL_MINUTES` 5, `JOB_DEADLINE_SECONDS` 600 default and
`JOB_DEADLINE_MAX_SECONDS` 3600, `RUN_MAX_PER_DAY` 30, `RUN_LOG_MAX_BYTES`).

**Jobs.** `POST /apps/{id}/jobs` body `{name, schedule, command[], enabled?: true}` returns 201 `JobOut`:
`{id, name, schedule, effective_schedule, command, enabled, state: active|disabled|paused, created_at, last_run, runs}`. `schedule` is what you stored; `effective_schedule` is what the CronJob really runs on: a minute field of `0` (or `*/N`) is shifted by a fixed per-app offset of 0 to `JOBS_JITTER_MINUTES` (10) minus 1 minutes so apps don't all fire at the top of the hour (`0 3 * * *` may run at 03:07). The stored schedule never changes; other minutes are left alone. `name` is 1-40 lowercase
letters, digits and hyphens; `schedule` is five numeric fields in UTC (`*`, lists, ranges, steps; no names, no `@hourly`) that
fire at least 5 minutes apart; `command` is 1-32 non-empty strings (1024 characters each, 4096 in total). 422 for any of
these, 409 for a duplicate name or more than 3 jobs. `GET /apps/{id}/jobs` lists `JobOut` (with `last_run`); `GET .../jobs/{job_id}`
adds `runs` (the last 10 firings, newest first: `{name, status: pending|running|succeeded|failed, reason, exit_code, created_at, started_at, finished_at}`);
`PATCH` takes any of `schedule`, `command`, `enabled`; `DELETE` returns 204. `state` is `paused` while the app is asleep or
suspended (the CronJob is suspended and resumes with the app). `GET .../jobs/{job_id}/logs?tail=` returns the last firing's output as `{lines, truncated, note}`.
History comes from Kubernetes Job status, kept for about an hour after a firing (`ttlSecondsAfterFinished`); the CronJob is
`concurrencyPolicy: Forbid`, `backoffLimit: 0`, with a 600 s starting deadline (a firing that can't start within 10 minutes, for example while the cluster is full, is skipped) and a per-firing time limit. Job and run pods request only `JOB_POD_REQUEST_CPU_M` (25m) and `JOB_POD_REQUEST_MEMORY_MI` (64Mi) (limits stay the app's) and run at the low-priority class `picopaas-job`, so the scheduler can preempt them first when the node is tight.

**Runs.** `POST /apps/{id}/runs` body `{command[], timeout_seconds?: 10..3600}` returns 201 `RunOut`:
`{id, command, timeout_seconds, status: pending|running|succeeded|failed|expired, reason, exit_code, created_at, started_at, finished_at}`.
409 when the app isn't running or a run is already active, 429 (`Retry-After`) past 30 runs per app per 24 hours, and 429 (`Retry-After: 60`, "The platform is running as many one-off runs as it can right now.") while `JOBS_MAX_ACTIVE_CLUSTER` (3) runs are active across the whole platform, 502 when the cluster
can't be reached. `GET /apps/{id}/runs` lists the last 30; `GET .../runs/{run_id}` polls one (`failed` carries a `reason`
such as `DeadlineExceeded`, `OOMKilled`, `exit code 3` (with `exit_code` set, kept after the Job is gone) or `timed out` (the Job never reported within `timeout_seconds` plus 15 s, so the platform marked it failed and deleted the Job; status can lag a few seconds), or `stopped: app suspended` / `stopped: app sleeping` when the platform deleted an in-flight Job because the app was suspended or put to sleep; `expired` means the Job was removed after its hour); `GET .../runs/{run_id}/logs?tail=1..1000` returns
`{lines, truncated, note}`. Log lines are cut to 64 KiB (oldest dropped first) and pass through the platform's log redaction plus a
mask for the app's own env, database and storage values.

## Notifications

Per-app channels that post to Slack, Discord or a signed generic webhook. Same access as other app routes (project
member; a read-scope API key can only list). Writes on a suspended app return 409.

| Route | Purpose |
| --- | --- |
| `GET /apps/{id}/notifications` | `{channels, events, max_channels}`. `events` maps each event key to its title. |
| `POST /apps/{id}/notifications` | Body `{kind: slack\|discord\|webhook, name, url, events: [..], enabled}`. 201. A webhook response carries `signing_secret` once. 409 past the per-app cap. |
| `PATCH /apps/{id}/notifications/{cid}` | Change `name`, `url` (same kind rules), `events`, `enabled`. |
| `DELETE /apps/{id}/notifications/{cid}` | 204. Drops queued deliveries. |
| `POST /apps/{id}/notifications/{cid}/test` | Sends one test message now, no retries: `{status: sent\|failed, error}`. Limited to a few per user per hour (429). |

A channel is returned as `{id, kind, name, url_masked, events, enabled, last_status, last_error, last_attempt_at,
last_success_at, created_at}`; the URL is write-only (only `https://<host>/...` is shown). `last_status` is `sent`,
`retrying` or `failed`.

Events: `deploy_succeeded`, `deploy_failed`, `rollback`, `crash` (restart, disk eviction), `oom`, `backup_failed`,
`app_suspended`, `quota_exceeded`, `moved_out` (a Kaisen app whose code was changed outside Kaisen). The same event on the same channel is sent at most once per
`NOTIFY_THROTTLE_MINUTES`. Failed sends retry with backoff up to `NOTIFY_MAX_ATTEMPTS`; 4xx and redirects aren't retried.

URL rules: https on port 443 only, no credentials. Slack: `hooks.slack.com/services/...`. Discord: `discord.com` or
`discordapp.com` `/api/webhooks/...`. Generic webhook: any public host; names that resolve to private, loopback,
link-local, metadata or cluster addresses are refused when saving and again when sending. Redirects aren't followed.

Webhook body: `{"event","title","message","app":{"id","name"},"url","at"}`. Headers `X-PicoPaaS-Timestamp` (unix
seconds) and `X-PicoPaaS-Signature: sha256=<hex>` where the hex is HMAC-SHA256 of `"<timestamp>." + raw body` keyed
with the channel's signing secret. Recompute it over the raw bytes, compare in constant time, and reject old timestamps.
Payloads never contain env values, logs or credentials. Audit actions: `notification.create`, `.update`, `.delete`.

## Presigned object transfer

`POST /apps/{app_id}/storage/presign` body `{"method": "PUT"|"GET", "key": "...", "content_length": int, "expires_seconds": int}`
returns `{"url", "method", "headers", "expires_at", "key"}`. The bucket is always the app's own; bucket credentials are never
returned (the URL is signed for that bucket and key). `key` is 1 to 512 characters, no leading `/`, no `..`, no backslash or
control characters; repeated `/` collapse and the normalised `key` is echoed back. `expires_seconds` defaults to 600, max 3600.
For `PUT`, `content_length` (bytes) is required and signed into the URL: send exactly that `Content-Length` (use
the returned `headers`) or the storage service rejects it. A size above the bucket's remaining quota gives 413. Errors: 404 (no
such app, not yours, or no bucket), 409 (bucket is over its cap and read-only, or full), 403 (read-scope API key asked for a PUT;
GET is allowed), 422 (bad key, expiry or missing size), 429 (30 presigns per minute per user, per process). Every presign is
audited as `storage.presign` (`method`, `key`, `size`; never the URL).

```bash
curl -X PUT -H "Content-Length: 3000" --data-binary @bundle.tar.gz "$URL"
```

GitHub push (`POST /kaisen/builds/{id}/push`) leaves out `.env*` and private-key/keystore files (legacy builds); the job `message` lists their names, never contents.

## Platform banner

Shown in the UI as **Announcement Banner** (Admin > Settings). A notice in Markdown on every page and the login page. Until an admin saves one, the default applies: enabled, level `warning`, "Dev/test platform." and the sign-up/no-uptime sentence (`BANNER_*` in `app/config.py`).

| Method | Path | Body | Returns |
|---|---|---|---|
| GET | `/api/banner` | none, no authentication | `{enabled, level ("info"\|"warning"), text, abuse_contact}` (`text` is Markdown, rendered by the client without HTML; `abuse_contact` is the published abuse address from the `abuse_contact_email` setting, `""` = none; read-only here, a `PUT /admin/banner` ignores it; `/bootstrap`'s `banner` carries it too) |
| GET | `/admin/banner` | | Same shape (admin). |
| PUT | `/admin/banner` | `{enabled, level, text (max 500)}`, no other keys | The saved banner. Whitespace is trimmed; control and invisible characters other than line breaks are rejected, and so are `javascript:`, `vbscript:` and `data:` links; 422 if `enabled` is true and `text` is empty, `text` is too long or `level` is unknown. Audited as `banner.update`. |
