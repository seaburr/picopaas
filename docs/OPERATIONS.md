# Operations

Generic administration: [ADMIN_GUIDE.md](ADMIN_GUIDE.md). This instance's runbooks, keys, DR and accepted risks: [deployment/](deployment/README.md). Admin routes: [API.md](API.md).

## Restoring the platform database

The platform DB is backed up daily into restic repo `s3:<endpoint>/<BACKUP_BUCKET>/<BACKUP_PREFIX>platform/db` (app/platform_backup.py; Admin > Health > Backups). You need the backup bucket key (GitHub secret `BACKUP_*` / the `picopaas` Secret) and the repo password: the Fernet-decrypted value of `platform_settings.platform_backup_repo_password`. That row disappears with the platform DB, so store the password outside the database (a password manager) once: read it while the platform is up with `python -c "from app import crypto; ..."` against that row.

1. Stop writers: `kubectl -n picopaas-system scale deployment/picopaas --replicas=0`.
2. From a machine with `restic` and `mariadb`: `export AWS_ACCESS_KEY_ID=... AWS_SECRET_ACCESS_KEY=... RESTIC_REPOSITORY=s3:<endpoint>/<bucket>/<prefix>platform/db RESTIC_PASSWORD=...`; `restic snapshots` and pick one (`latest` is fine).
3. `restic dump latest db.sql > platform.sql` (the dump is stored as one plain SQL file named `db.sql`; confirm with `restic ls latest`).
   - **Alternative source: a downloaded backup.** If you downloaded a backup in Admin > Health > Backups (see ADMIN_GUIDE "Download a platform backup"), you need no bucket key, repository password or `restic`: run `gunzip -c picopaas-platform-db-<date>.sql.gz > platform.sql` and continue at step 4. The file is the repository's `db.sql` dump, gzipped. This path hasn't been drilled end to end; verify the loaded database (step 6) before you rely on it. The file holds password hashes and encrypted secrets, so delete it afterwards. The prepared copy on the platform is removed after about an hour: download ahead of time and keep it safe, because if the platform database is gone, the Download button is gone with it.
4. Load into an empty database (create a fresh one rather than overwriting a live one): `mariadb -h <host> -P <port> -u <admin> -p --ssl-ca=ca.pem <dbname> < platform.sql`.
5. Point `DATABASE_URL` at it if it's a new database, then scale the deployment back up. The `migrate` init container brings a dump that predates the newest migration up to date, if it's from 0.14.0 or later. For an older dump, run `alembic upgrade head` from this repo first.
6. Check login, Admin > Health, and that tenant apps still reconcile. Backups of tenant apps are unaffected (their repos are separate).

## Tearing down / restoring managed PostgreSQL

Torn down 2026-11-10 to save $15.15/mo (request 0006; Chas approved in writing). `infra/variables.tf` defaults `use_managed_postgres = false`. Run in this order; don't skip (c) or app startup re-inserts `primary-pg`:

1. **Code first.** Push app code that rejects PG deploys when no PG server exists and adds `DELETE /admin/db-servers/{id}`.
2. **Terraform.** Plan only: `gh workflow run terraform.yml -f apply=false`, then read the plan in the run log. Expected, exactly: destroy `digitalocean_database_cluster.postgres[0]` and `digitalocean_database_firewall.postgres[0]`; the `digitalocean_database_ca` data source and outputs just disappear; nothing else (anything touching MySQL, DOKS, Spaces or DNS: stop). Then apply: `gh workflow run terraform.yml -f apply=true`. (Workflow input `apply` is a boolean, default true; unticked = plan only.) Check TFC workspace `seaburr/picopaas` has no variable `use_managed_postgres=true` (it would override the default; none is set in the workflow or repo).
3. **Bootstrap.** `gh workflow run bootstrap.yml` (no inputs needed). It logs "managed PostgreSQL ... not found; skipping BOOTSTRAP_PG_*" and writes empty `BOOTSTRAP_PG_HOST/USER/PASSWORD` into `picopaas-env` (then restart/roll out the platform if it doesn't pick them up on its own). `PG_EGRESS_CIDR` stays (set to the VPC CIDR); the backup NetworkPolicy egress rule to it (`deploy/platform/backup.yaml`) is harmless (the VPC range is already allowed for MySQL) and stays so bringing PG back needs no manifest change.
4. **Remove the row.** `DELETE /admin/db-servers/{id}` for `primary-pg` (admin API; 0 databases in use).
5. **Verify.** `doctl databases list` shows no `picopaas-pg-nyc3` (only the MySQL cluster), and the DO billing page stops accruing it.

Rollback (bring it back): set `use_managed_postgres = true`, plan then apply the `terraform` workflow, run `bootstrap`; the app re-registers `primary-pg` from `BOOTSTRAP_PG_*`. The destroyed cluster's data can't be restored.

## Ghost log noise: IMAGE_SIZE_URL

Ghost 6.72 and 6.75 (blog apps on `picopaas-example-ghost6`) log `IMAGE_SIZE_URL` with "non-permitted private IP block" on renders when the site icon lives on Spaces. Pages still render (150 to 330 ms in Ghost's own log, 2026-11-05), so it's noise, not an outage. The cause isn't investigated. Don't confuse it with the 5 s self-fetch delay when no icon is set. Details: `examples/ghost/README.md`.

## Re-pin the backup image after K247

The backup image now builds restic 0.20.0 and s5cmd 2.3.0 from source with Go 1.27.5 (`images/backup/Dockerfile`; tags pinned by commit SHA, restic also with x/net v0.64.0), so CI's trivy scan needs no skips for it. The digest is only known after CI publishes, so after scm-security pushes:

1. Wait for the `backup-image` workflow on that commit (its smoke test runs a real backup + restore against MySQL 8.4 and PostgreSQL 17) and read the digest: `gh run view <id> --log | grep digest`, or `docker buildx imagetools inspect ghcr.io/seaburr/picopaas-backup:latest`.
2. Note the current pins first (`kubectl -n picopaas get cm picopaas-env -o jsonpath='{.data.BACKUP_IMAGE}'` and `KAISEN_RUNTIME_IMAGE`): the previous backup digest is the rollback target.
3. With Chas's approval run `gh workflow run bootstrap.yml -f backup_image_digest=sha256:<new> -f kaisen_runtime_image_digest=sha256:<current runtime pin>` (the runtime digest must be passed too, else it follows `:latest`).
4. qa-tester then runs a live backup and restore on a throwaway app (db, plus bucket if it has one) and a platform-DB backup; restic 0.20.0 reads repos made by 0.19.1 (checked locally), so existing snapshots stay restorable.

Done 2026-12-23 (bootstrap run 51346576757, platform c250477): backup `sha256:cca57ac1918acb78abf5fb44247d73abc4d9f120b892f674a579b9be937cd2d6`, Kaisen runtime `sha256:3eea2549bab67a4a26082ae7dbb6c40756dccf61d73a8dc3a7a3cddb1875ec4c`; live backup + restore drill passed on a throwaway app. Previous pins (rollback targets): backup `sha256:6537bee8eae184a7598d2a3aa51fd2befa7870f13bc310405575bbbb7721a3f8`, runtime `sha256:2b06ce2a9885f1482f0de82013f985b7714cf14403f4dff10fb9b3246659af09` (seen on a preview built just before the worker restart). bootstrap.yml now also restarts `kaisen-worker`, which reads the runtime pin only at start.

Rollback: re-run bootstrap with the previous backup digest and the same runtime digest. Repos written by 0.20.0 stay readable by 0.19.1 (checked locally with `restic check`).

## Backups stuck or leaving leftovers

The leader sweeps every 10 minutes (`app/backup_sweeper.py`): see `sweeper` in `GET /admin/health/backups` (`last_run_at`, `cleaned`, `errors`, `orphan_repos`) and the `backup.orphan_cleaned` audit rows. A run stuck `running` past its deadline, an orphan `bk-*` Job/Secret in `picopaas-backup` or `app-*`, or a stale restic lock clears within one sweep; if `errors` isn't empty or `last_run_at` is old, check that the leader runs with `RECONCILER_ENABLED=1` and the backup key can list the bucket. `orphan_repos` are repo prefixes with no app config: inspect, never delete automatically. MODE=backup runs `restic unlock` (stale locks only, never `--remove-all`) before its retention step, and a failed `forget --prune` reports one fixed reason (`repository locked`, `access denied`, `connection failed`, `repository not found`, `out of space` or `other`, never restic's own text): `retention cleanup failed: repository locked`; the platform then queues a MODE=prune follow-up. A lock from a live or recently killed Job on another host isn't stale for 30 minutes, so that follow-up may need one more hourly retry. This needs the backup image republished and `BACKUP_IMAGE` re-pinned (bootstrap.yml with `backup_image_digest` AND `kaisen_runtime_image_digest` set to the current pins, else the runtime pin follows `:latest`). Re-pinned 2026-11-07 (bootstrap run 42373455404) to `picopaas-backup@sha256:6537bee8eae184a7598d2a3aa51fd2befa7870f13bc310405575bbbb7721a3f8`, built from 51866c1; the runtime pin was passed explicitly and stayed at `sha256:3f6ee178…`. Rollback: re-run bootstrap with the previous backup digest `sha256:bc6ebfca524f2b7a149e3c160b8b63d5b9030f1a7e75bb90eb6587fe36bfd694` and the same runtime digest.

## Abuse contact (production)

The abuse address is the `abuse_contact_email` platform setting (Admin > Settings), empty by default. Production's value is `abuse@picopaas.xyz`; set it there once after deploy, and keep that mailbox forwarding (Porkbun). Until it is set, no footer, page or `/.well-known/security.txt` shows an address.

Search indexing is the `public_pages_indexable` platform setting (Admin > Settings), off by default. Production has it ON; set it once after deploying this change. Check `https://picopaas.xyz/robots.txt`, `/sitemap.xml` and `/llms.txt` afterwards (they redirect to the platform host while it's off), then submit the sitemap in Google Search Console and Bing Webmaster Tools. Set `BLOG_URL` (env) to list the blog in `llms.txt` and the sitemap.

## Abuse signals (outbound flows)

`ABUSE_FLOWS_ENABLED=1` (set in `deploy/platform/deployment.yaml`; needs `RECONCILER_ENABLED=1`). The leader replica runs
one background thread that follows `hubble-relay.kube-system.svc:80` (`ABUSE_FLOWS_RELAY_ADDR`, plaintext gRPC
`GetFlows` with `follow=true`) and aggregates egress flows from `app-*` namespaces in memory; the 5-minute
`abuse_flows` job evaluates them (no relay call in the job). Polling does not work: the relay's ring buffer holds about
90 seconds on a busy node. Check health in **Admin > Abuse** (`GET /admin/abuse/summary`, `flow_stream`: `up`,
`last_flow_at`, `flows_seen`; per replica, only the leader streams) and the log line `abuse flows: stream up=<bool>, N flows
seen since last run, M namespaces, K alerts` (every 5 minutes).

Relay down runbook: the stream logs one warning per outage ("abuse flows: stream unavailable") and reconnects with capped
exponential backoff (1 s up to 60 s, with jitter); recovery logs "stream reachable again". No alert is raised for a down
relay, and counts from before the outage stay in the 10-minute window. When `up=False` persists, check
`kubectl -n kube-system get deploy hubble-relay` and its logs, and that the Cilium agents' Hubble is enabled; restart the
relay if needed. After a leader change the new leader starts a fresh, empty window, so scans split across the handover can
be missed for up to ten minutes. Memory: bounded per namespace (`ABUSE_FLOWS_CAP_FACTOR`) and in namespaces
(`ABUSE_FLOWS_MAX_NAMESPACES`).

## Abuse signals (traffic sampling)

`image_denylist` and `cpu_pinned` alerts need nothing extra. `proxy_traffic` and `high_throughput` need
`ABUSE_TRAFFIC_ENABLED=1` (default off): the leader reads `GET https://<node InternalIP>:10250/stats/summary` on every
node with the platform ServiceAccount token every `SECURITY_ALERT_POLL_SECONDS` and stores cumulative rx/tx per app in
`app_traffic_samples` (kept `ABUSE_TRAFFIC_RETENTION_H` hours). The kubelet authorizes that as `get nodes/stats`, which
`deploy/platform/rbac.yaml` grants (read-only stats; deliberately not `nodes/proxy`, which can reach kubelet exec). The
picopaas-system namespace has no egress policy, so no NetworkPolicy change is needed. The kubelet certificate is checked
against the cluster CA; set `ABUSE_KUBELET_TLS_VERIFY=0` only if your nodes' serving certs aren't signed by it. If any
node can't be read the cycle stores nothing (logged as "abuse traffic sampling failed"). Thresholds: `ABUSE_*` in
`app/config.py`; rules: Admin guide, Security alerts.

## Kaisen runtime image and worker

- **Runtime image**: `images/kaisen-runtime/` (Dockerfile, `boot.py`, `smoke-local.sh` for a real project bundle, `ci-smoke.sh` for CI). `.github/workflows/kaisen-runtime-image.yml` builds on changes to that folder (or by hand), smoke-tests a static bundle served from the runner (expects HTTP 200), and pushes `ghcr.io/seaburr/picopaas-kaisen-runtime:<sha>` and `:latest`. One-time: make the package Public (GitHub > Packages > picopaas-kaisen-runtime).
- **Re-pin** (after every republish you want live; the platform reads `KAISEN_RUNTIME_IMAGE` from `picopaas-env`, digest-pinned like `BACKUP_IMAGE`): run the `bootstrap` workflow (optional input `kaisen_runtime_image_digest`, else it resolves `:latest`). Bootstrap needs Chas's approval. If the package doesn't exist yet the run warns and leaves `KAISEN_RUNTIME_IMAGE` empty (Kaisen deploys stay off). Existing preview apps keep their old image until redeployed.
- **Worker** `kaisen-worker` (`deploy/platform/kaisen-worker.yaml`, applied by `deploy.yml` with every platform image): 1 replica, `Recreate`, 50m/128Mi requests, 250m/384Mi limits; same image and `picopaas-env` as the API pods but `KAISEN_WORKER=1`, `RECONCILER_ENABLED=0`; no Service/Ingress; own ServiceAccount with no token. Egress NetworkPolicy `kaisen-worker-egress`: DNS, managed DB CIDR (3306/25060), internet 443 (private ranges excluded), Traefik pods (probes of the public URL). If a call is blocked, add the narrowest rule there.
- **API pods CPU limit**: `deploy/platform/deployment.yaml` limit is 1000m (was 250m; request stays 50m, memory 192Mi/384Mi unchanged). Why: 2026-12-22 SRE saw CFS throttling in 9-23% of periods at 250m (idle burn ~46m/pod, ~64 ms CPU per /apps/{id}) while the node sat at 19% CPU. Rollback: set `cpu: 250m` back and push (or `kubectl -n picopaas-system set resources deployment/picopaas --limits=cpu=250m`; the next deploy overwrites it).
- **Heartbeat contract**: a DB-free heartbeat thread touches `/tmp/kaisen-worker-heartbeat` every 30 s, but only while the worker's main loop has made progress within `KAISEN_HANG_SECONDS` + 120 s (see `KAISEN_OPS.md` section 2); the liveness probe restarts the pod when the file is missing or older than 120 s (first check after 90 s).
- **Rollback**: `kubectl -n picopaas-system scale deployment/kaisen-worker --replicas=0` (builds pause, API unaffected) or delete the Deployment/NetworkPolicy; revert the commit to stop `deploy.yml` re-creating it.

## Kaisen worker

Image and manifest details: "Kaisen runtime image and worker" above.

- **Heartbeat.** `KAISEN_HEARTBEAT_FILE` (default `/tmp/kaisen-worker-heartbeat`); contract above. The watchdog interrupts and retries a hung run first (`KAISEN_OPS.md` section 2).
- **Logs.** `kubectl -n picopaas-system logs deploy/kaisen-worker`: no keys or tokens.
- **Lease.** One worker at a time holds the MySQL lock `picopaas-kaisen-worker`. If a build sits in `queued`, check that the pod is Ready and holds the lease (the log says "the worker is running").
- **Restart.** `kubectl -n picopaas-system rollout restart deployment/kaisen-worker`. A step in flight is picked up again; a run left `running` is retried.
- **Pause.** Scale to 0 (Rollback above); builds stay queued.
- **Logs for the builder.** The reconciler snapshots a redacted tail of each preview's logs for `deploy_preview` (up to one reconcile tick old); the worker never reads pods.

## Custom 503 page (platform down)

When the API has no ready pods, Traefik's bare "no available server" is replaced: the `errors` middleware swaps any 502/503/504 for a static, on-brand page (status code kept) served by `error-pages` (2 tiny busybox httpd replicas in `picopaas-system`, no ServiceAccount token, no dependency on the API or DB; ~10m CPU / 16Mi total, no new paid resource). Sources: `deploy/error-pages/{platform,app}.html` (inline CSS and logo, no external assets) and `deploy/error-pages/error-pages.yaml` (Deployment, Service, two `Middleware` CRs). `deploy.yml` and `bootstrap.yml` build the ConfigMap from the HTML files and apply the manifest BEFORE `deploy/platform/ingress.yaml`; the order matters because an Ingress that names a missing Middleware loses its router (404).

- Wired now: the `picopaas` Ingress (platform.picopaas.xyz and the apex) via annotation `traefik.ingress.kubernetes.io/router.middlewares: picopaas-system-error-pages-platform@kubernetescrd`. The `*.picopaas.xyz` catch-all 404 ingress and the platform-served "suspended" page (a 503 from the API itself) are deliberately NOT wrapped.
- Not wired yet (phase 2, tenant apps, `app.html` "This app isn't running"): needs `providers.kubernetesCRD.allowCrossNamespace: true` in `deploy/traefik/values.yaml` (helm upgrade via bootstrap) plus adding annotation `picopaas-system-error-pages-app@kubernetescrd` in `ingress_manifest()` / `custom_domain_ingress_manifest()` (app/k8s_manifests.py) and a reconcile of existing Ingresses. Side effect: an app's own 502-504 responses would also be replaced. Don't use an entrypoint-level Traefik middleware instead: it would also replace the suspended 503 page.
- Edit a page: change the HTML, push; deploy.yml re-creates the ConfigMap, then `kubectl -n picopaas-system rollout restart deployment/error-pages` (mounts refresh in ~1 min anyway; the restart is deterministic).
- Test (rollout first, then): `kubectl -n picopaas-system scale deployment/picopaas --replicas=0`; `curl -si https://platform.picopaas.xyz/ | head -20` must show `HTTP/2 503` and the PicoPaaS page, in a browser too; then `scale --replicas=2` (the next deploy also restores it). Single-replica kill: `kubectl delete pod -l app=picopaas` leaves the other replica serving. Error pages themselves: `kubectl -n picopaas-system port-forward svc/error-pages 8081:80` then open `/platform.html` and `/app.html`.
- If the platform host ever shows a 404 instead of the app: the Middleware is missing; `kubectl -n picopaas-system get middleware` and apply `deploy/error-pages/error-pages.yaml`.

## Sensitive paths

Traefik answers 404 for paths that hold secrets (`/.env*`, `/.git`, `/.aws`, `/.ssh`, `/.pgpass`, database dumps like `*.sql.gz`, `/wp-config.php`, private key names, `*.tfstate` and hundreds more) on every host, including custom domains and the platform itself. POST, PUT and DELETE get a 501. Neither reaches the app.

- The rule is one host-less Ingress, `deploy/error-pages/sensitive-paths.yaml`, applied by `deploy.yml` and `bootstrap.yml`; matching requests go to the `error-pages` service. Its regex matches whole path segments at any depth, ignoring case.
- That file is generated: the dotfile entries of the OWASP CRS list `rules/restricted-files.data` at a pinned release, minus `skip`, plus `extra` (both in `scripts/sensitive_paths/rules.yaml`). CRS's other entries, such as `config.json` and `/package.json`, aren't used because real apps serve them.
- Add or remove a path: edit `rules.yaml`, run `python scripts/sensitive_paths/build.py --write`, and update the path tables in `tests/test_sensitive_paths.py`. Only add names no real app serves: this runs in front of every app.
- Updates: the `crs-sync` workflow checks every Tuesday. On a new CRS release it regenerates the rule on a `crs-sync/<version>` branch, runs the path tests and opens an issue listing the changed entries with a link to open the PR. Review the additions, add anything real apps use to `skip`, then merge. To update by hand: `build.py --update v4.31.0`.
- Our additions (`extra`, 2026-11-08 round, from scanner probes): `.github`, `.cursor`, `.amplifyrc`, `.ebextensions`, `.elasticbeanstalk`; credentials (`credentials.json|ini`, `gcp-credentials.json`, `service-account*.json`, `secrets.json|yml|yaml`, `*.env`, `env.txt`, `appsettings*.json`); infra (`*.tf`, `samconfig.*`, `cdk.out`, `amplify/team-provider-info.json`, `Dockerfile`, `docker-compose*.yml`); logs, dumps and debug (`laravel.log`, `wp-content/debug.log`, `*.sql` and `*.sql.gz|zip|bz2`, `phpinfo.php`, `_profiler`, `actuator/env|heapdump`); AI proxy configs (`litellm*.yml`, `litellm/`, `openai-proxy*`). Deliberately not blocked: `*.php` in general, `config.json`, `settings.json`, `config.js`, `app.js`, `composer.json`. Fragments are RE2 (no lookahead) and checked against Go regexp when changed. The Ingress is one ~3.8 KB path, far under Kubernetes limits. Rollback: revert `rules.yaml`, run `build.py --write`, push (deploy.yml re-applies).
- Cost: about 16 microseconds per path on every request (measured 2026-11-05, Apple silicon, Go regexp).
- An app that really serves such paths turns on **Serve sensitive paths** in its settings (`allow_sensitive_paths`, spec `allowSensitivePaths`). Its Ingress then gets a higher `router.priority`, so its own route wins on its hosts. The Forgejo template does this.
- Test: `curl -si https://<any-app-host>/.env` answers 404 with the plain busybox page. If `error-pages` is down, these paths answer 503 and still don't reach the app.
- Limit: this stops known paths only. A secret at a path not on the list is still served. Kaisen's static runtime has its own broader guard (docs/design/kaisen.md 16.10).

## Log format

One format for every PicoPaaS and Kaisen component (code: `app/logging_setup.py`, `FORMAT` and `ACCESS_FORMAT`): UTC ISO time with
milliseconds, level, logger, thread, `file:line function()`, message. A superset of the old `asctime - levelname - filename -
funcName - message` shape.

```
2026-10-29T14:03:12.345Z WARNING app.reconciler [ThreadPoolExecutor-0_0] reconciler.py:123 reconcile_app() app 7 failed
2026-10-29T14:03:12.400Z INFO    access 10.150.0.57:51832 "GET /healthz HTTP/1.1" 200
```

Where it applies:

| Component | How |
|---|---|
| `kaisen-imgproc` pod | `logging_setup.configure()` (`app.imgproc`); uvicorn's own and access lines are replaced too |
| API, reconciler, Kaisen worker, `migrate` (Go) | Access lines have this format. All others are `2026/12/31 17:08:21 INFO message key=value`, in UTC |
| Kaisen runtime image (`images/kaisen-runtime/boot.py`, stdout) | stdlib-only copy of `FORMAT`/`ACCESS_FORMAT` (it ships alone in its image); static-server access lines use the access format, query tokens redacted |
| Backup image (`images/backup/picopaas-backup.sh`, stderr) | `log LEVEL msg` helper; busybox ash has no `FUNCNAME` and `date` has no milliseconds, so the call site is `picopaas-backup.sh:-` and the time ends `.000Z` |
| Kaisen repo (`seaburr/kaisen`) | `service/kaisen/logging_setup.py` and `runtime/boot.py`, see its `docs/LOGGING.md` |

Not covered on purpose: user-facing CLI output (`cli/picopaas.py`, `python -m app.manage`, `scripts/` tools), tenant apps and
examples wrapping upstream software (Ghost, WordPress...), test apps under `testapps/`, and shell in `deploy/` manifests.

Machine protocol lines aren't log lines and stay exactly as they are, because the platform parses them: the backup Job's
`PICOPAAS_STEP`/`PICOPAAS_RESULT`/`PICOPAAS_ERROR` on stdout (each step and error is mirrored by a formatted line on stderr) and the
Kaisen runtime's `KAISEN_TESTS_BEGIN`/`KAISEN_TESTS_RESULT` markers. The one parser of a formatted line is
`app/kaisen/deploy.py::_BOOT_SHA` (`bundle sha=` from `boot.py`), which accepts both the new format and the older `[kaisen-runtime]`
prefix of runtime images pinned before the change.

Rules: copies of the formatter carry a comment naming `app/logging_setup.py`, and `tests/test_logging_setup.py` fails when a copy's
format string drifts. Never log tokens, keys, bundle URLs or repository passwords; request paths go through `scrub_request_path`
(or its copy) and Admin > Health > Logs additionally runs `app/log_redact.py` over every line.

## Going back to the Python server

The Python image is still built for every commit, and both servers use the same database. So the way back is a normal deploy:

1. Revert the cutover commit (`git revert <sha>`) and push. The `deploy` workflow rolls out the Python image.
2. Check `/healthz`, a login, and Admin > Health.

Faster, if the API is down: `kubectl -n picopaas-system rollout undo deployment/picopaas` and the same for `kaisen-worker`.
Revert the commit as well, or the next deploy brings Go back.

Python ignores the tables that Go added later, and `goose_db_version`; leave them there. What it lacks is every feature built since
2027-01-01. Apps with a private image keep running, but can't be updated or moved to another node until Go is back.

## Reading platform logs

Set `LOG_LEVEL=DEBUG` on the platform deployment for more detail (default `INFO`). Admin > Health > Logs redacts secrets before showing or downloading lines.

## CI lint

The `lint` CI job runs `ruff check .` (ruff pinned in `requirements-dev.txt`, config `ruff.toml`: defaults E4/E7/E9/F, no E501, F811 off in `tests/`; no `ruff format`), `actionlint` on `.github/workflows/*.yml` (release pinned in the job) and `shellcheck` on every tracked `*.sh` plus `.githooks/pre-commit`. Intentional exceptions carry a `# shellcheck disable=` or `# noqa` line with a reason. Run locally: `ruff check .`.

## CI frontend lint

The `frontend` CI job runs `npm run lint` (ESLint 9 flat config: eslint-plugin-vue, typescript-eslint, vuejs-accessibility; no formatting rules; lints `src`, `e2e`, `scripts`). Zero warnings allowed; inline `eslint-disable` needs a reason comment.

## CI coverage floor

Three CI jobs run live-server tests that `backend-tests` skips: `mysql-integration`, `postgres-integration` (PostgreSQL 16 and 17, TLS only, non-superuser admin; `tests/test_postgres_admin.py`) and `garage-integration` (the ObjectStore contract and generic backups; a skipped test fails the job). Run them locally with `scripts/dev/postgres-up.sh` or `scripts/dev/garage-up.sh` and source the env file each prints. Spaces has no CI job.

The `backend-tests` CI job runs pytest with `--cov=app` and fails below `fail_under` in `.coveragerc` (93%; measured 95.25% on 2026-11-02; rule: measured total rounded down, minus 2). To raise it, run `python -m pytest tests/ -q --cov=app --cov-report=term`, apply the rule to the new total and edit `.coveragerc`. The `mysql-integration` subset runs without `--cov`, so the floor doesn't apply to it.

## Kaisen image unit (kaisen-imgproc)
Secret-less pod (`deploy/platform/kaisen-imgproc.yaml`, the Python image, `python -m app.imgproc`) that decodes/re-encodes uploaded images. Ingress only from `app=picopaas` on 8080, no egress. `picopaas-system` has no default-deny and the API pod has no egress policy, so API -> `kaisen-imgproc:8080` needs no extra rule.
- deploy.yml applies it LAST and non-fatally: a failure shows as a `kaisen-imgproc` warning annotation, the platform deploy stays green, uploads answer 503.
- Check: `kubectl -n picopaas-system get deploy,pod,networkpolicy -l app=kaisen-imgproc` and `kubectl -n picopaas-system logs deploy/kaisen-imgproc`.
- Before enabling uploads: measure peak memory (`kubectl top pod`) with a ~8 MP image; verify `SELECT @@max_allowed_packet` on the managed MySQL is >= 16777216 (`doctl databases configuration get <db-id> --engine mysql`, or the DO console, Settings > Configuration).
- Rollback: `kubectl -n picopaas-system delete deploy,svc,networkpolicy,sa kaisen-imgproc` (uploads flag stays off; nothing else depends on it).

## Priority classes
- `deploy/platform/priorityclass.yaml` holds two classes: `picopaas-platform` (1000000, control plane) and `picopaas-job` (-100, scheduled job and one-off run pods). Both are `preemptionPolicy: Never` and not the global default, so apps keep priority 0: a job pod never displaces an app and can be preempted by one.
- `deploy.yml` applies the file (its kubeconfig is cluster-admin via doctl, so cluster-scoped PriorityClasses are fine; no bootstrap run needed). The platform ServiceAccount itself needs no PriorityClass permission: pods only reference the class by name, and admission checks it.
- App namespaces' `app-quota` has no `scopeSelector` on priority classes, so nothing blocks pods from using `picopaas-job`.
- Rollback: a pod naming a missing class is rejected, so remove the reference first, then `kubectl delete priorityclass picopaas-job`.

## Performance budgets
Owner: the `performance-engineer` agent. Tests fail when a budget is broken; a deliberate exception is recorded in the ledger.

### Production baseline (SRE, 2026-12-22, before phase 2 and the CPU limit change)
Median TTFB: `/auth/me` 175 ms, `/projects` 220, `/apps` 216, `/apps/{id}` 308 (max 551), `/apps/{id}/wiring` 339 (max 1.3 s), logs 307 (max 3.4 s). Network floor (`/healthz`, banner, static) ~115 ms, so the app's own share was 60-225 ms. Database round trip 0.9 ms, 5-10 queries per call. API pods were throttled by CFS in 9-23% of periods at a 250m CPU limit (now 1000m; deployed with the next push). Local profile: app Python is 1-5 ms per request, so the rest was a Kubernetes log read per `GET /apps/{id}` (removed), lazy loads, per-project counts and CPU throttling. Re-measure after the deploy and replace these numbers.

### Measured 2026-12-22 after perf push (6952b44, 889c4e1, CPU limit 1000m)
One location, 10 samples per endpoint, `curl time_starttransfer`, test account, app 307, run right after deploy. Floor (`/healthz`) p50 113-117 ms.
| Endpoint | p50 before (SRE) | p50 after | p95 after | max after |
|---|---|---|---|---|
| `/auth/me` | 175 | 167 | 314 | 314 |
| `/projects` | 220 | 170 | 209 | 209 |
| `/apps` | 216 | 176 | 274 | 274 |
| `/apps/{id}` | 308 (max 551) | 175 | 300 | 300 |
| `/apps/{id}/advice` | 228 | 183 | 596 | 596 |
| `/apps/{id}/wiring` | 339 (max 1259) | 171 | 193 | 193 |
| `/apps/{id}/logs` | 307 (max 3395) | 179 | 212 | 212 |
| `/bootstrap` (new) | n/a | 165 | 187 | 187 |
- App share over the floor is now ~50-70 ms for every route (was 60-225). Only `/auth/me` and `/apps` are not under the 200 ms budget by much; `/apps/{id}` and `/wiring` are still above the 250 ms target only at the p95 tail, so their p50 meets it.
- 304 revalidation: `/apps`, `/projects`, `/auth/me` return 304 with their ETag. `/apps/{id}` 304 on 4 of 10 tries: its ETag changes between identical requests (two values seen across 5 calls), so the body has a time-varying field. Latency of a 304 (160-200 ms) is the same as a 200 here, so the gain is bytes, not time. Follow-up for the performance-engineer: find the field that flaps.
- Static: entry JS 155 KB raw, 54.5 KB br, 56.4 KB gzip; CSS 74.9 KB raw, 13.0 KB br, 13.8 KB gzip. `content-encoding: br` is served when asked; assets are under `/static/assets/`, `cache-control: no-cache`.
- First load (Playwright spec budgets, not re-run live): `/apps` 5 -> at most 3 calls, `/apps/:id` 13 -> at most 11. Estimated time to data (sum of sequential tiers at the p50s): `/apps` about 175+220+216 = 610 ms before, about 165 + 176 (parallel warm fetch) = 340 ms now; `/apps/:id` about 175+220+308 = 700 ms before, about 340 ms now. Estimates, not a browser trace.
- Not measured: API pod CFS throttling (no kubeconfig context for the platform cluster here; only docker-desktop and unrelated clusters). Re-check with `cpu.stat` from the SRE side.

### Budgets
| What | Budget | Enforced by |
|---|---|---|
| Queries per request (SQLite, 1 project, 1 app) | `/auth/me` 3, `/projects` 4, `/apps` 7, `/apps/{id}` 6, `/apps/{id}/wiring` 7 (phase 2 started at 5, 8, 7, 8, 10) | `tests/test_perf_budgets.py` |
| Queries do not grow with data | `/apps` and `/projects` flat as apps/projects grow; reconciler tick flat in apps | `tests/test_db_scaling.py`, `tests/test_perf_budgets.py` |
| Kubernetes on the request path | none on `/apps/{id}`, `/wiring`; logs hard-capped at 2 s with a stale fallback | `tests/test_perf_budgets.py`, `tests/test_logs_cache.py` |
| App CPU per request (TestClient loop, 20 calls, fake kube) | under 40 ms (typical 3-8 ms) | `tests/test_perf_budgets.py::test_hot_request_cpu_budget` |
| API calls on first load | `/apps` at most 3, `/apps/{id}` at most 11, none fetched twice | `frontend/e2e/first-load-calls.spec.ts` (`npm run test:e2e`) |
| Static compression | brotli when the client sends `br`, else gzip; min size `STATIC_GZIP_MIN_BYTES`; JSON never compressed (BREACH) | `tests/test_static_cache.py` |
| Live TTFB p50 (production, 8+ samples, test account) | `/auth/me`, `/projects`, `/apps` under 200 ms; `/apps/{id}`, `/wiring` under 250 ms (network floor ~115 ms included) | tracked, not CI-enforced |

### Caches (all in-process, per replica, bounded)
- Platform settings overrides: 5 s TTL per database (`platform_settings.CACHE_TTL_SECONDS`), cleared at once on the replica that handles an admin write. Other replicas can show an old value for up to 5 s.
- Pod listing: `LOGS_POD_LIST_TTL_S` (10 s) per namespace, shared by logs and the uptime on `GET /apps/{id}`. A new pod can take up to that long to show in the uptime; logs relist once for an unknown pod.
- Last good logs: 64 entries / 8 MiB / 300 s. Brotli bodies: 32 entries / 8 MiB, keyed by body checksum.
- Per-user JSON is `private, no-cache` with an ETag (user id in the hash) on `/auth/me`, `/projects`, `/apps`, `/apps/{id}`, and `no-store` everywhere else. `tests/test_ux_backend.py` holds that allow-list; never `public`.

### How to re-measure
- Query counts and CPU: `python -m pytest tests/test_perf_budgets.py -q`. For a profile, run a TestClient loop under pyinstrument or cProfile and keep the output outside the repo.
- First-load calls: `cd frontend && npm run build && npx playwright test e2e/first-load-calls.spec.ts`.
- Bundle size: `cd frontend && npm run build` and read the gzip column for the entry JS and CSS (not yet enforced; add a check when a baseline is recorded).
- Live TTFB: `source ~/.picopaas-e2e.env`, then `curl -s -o /dev/null -w '%{time_starttransfer}\n' -H "Authorization: Bearer $TOKEN" https://<host>/<path>` 8 times per endpoint (never print the token); report p50 and p95 in the ledger and compare with the baseline above.
