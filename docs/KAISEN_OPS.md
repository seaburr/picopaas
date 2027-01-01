# Working across PicoPaaS and Kaisen (operations context)

Written 2026-10-30 at Chas's request so future sessions know how the two repositories fit together, how each one
ships, and the traps already found. Read this before touching anything named Kaisen. Design: `docs/design/kaisen.md`
(sections 10-11 are the latest decisions). User-facing how-to: `docs/USER_GUIDE.md` section 16.

## 1. The two repositories

| | **seaburr/picopaas** (this repo) | **seaburr/kaisen** (`~/source/kaisen`, public) |
|---|---|---|
| What it is now | The platform **and** Kaisen (Preview): API, data, UI, worker, runtime image | The **agent kit** (agents/, process/, templates/, LESSONS.md) plus the **retired standalone** Kaisen service (`service/`, `runtime/`) |
| Kaisen code | `app/kaisen/` (builder, llm, deploy, worker, settings, pushing, export, paths, redact, prompts/), `app/routers/kaisen.py`, `frontend/src/views/Kaisen*.vue`, `components/Build*.vue` | `service/kaisen/` is the old standalone app. **Do not add features there.** It is kept only as history and as the source the platform code was ported from |
| Runtime image | `images/kaisen-runtime/` → `ghcr.io/seaburr/picopaas-kaisen-runtime:<sha>` (workflow `kaisen-runtime-image.yml`, smoke-tested in CI) | `runtime/` → `ghcr.io/seaburr/kaisen-runtime` (old, used only by the standalone app) |
| Who commits | **scm-security only** (CLAUDE.md) | Same convention: scm-security commits and pushes |
| Tests | `.venv/bin/python -m pytest -q tests/` (Kaisen: `tests/test_kaisen_*.py`, helpers in `tests/kaisen_helpers.py`) | `cd service && .venv/bin/python -m pytest -q` |

When the user says "Kaisen" they mean the feature inside PicoPaaS unless they say otherwise. Kit changes (agent
definitions, process docs) go to seaburr/kaisen; product changes go here.

## 2. How Kaisen runs in production

- **API + UI** run in the platform pods (2 replicas, 384 MB). They never run model loops.
- **Agent loop** runs in Deployment `kaisen-worker` (`deploy/platform/kaisen-worker.yaml`): same platform image, command
  `worker` (Go, `server/internal/kaisen`), 1 replica, Recreate, **no service-account token**, only the `picopaas-env` keys it needs
  (`secretKeyRef`, pentest K6), egress limited to DNS, the DB, internet 443 and the Traefik pods. Leader lock: MySQL
  `GET_LOCK('picopaas-kaisen-worker')`. Liveness: a DB-free heartbeat thread touches `/tmp/kaisen-worker-heartbeat` every 30 s, but only while the
  worker's main loop has made progress within `KAISEN_HANG_SECONDS` + 120 s; the probe fails after 120 s, so a wedged worker is restarted
  about 3 min after that. `deploy.yml` waits for its rollout, so a worker that can't start fails the deploy.
- **Image pod** (uploads, shipped OFF): Deployment `kaisen-imgproc` (`deploy/platform/kaisen-imgproc.yaml`, the Python image, `python -m app.imgproc`, `KAISEN_IMGPROC_ROLE=1`, no secrets, no service-account token, ingress only from `app=picopaas` on 8080, no egress, 320 Mi / 500m). The API reaches it at `KAISEN_IMGPROC_URL` and never decodes an image itself; pod down means uploads answer 503 and nothing else breaks. `deploy.yml` applies it last and non-fatally. Per-project enabling, the kill switch, takedown and the pre-enable checklist are in `ADMIN_GUIDE.md` (Kaisen file uploads); pod checks and rollback in `OPERATIONS.md`. Design: `design/kaisen.md` section 16.
- **Hang path** (`app/kaisen/watchdog.py`, migration `*_kaisen_run_watchdog`; manual interrupt `POST /kaisen/builds/{id}/runs/{run_id}/interrupt` is capped at 3 per build per hour, then 429, because an abandoned model call still bills but is not metered). Every turn start, model response, tool call, deployer step and reviewer turn stamps `kaisen_runs.last_progress_at`. Model calls are bounded (`KAISEN_MODEL_CALL_SECONDS` idle, `KAISEN_MODEL_CALL_MAX_SECONDS` hard), tools by `KAISEN_TOOL_SECONDS`; the worker runs each step on a daemon thread and abandons it when it overruns. `sweep()` finds running runs with no stamp for `KAISEN_HANG_SECONDS` (600) and is called from the worker main loop, with the API pod's reconciler as backstop. A compare-and-swap on `(id, attempt)` bumps `attempt` (fencing: the abandoned step discards its late result), increments `hang_retries`, requeues the run and adds a closed inbox note of kind `hang`. After `KAISEN_HANG_RETRIES` (2) retries the run ends in `error` with `error_reason` `hung`; Resume retries it. Known limits: an abandoned model call may still bill tokens that are not metered; a hung tool thread is abandoned, not killed. `POST /kaisen/builds/{id}/runs/{rid}/interrupt` does the same by hand and is not counted as a retry.
- **Deploys** of built apps go through `routers/spec.deploy_spec()` **as the build's creator into the build's project**
  (same app limit, audit and 403/422 messages as any app). No PicoPaaS API key is involved.
- **Bundle download retries** for 5 minutes (`DOWNLOAD_BUDGET_S`, waits 2s doubling to 15s), so a platform deploy or node replacement no longer exits the container with code 1 (a "crashed" restart alert). Safe because Kaisen apps deploy with health checks off (no liveness probe). Takes effect after the runtime re-pin.
- **Previews** are ordinary apps running `KAISEN_RUNTIME_IMAGE`; `boot.py` downloads the build's files at boot from the
  public, single-use capability URL `GET /kaisen/bundles/{token}.tar.gz` (token passed as the app **secret**
  `KAISEN_BUNDLE_URL`, only the latest bundle stays valid), checks the sha256, installs deps and starts the app.
  `kaisen.json` `{"runtime": "static|python|node", "start", "health", "database": "mysql|postgres", "bucket": true, "volume": {"path"}, "test", "jobs": [{"name","schedule","command"}]}`; a database adds
  `DB_*`/`DATABASE_URL` refs, a bucket `S3_*`. Build secrets (names only to the model) are merged in as app secrets on every deploy. `boot.py` runs `test` before the app (result via the log snapshot).
- **Jobs, instructions, Discuss, engines (2026-12-21).** `kaisen.json` `jobs` are validated by `app/jobs.validate_declared` and synced by `deploy_build` onto `AppJob` rows with `source='kaisen'` (a user job of the same name refuses the deploy; only kaisen-owned rows are removed). Project instructions (project settings) and build notes (`PUT /kaisen/builds/{id}/instructions`) are separate system blocks after the platform prompt, each capped at `KAISEN_INSTRUCTIONS_MAX`. `POST .../feedback` with `mode: "discuss"` runs a read-only, `KAISEN_DISCUSS_MAX_TURNS`-turn run. The builder prompt is filled per run from `db_placement.engines_with_server` (the worker passes it; the text is fixed for the whole run so prompt caching holds) and the deploy tells a build that asks for a missing PostgreSQL to switch to `mysql` while no database exists. Prompt sections cover email via an HTTPS API (`EMAIL_API_KEY`, `EMAIL_FROM` build secrets), CMS, search, i18n and WebSocket guidance.
- **Served headers (P1b):** the runtime sends `X-Content-Type-Options: nosniff` on every response; files under `uploads/` get a fixed image Content-Type and a strict CSP (SVG: `default-src 'none'; style-src 'unsafe-inline'; img-src data:; sandbox`), and `uploads/` has no directory listing. When the site is served from `public/`, `/uploads/` is mapped to the verified `<project root>/uploads/` (it wins over an agent-written `public/uploads/`, whose files still get the CSP). Server apps (python/node) serve `uploads/` themselves; the builder prompt says so. If the bundle has `.kaisen-uploads.json`, boot checks every upload against it (listed, sha256, size, extension) and refuses to start on a mismatch. Takes effect only after the runtime re-pin.
- **Package steward** (`app/kaisen/packages.py`, registry client `app/kaisen/pkgindex.py`, prompt `prompts/packages.md`; per-project setting `package_steward`, default on; migration `b3c8e5a1d7f4`). Finish order in `builder._finish_rounds`: **steward, its one fix round (the builder answers with `finish.package_response`), then the reviewer** (if on), so the reviewer sees the upgraded files. One steward pass per run, iterate runs included; the reviewer's fix round does not trigger another steward pass. It runs on the **reviewer model setting** (`reviewer_model`) with read-only file tools plus `latest_versions`, is metered like any call (run, day, build and member caps; a cap reached mid-pass makes the result `skipped`, the run does not fail), and stores its result under `run.review["packages"]` (shown as `run.packages`). Nothing to check (no `package.json`/`requirements*.txt`/`pyproject.toml` dependency and no versioned CDN tag) means no model call. Tunables are constants `KAISEN_PACKAGES_*` in `app/config.py`, not env vars (turns, findings, batch and per-pass lookups, timeouts, response byte cap, cache seconds, the two registry URLs and the CDN host list), plus `KAISEN_RUNTIME_NODE_MAJOR` / `_DEBIAN` / `_PYTHON`, which must follow `images/kaisen-runtime/Dockerfile` (a test fails when they drift). **Network:** the worker, not the model, fetches `https://registry.npmjs.org/` and `https://pypi.org/pypi/` only (fixed hosts, no redirects, byte and time caps), through the worker's existing internet-443 egress rule, so there is **no NetworkPolicy change**. A lookup is allowed only for names that occur in the project's dependency files (K117), and the finding sentence is written by the platform from registry data, not by the model (K118/K119). A version named in the request wins (`packages.names_version`, deterministic, not the model): an `outdated` finding whose package name and current numeric version both appear within 60 characters (or on one line) of each other in `build.brief` plus the `<feedback>` of the run's first message goes to `requested` instead of `findings`; project files and the previous summary never reach that text. **No runtime image change, so no re-pin**; it ships with the platform image.
- **App foundation** (`app/kaisen/appfoundation.py`, library in `app/kaisen/foundation/python/foundation/`, design `design/kaisen-foundation.md`). `kaisen.json` key `foundation` (Python runtime plus a database or volume) makes the platform write `foundation/` and `.kaisen-foundation.json` into the project from hashes computed at import; the model can't write them. Reserved paths (`foundation/**`, root `foundation.py`/`.pyc`/`.so`/`.pyd`, the lock file) are enforced at storage level (builder write/edit/delete, snapshot restore, fork), and a restore of an older version is refused. Two generated passwords live as `KaisenSecret` rows under reserved names `KAISEN_ADMIN_PASSWORD` (the human's first sign-in, revealed to the creator via `GET .../foundation-admin`) and `KAISEN_FOUNDATION_TEST_PASSWORD` (the `fd-platform-test` account behind `http_request` `as_admin`); `buildsecrets` hides both, and both are redacted everywhere. Deploy passes them as app secrets (the test one is dropped once the build used web access) plus `FOUNDATION_TRUSTED_PROXIES=1`. Foundation builds get `KAISEN_MAX_STEPS_PER_RUN_FOUNDATION` (6) steps per run; downloads and pushes add `FOUNDATION-DEPLOY.md`. **No runtime re-pin**; it ships with the platform image. **Boot check (F3):** deploys of foundation builds set app env `KAISEN_FOUNDATION_SHA256` (owned `KAISEN_` name, rewritten every deploy) = sha256 of the lock the platform generated from its own copy; `boot.py` then refuses to start unless `.kaisen-foundation.json` hashes to it, every listed file matches, and `foundation/` has no extra files (any case variant, no root `foundation.py`). Needs a runtime re-pin; older runtimes ignore the env.
- **Moving out** (`server/internal/kaisen/moving.go`, `app/kaisen/moving.py`, design `design/kaisen-moving-out.md`). A build with status `moved` is read-only and keeps `app_id`; its app has no `kaisen_build_id` and is an ordinary one. A deleted build whose app stays keeps `app_id` and its bundles too, because the app downloads its code at each start; the reconciler removes them when that app is torn down.
- **Gates**: env `KAISEN_ENABLED` (default on) **and** admin setting `kaisen_enabled`; `features.kaisen` in `/auth/me`.
- **Logs**: the worker never reads pods. The reconciler (API pod) snapshots a redacted 100-line/8 KB tail of each preview whose build has an active run into table `kaisen_preview_logs` (`app/kaisen/logs.py`, hook in `reconcile_all`); `deploy_preview` reads that row, so output can be one reconcile tick old. The same snapshot carries the test markers.
- **Migrations** (2026-10-30): four new files under `alembic/versions/` named `*_kaisen_preview_logs`, `*_kaisen_web_access_suggestions`, `*_kaisen_member_limits_secrets`, `*_kaisen_reviewer_tests` (single head: the reviewer_tests one; check with `alembic heads`). The API pods apply them on start (`entrypoint.sh` runs `alembic upgrade head` before uvicorn, so a bad migration fails the rollout); app/main.py itself does not run them.

## 3. Shipping changes

1. Dev agents change code/tests/docs, add ledger lines, **don't commit**. Run the Kaisen tests and, before a push, the full
   suite (about 1909 tests, ~6.5 min) plus `cd frontend && npm run typecheck && npm run build`.
2. scm-security commits (gitleaks on every staged chunk; **never** allowlist: change fixture values instead, e.g.
   `not-the-anthropic-key`; `fixture-anthropic-key-1234` tripped `generic-api-key`), pushes, and watches **CI, image,
   deploy** (and `kaisen-runtime-image` when `images/kaisen-runtime/` changed). `deploy` runs after both `image` and `CI`
   and rolls out only when both are green for main's current tip (an older commit never deploys over a newer one), so a
   push reaches prod about 20 minutes later. A manual `deploy` dispatch skips that check.
3. **Runtime image changes** need a re-pin: after `kaisen-runtime-image` publishes, run `bootstrap.yml` with input
   `kaisen_runtime_image_digest=sha256:...` (it writes `KAISEN_RUNTIME_IMAGE` into `picopaas-env`). A bootstrap run
   **needs Chas's approval** (QUESTIONS.md). Leaving `backup_image_digest` empty re-pins the backup image to `:latest` too.
   Current pin (2026-12-21, bootstrap run 50789073959, approved by Chas): `picopaas-kaisen-runtime@sha256:2b06ce2a9885f1482f0de82013f985b7714cf14403f4dff10fb9b3246659af09` (2be9153: foundation boot check, K214). Previous (2026-11-29, run 46303625406): `sha256:7e5f9866e803fc2d897b3140633a50c802267604610db3dd09eca2aa0c67d3be` (b879401: platform log format, K176 scrub cap). Previous: `sha256:d77df75efb3f177bb72aa543899cf07a43ff21aa31ee3f804092fce54151ec00` (8e09a9b, run 46264883636: browser errors reporter, K167 drain cap). Backup image re-pinned 2026-11-30 (bootstrap run 46336025836, approved by Chas, runtime unchanged) at `picopaas-backup@sha256:da6f3e2fd9ce0719bd47742c42b174498d1024cba77026b3d0a53cb43da896a6` (df009c3: K179 snapshot-id precheck, keep-last 3, PICOPAAS_FORGOTTEN marker). Previous backup pin: `sha256:16dc99a34da2df7f08a7e072c1db6e152a288ca9993a88d37acd311b3ef656e4` (b879401, run 46303625406). Rollback: bootstrap with the current runtime digest and the previous backup digest.
   Dependabot (Mondays) opens base-image PRs for `images/kaisen-runtime/`. A merged one publishes a new image but
   changes nothing live until this re-pin, so batch them and ask Chas for one re-pin at a time.
4. Existing built apps pick up deploy-time changes (e.g. the bundle-URL-as-secret fix) only on their next deploy
   ("Deploy now" / `POST /kaisen/builds/{id}/deploy`; same hostname, ~1 min restart). Ask before redeploying Chas's apps.
5. Security changes to Kaisen get a security-reviewer pass (docs/PENTEST.md has K1-K11 and the final pass). UI changes get
   a ui-ux-designer browser check that **measures page widths against Account/App settings** (a narrow settings page
   slipped through once).

## 4. Accounts and live objects

- `~/.picopaas-e2e.env`: `E2E_ADMIN_TOKEN` = **Chas's own account** (read-mostly; don't spend his Anthropic key or touch his
  builds without asking), `E2E_USER_TOKEN` = test user (app limit 4), Ghost blog creds for release-blogger.
- `~/.kaisen-test.env`: URL + admin password of the **retired standalone** Kaisen instance (app `kaisen` on the test user,
  https://grand-pony-a4bhrvh.picopaas.xyz) and its two previews. Chas agreed to delete them once the built-in version
  works; **ask before deleting** (QUESTIONS.md).
- Chas's live demo objects (project **Demo**, id 31, limit 3): build 1 "weather" → app 184, build 2 "Fancy Docs" → app 185.
  Project Kaisen settings there: Claude Haiku 5.5, effort medium, caps $2 run / $8 day / $30 build.
- Demo recipe: the one-shot "Fancy Docs" rebuild command (curl + jq, ~5 min, ~$0.05 on Haiku) is in the chat history
  of 2026-10-30 and the brief is the first starter in USER_GUIDE section 16. Take the previous demo app offline first or
  the Demo project's 3-app limit blocks the deploy; a build named like an existing app can't deploy (409).

## 5. Traps already found

- The PicoPaaS API is at the **root** (`/auth/me`, `/apps/spec`, `/kaisen/...`), not `/api/...`.
- Tenant pods can reach `*.picopaas.xyz` only because of NetworkPolicy `allow-egress-ingress` (LB IP is short-circuited to
  Traefik's private pod IPs). Don't remove it.
- zsh `echo "$json"` expands `\n` and corrupts JSON: use `printf '%s'` or Python.
- Headless Chrome screenshots at 390 px crop a wider layout; use device emulation (ui-ux-designer does) before calling
  something a mobile bug.
- MySQL `DATETIME` has no fractions and `UPDATE` returns changed (not matched) rows unless `CLIENT.FOUND_ROWS` is set
  (lease CAS bug class).
- Anthropic: Opus 5.5 / Sonnet 5.5 reject forced `tool_choice` and `thinking: disabled`; verify model support before
  adding server tools (web access, design section 11, is built; all three KAISEN_PRICES models support the web tools).
- Wording Chas set: "Kaisen is in preview", badge "Built with Kaisen · Preview", success text "Key valid. Selected model
  available."; never compare PicoPaaS to Heroku.

## 6. Where we left off (2026-11-03)

Shipped and live: Kaisen in PicoPaaS with per-build output, generated tests, reviewer, web access, PostgreSQL, bucket and
volume previews, build secrets, member limits, and the hang watchdog (automatic retry plus a manual **Interrupt and retry**,
limited to 3 per build per hour). Open: residual unmetered spend from abandoned model calls and auto-retries (see
`QUESTIONS.md`), and the pentest LOWs in `PENTEST.md`. For the current state read "Now / Next" in `LEDGER.md`; for the
runtime image pin see `OPERATIONS.md`.

## 7. Eval (manual, never in CI)

`scripts/kaisen_eval.py` builds the briefs in `scripts/kaisen_eval_briefs.json` (the five USER_GUIDE starters plus a kanban board, a notes app with uploads and the large Small CRM) through the public API, polls each build (answers one `ask_human` with "Decide yourself and note the assumption.", resumes a stop once), runs the briefs' HTTP checks against the preview and prints a markdown table (design s14 columns plus totals). It deletes builds and previews afterwards unless `--keep`. Run it against a **test account's own project** with that account's API token, never Chas's token and never project Demo (id 31) unless Chas asks. It spends real money on that project's Anthropic key (about $0.02-$0.10 per starter on Haiku, more for the two harder briefs), so keep `--max-usd` low (default 1.00; it stops starting new briefs once reached). No CI job runs it.

```bash
export E2E_USER_TOKEN=...   # test-account API key, never echoed
python scripts/kaisen_eval.py --project-id <id> --briefs "Habit tracker,Recipe scaler" --max-usd 0.50 --out /tmp/eval.md
```

Data-collection run (what to use when the eval will not be repeated soon):

```bash
python scripts/kaisen_eval.py --project-id <id> --briefs "habit-tracker,recipe-scaler" --model <model> --effort <effort> \
  --scratch-dir <scratch> --max-usd 2 --out <scratch>/eval.md
```

- `--briefs` takes a comma list of names or slugs, run in the order given.
- `--model` / `--effort`: GETs then PUTs `/projects/{id}/kaisen`, remembers the previous values and restores them in a `finally` (a failed restore is logged and makes the exit code 1). The model is recorded in every row.
- `--data-dir DIR` (default `<scratch-dir>/eval-data/<timestamp>`, `eval-data/` is gitignored): per brief `<slug>/detail.json` (final build detail with run transcripts, tests, review, spend, app), `code.tar.gz` (download route), `run-<id>-diff.json` (runs with `has_diff`; a 404 is tolerated), `checks.json` (request, status, body snippet up to 2 KB, pass/fail, attempts), `poll.jsonl` (t, status, step, last_tool, cost, context_resets per poll); top level `summary.json` and `summary.md`. Data is saved before the build is deleted; `--keep` skips the delete only.
- Metrics come from the transcripts (`[call] name {json}` and `[result] ...` lines, paired in order) and the tarball: tool calls by name, write-check WARNINGs, deploy_preview NOT OK, http_request status spread, repeat-detector / max_tokens / turn-limit stops, context resets, time to first `deploy_preview` OK (poll resolution, so +-`POLL_SECONDS`), per-run durations, PLAN.md ticked/unticked, file count and bytes, tests/README, Dockerfile `USER`, `kaisen.json`. They appear in a second "Behaviour" table in the output and in `summary.json`.
- **Settle** (`--settle-seconds`, default 300): after a build is `done` the post-finish redeploy may still be starting and the test result not final. Before the checks and the saved detail, the script polls build detail until `app.status == "running"` and the test is final (`pass`/`fail`/`timeout`, or nothing declared: `tests` null and no `test` in `kaisen.json`, fetched from the tarball). Settle time and whether it settled go in `row.settle`, the Behaviour table and, if not settled, a "not settled" note; the checks run anyway.
- **Flows**: a brief may define an ordered `flow` (steps like checks, sharing one cookie jar, counted in the Checks column). `{user}`/`{password}` (random `eval-<hex>`) and values captured with `"capture": {"var": "jsonkey"}` are substituted into path, body and `expect_contains`; `"csv"` sends a `text/csv` body; `"fresh": true` drops the cookies first (a new visitor). Flow POSTs are not retried. Briefs carry an optional integer `version` (Kanban board is 2 since the auth endpoints were added to its text; Small CRM, PostgreSQL, is the large eighth brief).
- Feature-verification metrics: distinct `http_request` paths per method, requests that carried a session (Cookie/Authorization header, or any request after a result showing `Set-Cookie`), and "PLAN gate hits" (transcript occurrences of "PLAN.md still has"). Note the http_request result shows only HTTP code, content-type and location, so a builder cannot see a `Set-Cookie`; "Authed reqs" is therefore mostly the Cookie header it sets by hand.
- The token is never written: only API response bodies are saved (never request headers) and any occurrence of the token in a file is replaced by `[redacted]`.

The logic is unit-tested with `httpx.MockTransport` in `tests/test_kaisen_eval_script.py`.

## Evals (manual, run sparingly)
`scripts/kaisen_eval.py` builds real apps on a metered Anthropic key (the eval project 37 uses the test user's key).
Chas (2026-10-31): run it **only after big harness changes or a new model release**, never per change and never in
CI. A full run on Haiku costs about $0.20-0.30; Sonnet several times that. Keep dated data in `eval-data/` (gitignored)
and summarise findings in the ledger and devlog. Default model for new projects is Haiku (Chas, 2026-10-31).



## Sensitive-path and credential guards (2026-11-04)

The preview runtime (`images/kaisen-runtime/boot.py`) answers 404 for dotfiles (except `.well-known/`), `.env*`, `.git/`, keys and keystores, databases, dumps, backups, logs, server source (`php py rb sh ...`), `kaisen.json`, `docker-compose*`, `secrets.*`, `credentials*`, `wp-config.php*`, and all directory listings; with no `public/` it also blocks archives and `config.*`. The builder refuses to write such files and credential-looking content; uploads are scanned the same way. Full list and rationale: docs/design/kaisen.md 16.10. If a legitimate site breaks (e.g. a `.py` file meant for download in `public/`), the fix is renaming the file, not loosening the list.

Limits and open items: server runtimes (python/node) bypass the static handler, so only the builder's "serve one static folder" rule and the platform-wide sensitive-path block protect them (K90, accepted). GitHub push skips `.env*` and key files from legacy builds and names them in the job message (K91). The secret scan covers builder writes, uploads and descriptions: provider tokens (Anthropic, OpenAI-style, PicoPaaS, GitHub, AWS, Slack, Stripe live, Google, DigitalOcean), private-key headers, JWTs, `scheme://user:password@host` URLs and quoted password/secret/token/key assignments (K89). The runtime also answers 404 for a `%00` path (K87), and in whole-repo mode only data-format `config.*`/`settings.*` files are blocked, not `config.js` (K88). **Status (checked 2026-11-16): live.** The guards commit 80096b5 is an ancestor of the pinned runtime 99f80dd (re-pin 2026-11-08), so previews deployed since then have them; an older preview gets them on its next deploy.

## Browser errors (2026-11-29)
Optional and off by default: `projects.kaisen_browser_errors_enabled` (admin, `PUT /admin/projects/{id}/features`) plus the per-build opt-in `kaisen_builds.browser_errors`. Static previews only. New runtime env: `KAISEN_BROWSER_ERRORS=1` and the per-deploy secret `KAISEN_BROWSER_ERRORS_TOKEN` (set by `deploy.spec_yaml`/`deploy_build`; owned `KAISEN_` names, rewritten each deploy). New runtime paths: `/__kaisen/report.js`, `POST /__kaisen/report`, `GET /__kaisen/errors` (bearer token, 404 otherwise); they shadow tenant files while on. **A runtime image re-pin is required** (boot.py changed); until then builds that opt in get "could not be read" from `deploy_preview`. Design: docs/design/kaisen.md section 18.

## Models and preserved thinking (2026-12-23)
- Models: Haiku 5.5 (default), Sonnet 5.6, Opus 5.6 (`config.KAISEN_SELECTABLE_MODELS`, used by the picker and PUT validation;
  5.5 Sonnet/Opus give 422). 2026-12-23, Chas approved after a live test in project 31 (builds, guidance-edit retry,
  5.5/5.6 switch, elision all clean): 5.5 Sonnet/Opus are replaced by 5.6 at the same price; Haiku has no 5.6. `KAISEN_PRICES`
  keeps the 5.5 entries so past events, spend views and in-flight runs still meter. Stored 5.5 values read as their 5.6
  successor (`KAISEN_MODEL_SUCCESSORS`, `settings.effective_model`), and migration `b4e8c1d7a3f9` rewrote
  `kaisen_settings.model` / `reviewer_model` (events keep the old names). Runs whose messages carry a 5.5 tag get one
  `model` checkpoint (fresh view); no 400 path. Kaisen never
  sends `thinking` or a forced `tool_choice`; effort is always set explicitly.
- Newer models bind thinking blocks to the exact prefix (system, tools, earlier messages) and to the model that wrote them.
  So: old tool results are elided (`prepare_messages`), and when that happens the outgoing request drops all thinking blocks
  (`llm.strip_thinking`); a 400 about a thinking signature (guidance or tool set changed mid-run) is retried once without them;
  a model change mid-run inserts a `model` checkpoint (assistant turns carry a `model` tag, stripped by `model_view`).
- `schema_enforcement_failed` stops the run with a clear error (Resume retries); reviewer and package steward skip.
