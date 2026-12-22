# Platform feature gaps and what to build this week (2026-12-21)

The goal: pick what a small team can ship in about a week without new paid resources. Verified against `app/` on 2026-12-21: there's no CronJob, no run-a-command path, no outbound webhook or inbound deploy hook, no basic-auth middleware, and no pause/wake (grep for `CronJob`, `deploy_hook`, `basic_auth`, `wake`, `run_command` finds nothing in `app/`). `replicas` exists on the app spec, so scale-to-zero by hand is mostly wiring.

## Ranked table

Competitor notes are from the vendors' public docs and 2026 comparison articles (Render, Railway, Fly.io, Coolify, Dokku, CapRover, Northflank, DigitalOcean App Platform). Sources disagree on plan tiers, so treat "paid tier" notes as approximate.

| # | Feature | What competitors do | Value | Effort | Risk | New surface |
|---|---|---|---|---|---|---|
| 1 | Scheduled jobs (cron) per app | Render and Railway have native cron services; Coolify and Northflank run scheduled tasks; DO App Platform has job components; Dokku and CapRover use cron plugins or host cron | High: backups, cleanups, report mailers, and every "worker" idea | M | Medium: runs user code on a timer | Per-app schedule, CronJob in the app namespace |
| 2 | One-off run (`picopaas run <app> -- <cmd>`) | Render and DO App Platform have one-off jobs; Dokku has `dokku run`; Northflank has jobs; Fly has `fly machine run` | High: migrations, seed data, debugging | S-M (shares the Job builder with #1) | Medium: arbitrary command with the app's env | Job object, log capture, CLI verb |
| 3 | Outbound notifications (Slack, Discord, generic webhook) | Render, Railway, Northflank, DO, Coolify all notify on deploy and failure | High: crashes and failed backups are invisible today unless the app page is open | M | Medium: SSRF on user URLs | Per-project or per-app webhook URL (encrypted), delivery log |
| 4 | Inbound deploy hook URL + CI snippet | Render deploy hooks, Railway and Coolify webhooks, Dokku git push | High: "push to main, app updates" with no in-cluster build | S | Low-medium: a bearer URL | Secret URL per app, one public route, rate limit |
| 5 | Manual sleep and wake | Render suspend, Fly stop, Coolify stop, DO pause | Medium-high: frees RAM on a shared cluster, so it raises density | S | Low | `paused` flag, reconciler sets replicas to 0 |
| 6 | HTTP basic auth in front of an app | Coolify, CapRover, Dokku (plugin), Northflank | Medium: protects staging and admin tools | S-M | Low | Traefik BasicAuth Middleware plus a Secret |
| 7 | Branch/PR preview apps (clone app via deploy hook, TTL) | Render, Railway, Northflank, Coolify built-in; Fly via an action | Medium-high | M-L | Medium: counts against quotas | Ephemeral app records, cleanup job |
| 8 | Log search and download | All of them keep searchable logs | Medium | M | Low | Needs retention storage |

## Later list (needs new infra or more than a week)

- **In-cluster Dockerfile builds (kaniko or BuildKit Job to GHCR).** Biggest barrier remover for users with no prebuilt image, but it uses real node CPU and disk at build time. Needs a quota design and a Chas decision (opt-in, bounded).
- **Auto-sleep and wake-on-request.** Needs a traffic signal and an activator in the request path (Knative or KEDA http-add-on), which is a new component. Manual sleep (#5) is the free first step.
- **Persistent log retention and search (#8).** Needs storage for logs. A Loki-style store won't fit the budget on the current nodes.
- **Preview apps (#7).** Build after the deploy hook (#4) lands; each preview eats app quota, so it needs a per-project cap and a TTL reaper. Likely week two.
- **Second-region backups, CDN, Google sign-in.** Already tracked in ROADMAP and QUESTIONS (waiting on Chas or credits).

## Top 5 build sketches

Build order: 4 (hook) and 5 (sleep) are small and independent; 1 and 2 share one module; 3 is the biggest single piece. One engineer can take 1+2, another 3, a third 4+5, with a frontend dev across all.

### 1. Scheduled jobs (cron)

**Outcome:** a user adds `schedule: "*/15 * * * *"` and `command: ["python", "task.py"]` to an app and gets a run history on the app page.

- **Models:** `AppJob` (app_id, name, cron, command JSON, enabled, last_run_at, last_status) and `JobRun` (job_id, started_at, finished_at, exit_code, log tail capped at 16 KiB). Alembic migration. Cap at 3 jobs per app.
- **k8s:** one `CronJob` per `AppJob` in the app's namespace, built in `app/k8s_manifests.py` next to `render_app_manifests`: same image, env (including secret refs and DB creds), securityContext, NetworkPolicy labels as the app pod. `concurrencyPolicy: Forbid`, `activeDeadlineSeconds` (default 10 min, max 1 h), `ttlSecondsAfterFinished`, `successfulJobsHistoryLimit: 3`, `backoffLimit: 0`. Resources: reuse the app's CPU/memory limits so a job can't exceed the 384 MB cap. Add `batch/cronjobs` and `jobs` to the platform's RBAC in `deploy/`.
- **Reconciler:** `app/reconciler.py` creates, patches and deletes CronJobs with the app, and copies finished Job status into `JobRun` (use the existing event path). Pause (#5) sets `suspend: true`.
- **Routes:** new `app/routers/jobs.py`: CRUD under `/apps/{id}/jobs`, `GET /jobs/{id}/runs`. Also accept `jobs:` in the YAML spec (`app/spec.py`, `app/routers/spec.py`).
- **UI:** a Jobs section on the app Settings page (list, add form with a cron preview in the user's timezone) and recent runs on the app health page. Text actions only, per the UI rules.
- **Quota:** a job pod counts toward the project's pod and CPU quota; refuse a schedule more frequent than every 5 minutes. Check `ResourceQuota` headroom so a cron can't starve the app (jobs fail and show "over quota", not evict the app).
- **Security:** commands are exec-array only (no shell unless the user writes `sh -c`), same non-root context and egress policy as the app, no extra secrets beyond the app's. Audit-log create, update and delete. Validate cron with a strict parser. Add pentest cases: cross-tenant job read/delete, namespace escape through name fields, schedule-flood DoS.
- **Tests:** pytest with the fake k8s client (manifest shape, quota refusal, ownership via real login), reconciler status copy, spec round-trip.

### 2. One-off run

**Outcome:** `picopaas run myapp -- python manage.py migrate` streams output and returns the exit code.

- **Backend:** `POST /apps/{id}/runs` with `{command: [...], timeout}` creates a k8s `Job` using the same pod template builder as #1 (factor it into one function, `build_job_pod_spec`). `GET /apps/{id}/runs/{run_id}` returns status and log tail; the CLI polls it (no websocket needed). Reuse `JobRun` with a null `job_id`.
- **Limits:** one concurrent run per app, 10 min default timeout (max 1 h), 30 runs per app per day via `app/ratelimit.py`, log tail capped and passed through `app/log_redact.py` so secret values never echo back.
- **CLI and UI:** a `run` verb in the CLI; a "Run command" text action on the app Settings page with an output pane.
- **Security:** this is remote command execution inside the tenant's own sandbox with their own env, so it adds no privilege, but it needs API-key scope checks (write scope), audit logging of the command, and the same egress policy. Pentest: reading another tenant's run id, argument injection into the Job name, run after the app is deleted.
- **Tests:** manifest, rate limit, redaction, timeout status mapping.

### 3. Outbound notifications

**Outcome:** a project owner pastes a Slack or Discord webhook URL and gets a message on deploy success, failed rollout and rollback, crash or OOM, failed backup, and job failure.

- **Models:** `NotificationTarget` (project_id, kind `slack|discord|generic`, url encrypted with Fernet, events bitmask or JSON list, enabled, last_status, last_error). `NotificationDelivery` small ring (last 20 per target) for debugging.
- **Hook points:** the places that already write `AppEvent` (restart events, rollout health-gate, backups, `app/backups.py`, `app/security_alerts.py`). Add one `notify(event)` function that enqueues rows; the scheduler (`app/scheduler.py`) sends them with a 5 s timeout and 3 retries with backoff. Never send inline in a request.
- **SSRF:** reuse the registry SSRF guard (resolve, block private, loopback, link-local, metadata IPs, re-check after redirect; disable redirects). Allow `https` only. Pin the resolved IP when connecting to defeat DNS rebinding.
- **UI:** project settings page, add/test/delete target with a "Send test message" action. Show the last delivery status. The URL is write-only after save (show only the host).
- **Security:** the URL is a secret (encrypted at rest, redacted in logs and audit). Limit 3 targets per project, 1 message per event per minute per app (dedupe) so a crash loop can't spam. Messages carry app name, event and a link only: no env, no logs.
- **Tests:** SSRF table (private IPs, redirects, rebinding via fake resolver), encryption at rest, dedupe, retry, authorization (non-owner can't read or edit targets).

### 4. Inbound deploy hook

**Outcome:** `curl -X POST https://<platform>/hooks/deploy/<token>` re-pulls the app's image (floating tag) or sets a new tag, so CI can ship with one step.

- **Models:** `deploy_hook_hash` and `deploy_hook_created_at` on `App` (store only a SHA-256 of the token; show the full URL once, rotate to replace). Migration.
- **Route:** `POST /hooks/deploy/{token}` in a new `app/routers/hooks.py`. Optional body `{"tag": "v1.2.3"}`, validated like the normal spec image field. It calls the same path as the existing restart/check-image flow (`app/routers/app_ops.py`, `app/image_check.py`) so health gates and auto-rollback still apply. Constant-time hash compare, generic 404 for unknown tokens, per-IP and per-token rate limit (`app/ratelimit.py`).
- **UI and docs:** a "Deploy hook" block on Settings with create, rotate and revoke, plus a GitHub Actions snippet in the user guide section 3 and the CLI doc.
- **Security:** token is 32 bytes random, shown once, never logged (add to `app/log_redact.py`). The tag input can't change the registry host (stay within the app's image repo) so a leaked URL can't point the app at an arbitrary image. Audit-log each trigger. Pentest: token guessing rate, tag override to another repo, replay after rotate.
- **Tests:** happy path, rotate invalidates, rate limit, image-repo lock, audit entry.

### 5. Manual sleep and wake

**Outcome:** a Sleep button on an idle app drops it to 0 pods and frees its RAM; Wake brings it back in under a minute.

- **Model:** `App.paused` (bool) and `paused_at`. Migration.
- **Reconciler:** in `app/reconciler.py` and `app/k8s_manifests.py`, render `replicas: 0` when paused and skip the health gate and "unhealthy" alerts while paused. Cron jobs (#1) get `suspend: true`. Custom domains and TLS stay in place; the edge returns a 503, so add a small "this app is asleep" page if the existing Traefik setup can serve a static one cheaply (otherwise 503 and document it).
- **Routes:** `POST /apps/{id}/sleep` and `/wake` in `app/routers/app_ops.py`. Wake re-checks quota headroom first, since the space may have been used while asleep (refuse with the neutral at-cap text if so).
- **Quota semantics:** decide with Chas whether a sleeping app still counts against the app cap (recommended: yes for the count, no for CPU/RAM quota). Volumes and databases stay (and keep billing/counting).
- **UI:** text action on app health and Settings; status chip "Asleep" in the apps table and tree.
- **Tests:** replicas rendered as 0, wake quota check, no false alerts, backups and cron behavior while paused.

## Next after these

Basic auth (#6) is the best sixth item: one Traefik Middleware per app plus a Secret holding an htpasswd line, and the UI needs a username and password pair. Then preview apps (#7) on top of the deploy hook, and the Dockerfile-build design note for Chas.
