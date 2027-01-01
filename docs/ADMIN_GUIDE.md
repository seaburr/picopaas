# Administering PicoPaaS

This generic guide covers what the platform needs, how to configure and scale it, and how to look after it.
Instance-specific facts (domain, cloud account, node sizes, workflow names) belong in your own deployment notes; the
reference deployment keeps its notes in `docs/deployment/`. App-owner docs: [User Guide](USER_GUIDE.md). HTTP routes:
[API.md](API.md). Design record: [ARCHITECTURE.md](ARCHITECTURE.md). The guide contains no secret values; keep tokens,
keys and kubeconfig contents in your secret store.

## How it works

```
*.<your-domain> (wildcard DNS) -> load balancer -> ingress controller (wildcard cert from cert-manager)
   platform.<your-domain> -> platform (API + UI; 1 or more replicas; one leader runs the reconciler)
   <generated-host>.<your-domain> -> app-<id> namespace (Deployment, Service, Ingress, Secret, quota, netpols)
MySQL and/or PostgreSQL server(s)   platform database + one database and user per app
S3-compatible blob storage         one bucket + key per blob-storage app (and a platform bucket)
Container registry                  images are pulled by the cluster; the platform never builds
```

- The platform is one Python/Vue service. Users and apps are rows in the platform database; a **reconciler** turns
  them into Kubernetes objects (one namespace per app) and keeps them converged.
- With `RECONCILER_ENABLED=1` the process runs scheduled jobs: reconcile every 15 s, database quota poll (60 s), blob storage
  quota poll (5 min), image watcher (10 min) and a metrics sampler. A database lock (`GET_LOCK` on MySQL) lets several
  platform replicas run while only the leader acts.
- The reconciler re-applies any app whose rendered manifest changed, and recreates the namespace of any running app
  that has gone missing (for example after a cluster rebuild).
- All platform state lives in the platform database, not the cluster: rebuild the cluster and the apps come back.
- The first registered user becomes the platform administrator. Later signups stay `pending` until an admin approves.
- Tenants never get cluster access. Each app is one container image, optional database and optional bucket.

## Requirements

| Need | Notes |
|---|---|
| Kubernetes cluster | Network policies must be enforced (a CNI such as Cilium). Cilium's bandwidth manager is needed for the per-pod outbound cap. |
| Ingress controller | Traefik is what the manifests in `deploy/` assume (`INGRESS_CLASS`, `INGRESS_NAMESPACE`). |
| cert-manager | Wildcard certificate by DNS-01 for the generated hosts; per-host HTTP-01 certificates for custom domains. |
| metrics-server | Optional but needed for CPU/memory on the Health page. |
| SQL server(s) | MySQL 8 and/or PostgreSQL 13+, with TLS, an admin account that can create databases and users, reachable from the cluster. MySQL and PostgreSQL are equal choices; run one or both. With no PostgreSQL server attached, PostgreSQL deploys are refused up front (422) and the UI hides the option. Detach an empty server with `DELETE /admin/db-servers/{id}`; unset `BOOTSTRAP_PG_*` first, or the platform re-adds `primary-pg` on restart. |
| Blob storage | S3-compatible, able to create buckets and per-bucket access keys. A provider-specific key API is used for provisioning (the reference deployment uses DigitalOcean Spaces). |
| Container registry | Reachable from the nodes and from the platform's pod. Private images need nothing from you: app owners save their own logins. |
| DNS and a domain | A wildcard record to the load balancer and a name for the platform itself. |
| Network | Pod egress to the database port(s), the blob storage endpoint and the registry. |

Any cloud that provides the above works. The reference deployment runs on DigitalOcean (managed Kubernetes, managed
databases, Spaces); the repo's Terraform and manifests show one way to wire it.

## Configuration

The platform reads environment variables once at start. `app/config.py` is the single source of truth for defaults and
ceilings; the tables describe the knobs, not values. Outside `ENVIRONMENT=dev`, `FERNET_KEY` is required.

### Core and secrets

| Variable | Purpose |
|---|---|
| `ENVIRONMENT` | `dev` (default) allows insecure fixed keys and SQLite. Use anything else in production. |
| `DATABASE_URL` | The platform's own metadata database (MySQL in production). |
| `DB_POOL_SIZE`, `DB_MAX_OVERFLOW` | Connections kept open to the metadata database per process (default 5) and extra connections allowed under burst (default 5). Ignored for SQLite. Size so (pool size + overflow) x API replicas (+1 replica for rollouts, +1 pinned connection each) stays well under the database server's `max_connections`, leaving room for tenant databases on a shared server. |
| `DB_POOL_RECYCLE` | Seconds after which a connection is replaced (default 1800, keep below the server's `wait_timeout`). |
| `FERNET_KEY` | Encrypts every stored secret. The JWT signing key is derived from it. |
| `FERNET_KEYS_PREVIOUS` | Comma-separated older keys, for rotation. |
| `SECRET_KEY` | Optional explicit JWT key; normally derived from `FERNET_KEY`. |
| `ROOT_MANAGEMENT_KEY` | Optional break-glass key, at least 32 characters (a shorter one stops startup). Set: `POST /root/admin-reset` resets a platform administrator's password. Unset (default): 404. See "Root management key". |
| `RECONCILER_ENABLED` | `1` starts the scheduled jobs. Off in tests. |
| `RATE_LIMIT_ENABLED` | Login, signup and API-key rate limiting; on by default. |
| `API_KEY_RATE_PER_MINUTE` | Requests one API key may make per minute (any scope; browser sessions aren't counted). Default 120. Over it: 429 with `Retry-After`, audit `api_key.rate_limited` once per window. |
| `API_KEY_RATE_PER_HOUR` | Same, per hour. Default 3000. Bearer tokens that match no key are counted in one global per-minute row, `invalid-api-key:global:<UTC yyyymmddHHMM>` in `auth_throttle`, and per client IP (see the next rows). `/docs`, `/redoc` and `/openapi.json` need a login (404 otherwise) and never list `/admin` or `/root` routes. |
| `INVALID_API_KEY_IP_MAX_PER_MINUTE` | Bearer tokens that match no API key, per client IP per minute. Default 30. Past it (or the hourly limit) a request with a wrong key gets 429 with `Retry-After`; a valid key from the same IP is never blocked by this. |
| `INVALID_API_KEY_IP_MAX_PER_HOUR` | Same, per hour. Default 300. |
| `LOGIN_IP_MAX_FAILS` | Failed logins per client IP per 15 minutes. Default 30 (was 100). The per-email lockout of 10 stays the primary control. |
| `REGISTER_IP_MAX` | Sign-up attempts per client IP per hour. Default 10 (was 40). |
| `ROOT_KEY_MAX_FAILS` | Wrong `ROOT_MANAGEMENT_KEY` attempts per client IP per 15 minutes. Default 5 (was 20); the right key is never blocked. |
| `OWNER_RESTORES_PER_DAY` | Self-serve restores one app may start in a rolling 24 hours (default 3). Over it: 429 with `Retry-After`. See "App backups". |
| `WIRING_SERIES_POINTS` | CPU and memory samples returned with the app in `GET /apps/{id}/wiring` (default 30), the small trend in the App health diagram. |
| `KAISEN_BROWSER_ERRORS_SHOWN_MAX`, `_MESSAGE_CHARS`, `_RESULT_BYTES`, `_FETCH_BYTES` | Caps on browser errors fed back to the Kaisen builder (code constants in `app/config.py`, not env): events shown per preview (20), characters per message or URL (300), bytes for the whole section (1500), bytes read from the preview's error list (32 KiB). See "Kaisen browser errors". The runtime's own caps (50 events kept, 4 KB reports, 30 reports a minute per client) are in `images/kaisen-runtime/boot.py`. |
| `MAX_ACTIVE_API_KEYS_PER_USER` | Most active (not revoked) API keys one user may hold; creating another answers 409 until one is revoked. Default 25. |
| `LOG_LEVEL` | `DEBUG`, `INFO` (default), `WARNING` or `ERROR`. |
| `METRICS_TOKEN` | Bearer token for `GET /metrics` (Prometheus). Unset: only a platform-admin browser session can read it. |
| `CLOUD_PROVIDER` | Which provider set the platform builds: `digitalocean` (default), `generic` (self-hosted Garage object store, in-cluster databases; see `deploy/generic/README.md`), or `aws` / `gcp` (accepted, not implemented yet). Anything else stops startup. |

**Persistent volumes** (off by default; a new paid resource)

| Variable | Purpose |
|---|---|
| `VOLUMES_ENABLED` | `1` lets apps request a persistent volume (one `ReadWriteOnce` PVC each). Off: the API answers 422 "Persistent volumes aren't enabled on this platform." and no PVC is rendered. Turning it off later stops mounting volumes into existing apps but deletes no claim or data. |
| `VOLUME_STORAGE_CLASS` | StorageClass for the claims (default `do-block-storage`). It must have `reclaimPolicy: Delete` and allow volume expansion. |
| `VOLUME_MAX_GI` | Largest volume a user can ask for (default 1, the provider minimum). Clamped to `OVERRIDE_VOLUME_MAX_GI` at startup, with a log warning. |
| `OVERRIDE_VOLUME_MAX_GI` | Largest volume a platform admin can grant (default 10 GiB). Enforced on create, spec, PATCH and the admin resources endpoint, and shown to the admin dialog via `/auth/me` `limits.volume_override_max_gi`. |
| `VOLUMES_MAX_TOTAL` | Platform-wide cap on live apps with a volume (default 10). Adding one beyond it is a 409. Keep it under the per-node attach limit of your provider (15 on DigitalOcean). The admin health page shows the count as `workloads.with_volume`. |

### Names and domains

| Variable | Purpose |
|---|---|
| `APP_DOMAIN` | Base domain for generated app hosts. Set it to your own. |
| `PLATFORM_HOST`, `APEX_HOST`, `LEGACY_HOSTS` | Host of the platform UI/API, the bare domain, and extra hosts that redirect to the platform. |
| `CUSTOM_DOMAINS_ENABLED` | Allow owners to attach their own domains. |
| `CUSTOM_DOMAIN_CNAME_TARGET`, `CUSTOM_DOMAIN_CHALLENGE_LABEL`, `CUSTOM_DOMAIN_ISSUER` | The CNAME owners point at, the TXT label for verification, and the cert-manager issuer used for per-host certificates. |
| `INGRESS_CLASS`, `INGRESS_NAMESPACE` | Which ingress controller apps attach to. |

### Database server variables

| Variable | Purpose |
|---|---|
| `BOOTSTRAP_DB_HOST`, `_PORT`, `_USER`, `_PASSWORD` | If host, user and password are set and no MySQL server is registered, a server named `primary` is created and kept in sync on later starts. Port defaults to 3306. |
| `BOOTSTRAP_PG_HOST`, `_PORT`, `_USER`, `_PASSWORD`, `BOOTSTRAP_PG_CA` | The same for a PostgreSQL server named `primary-pg`. Port defaults to 25060. The CA is a file path to a PEM. |
| `BOOTSTRAP_DB_FLAVOR`, `BOOTSTRAP_PG_FLAVOR` | Server flavor of the bootstrapped server: `do-managed` (default) or `self-managed`. An existing server's flavor changes only when the variable is set. An invalid value stops startup. Self-managed PostgreSQL 16 needs `createrole_self_grant = 'set, inherit'` on the server so the platform can create app roles. |
| `MYSQL_SSL_CA` | CA file path for the bootstrapped MySQL server. |
| `MYSQL_EGRESS_MODE`, `PG_EGRESS_MODE`, `OBJECT_STORE_EGRESS_MODE` | How tenant NetworkPolicies reach MySQL, PostgreSQL and the object store: `cidr` (default; the network that holds a managed server) or `in-cluster` (match pods by namespace and labels, not by Service IP). |
| `MYSQL_EGRESS_CIDR`, `PG_EGRESS_CIDR` | Network of a managed server in `cidr` mode. `PG_EGRESS_CIDR` empty reuses `MYSQL_EGRESS_CIDR`. |
| `MYSQL_EGRESS_NAMESPACE`, `PG_EGRESS_NAMESPACE`, `OBJECT_STORE_EGRESS_NAMESPACE` | Namespace of the in-cluster server (default `picopaas-data`). |
| `MYSQL_EGRESS_POD_LABELS`, `PG_EGRESS_POD_LABELS`, `OBJECT_STORE_EGRESS_POD_LABELS` | Pod labels of the in-cluster server as `key=value,key=value` (defaults `app=mysql`, `app=postgres`, `app=garage`). Malformed values stop startup. |
| `TENANT_EXTRA_PRIVATE_CIDRS`, `TENANT_EXTRA_RESERVED_CIDRS` | Optional comma-separated IPv4 networks to add to the ranges tenant apps can never reach over the internet rule (e.g. a VPC outside RFC1918). The built-ins (10/8, 172.16/12, 192.168/16, 169.254/16 and the reserved list) are always excluded; these can only add. Bad values stop startup. |
| `MYSQL_ADMIN_USE_PROCEDURES` | `1` when the MySQL admin user works through stored procedures (in-cluster variant). |
| `MAX_DB_USER_CONNECTIONS`, `PG_MAX_DB_USER_CONNECTIONS` | Per-app connection cap for each engine. |
| `PG_HARD_CAP_RATIO`, `PG_STATEMENT_TIMEOUT_MS`, `PG_IDLE_TX_TIMEOUT_MS` | PostgreSQL second-stage quota multiple and session timeouts. |
| `DB_METRICS_ENABLED`, `DB_METRICS_PORT`, `DB_METRICS_CA`, `MANAGED_DB_DISK_MB` | Optional host metrics scrape (off by default) and disk size for the Health page percentage. |

### Blob storage provisioning

`SPACES_ACCESS_KEY_ID`, `SPACES_SECRET_ACCESS_KEY` and `SPACES_REGION` identify the S3 account that creates buckets;
`DIGITALOCEAN_TOKEN` mints per-bucket keys on that provider. Other providers need a matching provider module.

With `CLOUD_PROVIDER=generic` the platform manages buckets in a Garage object store instead (one bucket and key per
app; the platform key reaches each bucket for usage, delete and presign):

| Variable | Purpose |
|---|---|
| `OBJECT_STORE_ACCESS_KEY_ID`, `OBJECT_STORE_SECRET_ACCESS_KEY` | Platform S3 key. Each falls back to the matching `SPACES_*` variable when unset. |
| `OBJECT_STORE_ENDPOINT` | S3 URL of the object store (including port and scheme). Also the backup endpoint when `BACKUP_ENDPOINT` is unset on this provider. |
| `OBJECT_STORE_REGION` | Signing region (default `garage`; Garage rejects any other). |
| `GARAGE_ADMIN_URL`, `GARAGE_ADMIN_TOKEN` | Garage admin API (v2) used to create and revoke buckets and keys. Keep the admin port unreachable from tenant namespaces. |

### Caps and polling

| Variable | Purpose |
|---|---|
| `DB_QUOTA_BYTES`, `STORAGE_QUOTA_BYTES` | Default database and blob storage bucket quota per app. |
| `MAX_IMAGE_SIZE_BYTES` | Largest image accepted. |
| `DEFAULT_CPU_LIMIT_M`, `DEFAULT_MEM_LIMIT_MI`, `EPHEMERAL_LIMIT_MI` | Default per-pod CPU, memory and scratch disk. |
| `EGRESS_BANDWIDTH_MBIT` | Default per-pod outbound cap. |
| `MAX_APPS_PER_USER`, `MAX_APPS_PER_ADMIN`, `ADMIN_DEFAULT_APP_LIMIT`, `MAX_REPLICAS` | Hard ceilings for apps per user account and per platform admin (the admin floor is `ADMIN_DEFAULT_APP_LIMIT`, default 5; cap 10), and replicas per app. |
| `PROJECT_DEFAULT_APP_LIMIT`, `MAX_PROJECTS_PER_USER`, `MAX_PROJECT_MEMBERS`, `MAX_PENDING_INVITES_PER_PROJECT`, `INVITE_ACCEPT_MAX` | Team projects: default active-app limit of a shared project (3; never above `MAX_APPS_PER_USER`), shared projects one user may own (5), members per project (10), open invites per project (20), invite-accept attempts per user and IP per hour (20). Invites live 7 days. |
| `AUDIT_RETENTION_DAYS` | Audit log retention in days (default 90). The leader deletes older rows daily and records one `audit.purge` entry (actor `system`) when it removed any. `0` or negative keeps everything. |
| `DB_QUOTA_POLL_SECONDS`, `STORAGE_QUOTA_POLL_SECONDS`, `IMAGE_WATCH_MINUTES`, `METRICS_SAMPLE_SECONDS`, `METRICS_RETENTION_POINTS` | Job cadences and history depth. |
| `JOBS_MAX_PER_APP`, `JOB_MIN_INTERVAL_MINUTES`, `JOB_DEADLINE_SECONDS` | Scheduled jobs and one-off runs: jobs per app (default 3), shortest gap between two firings (5 minutes) and the default run deadline (600 s; a run may ask for up to `JOB_DEADLINE_MAX_SECONDS`, 3600). |
| `JOBS_MAX_ACTIVE_CLUSTER`, `JOBS_JITTER_MINUTES` | One-off runs allowed at once across the platform (default 3; past it `POST /apps/{id}/runs` answers 429) and the spread applied to schedules on minute 0 or `*/N` (default 10 minutes, a fixed offset per app; the stored schedule is unchanged). |
| `JOB_POD_REQUEST_CPU_M`, `JOB_POD_REQUEST_MEMORY_MI`, `JOB_PRIORITY_CLASS` | Job and run pods request only 25m CPU and 64 Mi (limits stay the app's) and use the `picopaas-job` PriorityClass (negative priority, so they're preempted first). The class comes from `deploy/platform/priorityclass.yaml`; see OPERATIONS.md "Priority classes". An app's quota only has room for the extra job pod while it has an enabled job or an active run. |
| `NOTIFY_MAX_CHANNELS_PER_APP`, `NOTIFY_THROTTLE_MINUTES`, `NOTIFY_TEST_PER_HOUR` | Outbound notifications: channels per app (default 3), the window in which one event reaches one channel at most once (10 minutes) and "send test" calls per user per hour (5). Deliveries retry up to `NOTIFY_MAX_ATTEMPTS` (4) times with backoff; a channel that times out is parked briefly (`NOTIFY_TIMEOUT_PENALTY_SECONDS`), and rows older than `NOTIFY_OUTBOX_RETENTION_DAYS` (7) are purged hourly. Timeouts, batch size and the poll interval are `NOTIFY_*` constants in `app/config.py`. Destination URLs pass the same public-address check as registry URLs. |
| `DEPLOY_HOOK_IP_MAX`, `DEPLOY_HOOK_INVALID_MAX`, `DEPLOY_HOOK_TOKEN_MAX` | Deploy hook rate limits: any call per client IP per minute (default 30), unknown tokens per client IP per 10 minutes (10) and valid calls per hook per minute (12). Past a limit: 429 with `Retry-After`. |
| `SLEEP_WAKE_PER_HOUR` | Sleep and wake calls one app may make per hour (default 10); past it: 429. |
| `MAX_NODES` | Display only: the node ceiling shown on the Health page. Set it to your autoscaler maximum. |

After changing caps, running apps pick up new container limits, LimitRange and ResourceQuota on the next reconcile
(pods restart once). Databases and buckets over a lowered quota are limited at the next poll; images over a lowered
cap keep running but can't be redeployed until they shrink.

## Secrets and keys

| Secret | Purpose |
|---|---|
| `FERNET_KEY` | The one platform key. Encrypts env var values, app database passwords, bucket secret keys and database-server admin passwords. |
| Blob storage and cloud credentials | Used by the platform to provision buckets and keys. |
| Database admin credentials | One per registered server, stored encrypted. |

Keep an off-cluster copy of `FERNET_KEY`: lose it and all stored ciphertext is unreadable. A wrong key doesn't stop
the reconciler; affected apps go to **Failed** ("Your saved secrets can't be read") and owners re-enter secrets or
rotate credentials. Deleting apps never needs the old ciphertext.

### Rotate `FERNET_KEY`

1. Generate a key: `python -c "from cryptography.fernet import Fernet; print(Fernet.generate_key().decode())"` and
   store it.
2. Put the old key in `FERNET_KEYS_PREVIOUS` (comma-separated) and the new one in `FERNET_KEY`.
3. Restart the platform. It decrypts with the new key, then the previous ones, and re-encrypts every stored value to
   the new key. The log line `fernet rotation: rotated=... unchanged=... skipped_undecryptable=...` shows counts only.
4. When a later start reports `rotated=0` and nothing skipped, drop the previous keys.

Rotating also signs everyone out (the JWT key is derived from it). Owners rotate a single app's database password and
bucket keys from its Settings (**Rotate credentials**).

## Database servers

Each app picks one engine at creation (`db_engine`), fixed afterwards. Both are first-class.

| | MySQL | PostgreSQL |
|---|---|---|
| Per-app connection cap | `MAX_USER_CONNECTIONS` (`MAX_DB_USER_CONNECTIONS`) | role `CONNECTION LIMIT` (`PG_MAX_DB_USER_CONNECTIONS`) |
| Quota over the cap | write privileges revoked, sessions killed | stage 1 read-only default, stage 2 `REVOKE CONNECT` at `PG_HARD_CAP_RATIO` times the quota |
| TLS | required, CA verified | required, CA verified |

Register a server in **Admin > Servers > Add server** (or `POST /admin/db-servers`): name, host, port, admin user, admin
password, `max_databases` and the CA PEM. The engine is set at creation. `BOOTSTRAP_*` variables also register one at start.

- **Connection check:** on create (and when the admin password or CA changes) the platform connects and runs `SELECT 1`
  (5 s timeout) before saving. A failure returns a short reason (authentication failed, timed out, refused, TLS
  handshake failed, host not found) and nothing is saved.
- **Rotate the admin password:** change it on the database server first, then use the **Password** button on the server row
  (Admin > Database servers) or `PATCH /admin/db-servers/{id}` with `{"admin_password": "..."}`. The platform verifies
  the new password before storing it (encrypted); if the check fails the old one stays. Running apps are unaffected
  (they use per-app credentials); the reconciler reads the stored password on every use.
- **Placement:** a new app database goes to the active server of its engine with the most free slots. With none free
  the app goes to **Failed** ("No database space is free") and retries itself once you add or free space.
- **Drain:** set a server to **Draining** to stop new placements. Existing databases stay; moving one between servers
  isn't built.
- **Capacity:** size `max_databases` to the server's connection budget (per-app caps times databases must fit the
  server's `max_connections`). The Health page flags a server at 80% of `max_databases` and shows live connections and
  data size.
- **Egress:** tenant NetworkPolicies allow the network of the database server(s) on the server port (see Security).
- **Managed-provider quirks:** DigitalOcean managed MySQL defaults to `sql_require_primary_key=ON`, which breaks
  migrations that create keyless tables (Ghost 6). Terraform turns it off for our cluster (`infra/database.tf`);
  other providers may still enforce it, so choose PostgreSQL there for such apps.
- **In-cluster MySQL:** supported (`MYSQL_EGRESS_MODE=in-cluster`, `MYSQL_ADMIN_USE_PROCEDURES=1`); the manifests are in
  `deploy/mysql/`, including a nightly dump job. Prefer a managed server if your provider has one.

## Blob storage

One bucket and one access key per blob-storage app; your provider's bucket-per-account limit is the ceiling for
blob-storage apps. The poll lists each bucket: over quota, the app's key is swapped for a read-only one and the app
restarts; owners free space with **Free up space**. Raising the quota restores the app.

## The admin UI

Open **Admin** (tabs: Users, Apps, Projects, Suspensions, Database servers, Settings, Audit) and **Health** from the **Administration** node in the left tree (the Admin entry shows a pending-approvals count).

- **Users:** approve or reject `pending` signups (**Reject** marks the signup `rejected`: the person can log in only to be told their request wasn't approved, can't re-request with the same email, and has no apps or API keys; the row stays in the list with status `rejected`; **Approve** on a rejected user unlocks them, **Delete** removes them; audit `user.reject`); suspend or unsuspend (suspending scales all the user's apps to zero); reset a
  password (shown once, the user must change it; it signs them out everywhere, but doesn't revoke their API keys); delete; set the per-user app limit. The hard max is
  `MAX_APPS_PER_USER` active apps per account (platform admins have their own pair, `ADMIN_DEFAULT_APP_LIMIT` 5 and `MAX_APPS_PER_ADMIN` 10). The per-user `app_limit` defaults to 1 and
  can be raised up to that max, never above. The platform administrator can't be suspended or deleted.
- **Apps:** suspend, unsuspend, delete, open the app, change limits (the **Limits** button, below) and set replicas.
- **Platform host:** give an app a fixed short address `<label>.<your-domain>` besides its generated one. It's served
  by the wildcard certificate. Reserved labels (`platform`, `www`, `api`, `lb`, `admin`, ...) are refused and a label
  can belong to one app.
- **Servers:** register, drain or update database servers (above).
- **Audit:** newest first. It records registrations, failed logins, password changes and resets, API key changes, app
  create/update/delete/restart/rotate, image updates, limit and replica changes, user approvals, suspensions and
  deletions, and server changes. It never stores secrets; `detail` is capped at 255 characters. Action names:
  `user.register`, `user.register_duplicate`, `login.failed`, `user.change_password`, `user.reset_password`,
  `user.update`, `user.approve` (detail `from=rejected` when it unlocked a rejected user), `user.reject`, `user.suspend`, `user.unsuspend`, `user.delete`, `apikey.create`, `apikey.revoke`,
  `app.create`, `app.update`, `app.delete`, `app.rotate`, `app.restart`, `app.image_updated`, `app.resources`,
  `app.replicas`, `app.storage.delete`, `app.suspend`, `app.unsuspend`, `dbserver.create`, `dbserver.update`, `platform_logs.download`, `platform_backup.download`, `platform_backup.download_link`, `platform_backup.download_refused`, `platform_backup.export_succeeded`, `platform_backup.export_failed`, `platform_backup.pruned`, `platform_backup.prune_failed`.
- **Health > Lifetime statistics** (the last section of the page): three lifetime counters that never go down. **Apps ever deployed** is every app ever created: deleted apps and Kaisen previews are included (a preview is a real deployed app), and so is an app that never became healthy. **Kaisen runs** is every run started, whatever its outcome, so it's normally higher than the builds count. **Kaisen apps ever built** is the number of Kaisen builds, deleted ones included, that have at least one run finished `done`; a build whose runs all failed or stopped doesn't count, and a build counts once however many runs it had. Nothing hard-deletes these rows, so deleting an app or build doesn't lower either number. Both are in `GET /admin/health` under `statistics`.
- **Health:** a problems box first (every issue with a short explanation), then a summary grid; there's no link back to the Admin page, use the left tree. It covers nodes, per-app readiness, restarts, CPU and memory against capacity (needs metrics-server), platform
  pods, and database server capacity. Managed databases usually hide host CPU and disk; use your provider's console.
- **Backup health and platform logs:** Health shows backup storage used against the platform cap with the largest
  apps, failed backups from the last days with reason, owner and kind (and runs stuck far past the job deadline), and a
  log viewer for platform components (any namespace except `app-*`, `kube-*` and `default`, so new platform workloads
  appear on their own). View the last 200 lines by default or download up to 10,000; each download is audited as
  `platform_logs.download`. Tenant app logs are never served here. Storage figures are repository sizes from each app's
  last backup, so they can undercount short-lived download exports and bucket overhead.

Every admin action is also an HTTP route under `/admin`; see [API.md](API.md).

## Projects

Apps belong to a project (personal per user, or shared). Project owners, not the app's creator, are the contacts shown for an app in Health and Backups reports. Raise or lower a shared project's app limit with `PATCH /admin/projects/{id}` (`{"app_limit": n}`, null resets;
capped at `max_apps_per_user`); `GET /admin/projects` lists shared projects. Personal projects follow the user's own `app_limit`.

**Admin > Projects** has a search box (project name or an owner's email, debounced), pages of `ADMIN_PROJECTS_PAGE_DEFAULT` (25) rows with Previous/Next (the API allows up to `ADMIN_PROJECTS_PAGE_MAX`, 100), and includes personal projects (`GET /admin/projects?q=&limit=&offset=&include_personal=true` returns `{items,total,limit,offset}`; with no parameters it still returns the plain shared list). Each row shows its app count against the limit, an **App limit** field (blank = default) and a **Features** dropdown with three switches: **Web search** (default on), **File uploads** (default off) and **Browser errors (Kaisen)** (default off). They call `GET/PUT /admin/projects/{id}/features` with `{kaisen_web_search, kaisen_uploads, kaisen_browser_errors}`; audit `kaisen.web_search_flag`, `kaisen.uploads_flag` and `kaisen.browser_errors_flag`. Project owners can't change either. With web search off, the project's Kaisen settings gray out Web access with "Web search isn't enabled for this project.", saving it on returns 403 and builds run without web tools. File uploads are described under "Kaisen file uploads", browser errors under "Kaisen browser errors".
Deleting a user touches only their personal-project apps. Deleting a user who is the only owner of a project with apps is refused (409):
promote another member or move the apps first. Audit actions: `project.create`, `project.invite`, `project.invite_revoke`, `project.join`,
`project.remove` (also leave), `project.role_change`, `project.update`, `project.delete`, `app.move`; `detail` holds `project=<id>`.

## Suspensions

Suspend at the level of what is misbehaving. Every suspension records who, when and why; only the project's owners see the reason (other members see that it's suspended). Design: `docs/design/suspensions.md`.

**Admin > Suspensions** (`/admin?tab=suspensions`) lists everything suspended and unsuspends it; apps stopped by a project or user nest under it. Suspend a project from the **Projects** tab. Every suspend dialog requires a reason.

| Action | Effect |
|---|---|
| **Suspend a project** (`POST /admin/projects/{id}/suspend`, body `{"reason": "..."}` required, 1 to `SUSPEND_REASON_MAX` characters) | Every live app in it scales to 0 with the 503 page. Members can still read the project (banner; the reason is shown to owners only); every write returns 403 (the message includes the reason for owners), owners included. Members can still download existing backups. Kaisen in the project refuses new builds, runs, deploys, settings, secrets and restores, and runs in progress stop. Backups keep running; restoring a backup into the project is refused (403). |
| **Unsuspend a project** (`POST /admin/projects/{id}/unsuspend`) | Restores only the apps that project suspension put to sleep (they go to `pending`). An app you suspended on its own stays suspended. |
| **Suspend a user** (`POST /admin/users/{id}/suspend`, `{"reason": "..."}` required, same limits) | Login blocked. Their personal project is suspended (unless it's already suspended on its own). Every Kaisen run they started, in any project, stops at its next step. Their team projects keep running for the other members. |
| **Unsuspend a user** | Returns them to the status they had before (a signup you suspended before approving goes back to `pending`, not `active`). Restores their personal project and its apps only if the user suspension did that. A personal project you suspended directly stays suspended. |
| **Suspend an app** (`POST /admin/apps/{id}/suspend`, optional `{"reason"}`) | One app on its own (`suspended_via: admin`). Meant for a single runaway app; prefer suspending the project. |

Each app records why it's suspended (`suspended_via`: `user`, `project` or `admin`), so an unsuspend never brings back
something a different suspension stopped. An already-suspended app keeps its own reason when its project is suspended.
Suspending a project that is suspended only because its owner is takes it over: unsuspending the user then leaves it
suspended. A personal project suspended through its owner's account is unsuspended by unsuspending the user (409 on
the project route).

`GET /admin/suspensions` lists every suspended user, project (a personal project suspended only because its owner is
appears as the user) and app: `type, id, name, owner_email, project_id, project_name, reason, suspended_at,
suspended_by_id, suspended_by_email, app_count` (users and projects), `via` (apps), `cause_type`/`cause_id` (apps: the user or project whose suspension stopped it, so the UI can nest apps under it), `is_personal` (projects). `GET /admin/projects` also
returns `status`, `suspended_reason`, `suspended_at` and `suspended_by_email`.

In the Kaisen worker, before each model turn and before any deploy or push, a run stops with a plain reason when the
project is suspended ("This project was suspended by an administrator."), when the person who started it was suspended
("The person who started this run was suspended.") or when they left the project. Audit actions: `project.suspend`
(`detail` has the app count and reason), `project.unsuspend`, `user.suspend` (with the reason), `user.unsuspend`,
`app.suspend`, `app.unsuspend`.

### Kill switch

When something is on fire, stop it first and sort it out later. Nothing is deleted and every stop is reversible.

- **Disable an API key** (`POST /admin/users/{id}/api-keys/{key_id}/disable`, `{"reason": "..."}`): the key gets 401 "This API key was disabled by a platform admin." on its next request, on every route. The owner sees it as disabled, with your reason, in their key list. **Enable** (`.../enable`) undoes it. Revoking is still the permanent option.
- **Suspend everything a user owns** (`POST /admin/users/{id}/suspend-all`, `{"reason": "..."}`): suspends the user, every project where they're an owner and disables their active keys. Shared projects stop for their co-members too, so call it first with `?dry_run=true`: it lists each project with its app and member counts, the apps and the keys, and changes nothing.
- **Restore everything** (`POST /admin/users/{id}/restore-all`): lifts exactly what suspend-all did. A project, app or key you stopped separately stays stopped.
- **Suspend one app** (`POST /admin/apps/{id}/suspend`) works the same way as before.

Disabled keys show up as rows in **Admin > Suspensions** (`type: api_key`).

Admin UI: a user row on the **Users** tab has one **Suspend…**. Its dialog asks what to suspend: **This account** (login, keys, their personal project and Kaisen runs) or **This account and everything they own** (also their projects, team ones included, and their keys; it shows a preview first and flags shared projects that stop other members). Both need a reason. The rarely used actions (Make admin, Reset password, Delete) sit under **More…** on user and app rows. The keys dialog (**API keys** on a user row) has **Disable…**, **Enable** and **Revoke**; the **Apps** tab has **Suspend…** and **Unsuspend**. In **Suspensions**, disabled keys appear as rows with **Enable** (keys that suspend everything disabled nest under the user), and a user stopped by suspend everything has **Unsuspend…**, which offers **Restore everything this suspension stopped** or **Only the account**.

#### API keys and the kill switch

A full-scope platform-admin API key can run the stop actions (suspend a user, project or app; disable a key; suspend everything), so scripts and incident tooling don't need a browser. Restoring a user, project, app or key (unsuspend, enable, restore-all) needs a web login, so a stolen admin key can halt things but never undo your hold on an account. With a key you also can't target yourself, another admin, an admin's keys or an admin's personal project, and read-scope keys are refused. A key can't stop a project or app a platform admin owns or co-owns either (409), and suspend-all with a key skips those projects and lists them under `skipped_projects`. Every stop made with a key raises a high security alert (kind `admin_key_stop`, one per key) and counts against a low hourly cap per key: the setting **Admin API key stop actions per hour** (default 10, Settings > Accounts and volumes). Past it the key gets 429 until the hour rolls over, and `0` turns stops by key off; web logins are never limited. Nobody can suspend or disable themselves. Deleting an app, changing its replicas or resources, and editing a user's app limit also need a web login (a key gets 403). Every action is audited with `via=session` or `via=api_key` (`apikey.disable`, `apikey.enable`, `user.suspend_all`, `user.restore_all` and the usual suspend events). Keys and logins stop at once; apps stop at the reconciler's next tick (up to 15 seconds).

### Reporting abuse

Set your abuse address under **Admin > Settings > Accounts and volumes > Abuse contact email** (`abuse_contact_email`; empty by default, so nothing is published until you set it; the input's placeholder suggests `abuse@<APP_DOMAIN>`). It's validated as an email address, changes apply within a few seconds, and saving is audited as `settings.update`. It appears under "Report abuse" on the public privacy and terms page (filled in by the server), which the **Legal** link in the left tree and on the login and register pages opens, and in `/.well-known/security.txt` (which answers 404 while it's empty; its `Canonical` uses `PLATFORM_HOST` and its `Expires` date is renewed in `app/main.py`, a test fails 30 days before it passes). Make sure that mailbox exists. Reports arrive there. Triage: find the app in **Admin**, then act at the smallest level that stops the harm. Suspend the app, or the project or user if it's more than one app (see above), and record the report in the reason. For a platform-wide emergency use the [Kill switch](#kill-switch). For a takedown or copyright request, suspend first, then delete the app once the owner has had a chance to respond. Mining, open proxies, scanning and phishing are all prohibited under Acceptable use on `/privacy`.

## Admins and recovery

The first account to register becomes an administrator. Keep at least two, so one locked-out person doesn't lock you out.

- **Promote**: **Admin → Users → Make admin** on any active user. Pending or suspended users must be approved or
  unsuspended first. Administrators have no app limit.
- **Demote**: **Remove admin** returns an administrator to a normal account. You can demote yourself only while
  another active administrator exists.
- **Last-admin protection**: the platform refuses (409) to demote, suspend or delete the last active administrator.
  Administrators can't be suspended or deleted directly; demote them first.
- **Web login for account and policy changes**: approving, suspending, promoting, demoting, rejecting or deleting a user,
  resetting a password, changing project limits or feature flags, saving **Settings** or the **Banner**, changing
  database servers and assigning platform hostnames need a browser login. An admin API key gets 403 on these, so a leaked key can't create a second admin or take over an account. An admin
  key can still do operational calls: list apps, suspend, unsuspend or delete an app, resource and replica overrides,
  the per-app backup lock, restore a backup, take down a Kaisen upload, set a user's app limit, and read health. The exact
  list is `ADMIN_KEY_WRITE_ALLOWLIST` in `tests/test_sec_artex.py`, enforced by CI.
- **Audit**: promotions and demotions are logged (`user.promote`, `user.demote`). **Admin → Audit** downloads the log
  (up to 50,000 newest rows) as CSV or JSON, streamed; each download is logged (`audit.export`). Rows older than
  `AUDIT_RETENTION_DAYS` (default 90) are deleted daily (`audit.purge`); export regularly if you need longer history.

### Break-glass recovery

If no administrator can log in (lost password, departed admin), use the recovery CLI inside an API pod. It talks to
the platform database directly: it needs cluster access, not a login.

```bash
manage() {
  kubectl -n <platform-namespace> exec -it deploy/<api-deployment> -- /api manage "$@"
}
manage list-admins
manage grant-admin you@example.com
manage reset-password you@example.com
```

- `list-admins` prints each administrator's id, email and status.
- `grant-admin <email>` makes an existing user an administrator and activates them if pending or suspended.
- `reset-password <email>` prints a one-time temporary password; the user must change it at next login.

### Root management key

The CLI above needs cluster access. For a way back in over HTTPS only, set the optional env var
`ROOT_MANAGEMENT_KEY` before the platform starts (for example `openssl rand -base64 48`; at least 32 characters). Then:

```bash
curl -sS -X POST https://<platform-host>/root/admin-reset \
  -H "Authorization: Bearer $ROOT_MANAGEMENT_KEY" -H "Content-Type: application/json" \
  -d '{"email": "you@example.com"}'
# {"email": "you@example.com", "temporary_password": "..."}
```

- It resets the password of one **active platform administrator**, returns the temporary password once, forces a
  password change at the next login and clears the failed-login lockout for that email. Leave `email` out when there
  is only one administrator.
- It does nothing else: it can't create, promote or unsuspend accounts (use `manage grant-admin`)
  or revoke API keys. The administrator's existing sessions end with the old password.
- Unset, the route answers 404: no such door exists unless you add it.
- **Treat the key like `FERNET_KEY`.** Whoever holds it can take over an administrator account. Keep it out of the
  database, tickets and chat; store it with the other platform secrets and rotate it by changing the env var and
  restarting. Give it only to the API pods, not the Kaisen worker or image pod.
- Every use is in the audit log: `user.reset_password` with actor `root-management-key`, and `root.auth_failed` for a
  wrong key. Wrong keys are limited to 20 per client address per 15 minutes; the right key is never blocked by that.

Each CLI command records an audit entry with actor `manage-cli`. Cluster credentials let anyone become an administrator
this way (and read the signing and encryption keys from the pod environment): treat kubeconfig access as full platform
control.

## Quotas and enforcement

Defaults come from `app/config.py`; an admin can override most per app.

| Resource | Enforced by |
|---|---|
| CPU, memory, scratch disk | Pod limits, a LimitRange and a ResourceQuota in the app namespace. A pod over its scratch disk is evicted. |
| Image size | Checked at deploy and by the image watcher. A larger image already running is unaffected. |
| Database size | Quota poll (60 s). See the engine table above. |
| Bucket size | Quota poll (5 min). The key is swapped for a read-only one. |
| Outbound bandwidth | Per-pod cap through the `kubernetes.io/egress-bandwidth` annotation and Cilium. It covers everything the pod sends, HTTP responses included. |
| Apps per account | `MAX_APPS_PER_USER` hard max (admins: `MAX_APPS_PER_ADMIN`), with a lower per-user `app_limit`. |

**Per-app overrides** (Apps tab, **Limits** button, or `PATCH /admin/apps/{id}/resources`). Ceilings are constants in
`app/config.py` (`OVERRIDE_*`):

| Setting | Range |
|---|---|
| CPU / memory (per pod) | CPU 10 to 1000m, memory 32 to 2048Mi |
| Replicas | 1 to `MAX_REPLICAS` |
| DB connections | 1 to 25 |
| Scratch disk | 64 to 2048 MiB |
| DB quota | 1 to 1024 MB |
| Bucket quota | 1 to 51200 MB |
| Image size | 1 to 2048 MB |
| Outbound bandwidth | 1 to 160 Mbit/s |
| Persistent volume | 1 to 10 GiB (`OVERRIDE_VOLUME_MAX_GI`), grow-only (the app must already have one) |

Clear a field to return to the default. Changing CPU, memory, scratch disk or outbound bandwidth rolls the app's pods.
Changing a quota runs that app's check immediately, so raising it restores a read-only database or bucket at once.
Connection caps apply immediately and on each reconcile sweep (not in MySQL procedure mode).

### Admin ceilings and owner choices

Owners can lower CPU, memory, scratch disk and bucket size on their own apps with sliders (USER_GUIDE "Lowering resources"). The values above and the defaults in Admin > Settings are the **ceilings** for those sliders. The app runs with the smaller of the owner's choice and the ceiling.

- **Raising a ceiling** (a per-app override) moves the slider maximum. An owner who left a slider at its maximum follows the new value; one who chose a lower value keeps it.
- **Lowering a ceiling** under an owner's choice applies at once (min wins) and rolls the pod; the owner's stored choice is kept, so raising the ceiling again brings it back.
- **Floors** are fixed in code (`OWNER_*_MIN_*` in `app/config.py`), higher for memory and scratch on an app with a volume, and are never above the ceiling, so a very low ceiling can't leave an app unsavable.
- **The admin dialog** (Apps > **Limits**) shows and saves only your overrides (API `resources.admin_values`), not the owner's choice, so saving it can't turn an owner's lower value into an override. The flat values in `resources` are what actually runs; `controls` has each slider's range.
- **Rate limit.** Owner resource changes that alter a value are limited per app (`OWNER_RESOURCE_CHANGES_PER_HOUR`, 12). Your changes aren't counted. Each owner change is audited as `app.resources` with the old and new owner values.
- **Exceeds caps.** The "exceeds platform caps" flag looks at ceilings only, so an owner choosing less never hides a raise you made.

**Replicas** are an admin setting. The ResourceQuota is sized for the replicas plus one rolling-update surge pod; each
replica gets the full per-pod limits, and all share the app's one database and bucket, not local disk. An extra
NetworkPolicy lets an app's own pods talk to each other. Replicas must be stateless: an app has one ClusterIP Service
and no per-pod addressing, so clustered or gossip apps that need named peers aren't supported.

## Metrics

`GET /metrics` serves Prometheus text: HTTP request count/latency per route template, plus gauges for users, apps, database
servers (`type="mysql"|"psql"`), volumes, buckets, databases, cluster nodes and the autoscale maximum. Set `METRICS_TOKEN` and scrape
with `Authorization: Bearer <token>` (store the token in a Secret; without it only a platform-admin browser session can read the endpoint,
everyone else gets 404). Counters are per API replica: scrape each pod or sum across them. The endpoint is reachable on the platform host like any API path; restrict it at the edge if you don't want it publicly routable.

## Advice

`GET /admin/advice` lists every open finding across all apps (critical first), with app, project and owner, the evidence, and a link to the app's health page. It adds one admin-only rule, `app.stuck_error` (an app in `error` for at least 7 days). It's read-only (no override or raise actions). Owners see the same findings for their own app in the Advice card on the health page. Rules and thresholds are in `app/advisor.py` and the `ADVISOR_*` values in `app/config.py`; the design is `docs/research/health-advisor-2026-11-11.md`.

## Platform database backup

The platform's own database is backed up too: `app/platform_backup.py`, run by the same leader tick, backup
Job image and bucket as app backups, in its own restic repository `<BACKUP_PREFIX>platform/db`. It needs `BACKUPS_ENABLED=1`, the backup bucket
configured and a MySQL `DATABASE_URL` (`PLATFORM_BACKUP_ENABLED=1` is the default). Daily (`PLATFORM_BACKUP_INTERVAL_HOURS`), a failed run retries after an hour, retention
`PLATFORM_BACKUP_KEEP_DAILY` / `_WEEKLY` / `_MONTHLY` (7 / 4 / 3). The repository password is random and stored Fernet-encrypted in `platform_settings`
(`platform_backup_repo_password`): keep `FERNET_KEY` safe elsewhere, or the repo can't be opened. Admin > Health > Backups shows the runs, last success,
repository size and a stale warning; "Back up now" is `POST /admin/health/backups/platform-db/run`. Restore: docs/OPERATIONS.md.

### Retention clean-up and locks

After a backup, the image runs `restic unlock` (stale locks only, never `--remove-all`) and then `forget --prune`. If that cleanup fails, the backup itself is safe (the snapshot is stored) and the run fails with `retention cleanup failed: <reason>`, where the reason is one of a fixed set (`repository locked`, `access denied`, `connection failed`, `repository not found`, `out of space`, `other`), chosen by matching restic's error; no restic text is shown. When the repository is locked or busy, the run's error ends with "repository busy or locked; a clean-up run was queued" and the platform queues a clean-up ("prune") run itself. It removes stale locks first, then applies the retention policy. It isn't a backup: it shows in the run list with trigger `prune` and ends with audit action `platform_backup.pruned` or `platform_backup.prune_failed` (actor `system`). A lock held by a live Job on another host isn't stale for 30 minutes, so the clean-up may need one more hourly retry. The unlock step needs the backup image republished and `BACKUP_IMAGE` re-pinned (docs/OPERATIONS.md).

### Download a platform backup

On **Admin > Health > Backups**, each succeeded platform run has a **Download** button. Use it to keep a copy off the platform or restore without the backup bucket key (see OPERATIONS "Restoring the platform database", alternative source).

1. Press **Download** on a run. A dialog asks for **your own current admin password** (every time; a wrong one is refused, audited as `platform_backup.download_refused` and counts toward the login throttle). Downloads need a browser session as a platform admin; an API key, whatever its scope, gets 403.
2. The platform prepares the file in the background (time depends on database size) and the dialog turns into a **Download** button. You can close the dialog and come back; the run keeps showing its state.
3. The file is available for **15 minutes** after it's prepared (`PLATFORM_EXPORT_READY_SECONDS`), **only to the admin who started it**: another admin gets "not found" (audited as `platform_backup.download_refused`, reason `other_admin`) and can start their own download instead. Each link lasts up to **10 minutes** (`BACKUP_EXPORT_URL_SECONDS`) and never past the 15 minutes; opening the dialog again issues a fresh one, each audited as `platform_backup.download_link` (never the URL). After the 15 minutes the run offers a new download. The prepared object itself is removed by the hourly cleanup of the export prefix, so it can sit in storage for up to **about an hour** (`BACKUP_EXPORT_TTL_SECONDS`) even though it can no longer be fetched.
4. **Limit.** `backup_export_max_per_hour` (Admin > Settings > Backups; default `BACKUP_EXPORT_MAX_PER_HOUR`, 3) new downloads per hour for the whole platform, counted separately from the same limit on app downloads. Failed downloads don't count; one is prepared at a time (a second request gets a 409 to wait). Asking again for a snapshot you already have a live file for reuses it.

#### What is inside

`picopaas-platform-db-<date>.sql.gz`: a gzipped SQL dump of the entire platform database: every account's email and **password hash**, API key hashes, every app's environment values (Fernet-encrypted, so useless to an attacker only while `FERNET_KEY` stays private), invites and the full audit log. Treat it like the database itself: save it only on an encrypted disk or in a password manager's file store, don't email or commit it, don't leave it in Downloads, and delete it when done. PicoPaaS doesn't encrypt the file as a whole. The link is bearer access while it lasts (up to 10 minutes), so don't paste it anywhere.

#### Restoring from it

`gunzip` the file to get the same plain SQL a `restic dump` produces, then follow OPERATIONS "Restoring the platform database" from the load step. This hasn't been drilled end to end yet; it's the same SQL load as from the repository.

## Kaisen (Preview)

Kaisen builds apps from a brief and deploys them into the user's project; see the User Guide section 16.

- **On/off.** Two switches must both be on: env `KAISEN_ENABLED` (default `1`) and **Admin > Settings > Accounts > Kaisen (Preview)** (`kaisen_enabled`). Off hides Kaisen in the left tree and makes `/kaisen*` return 404. Running builds aren't killed by the switch; scale the worker to 0 for that.
- **Worker.** Builds run in the `kaisen-worker` Deployment (1 replica, same image as the API, command `worker`), not the API pods, so a long build can't starve the API. It needs no cluster access. Logs, heartbeat and restart: `OPERATIONS.md`.
- **Runtime image.** Previews run the generic image in `KAISEN_RUNTIME_IMAGE`, pinned by digest like `BACKUP_IMAGE`. When empty, deploys are refused with a plain message. To re-pin after a new image is published, run the `bootstrap` workflow (optional `kaisen_runtime_image_digest`); existing previews keep the old image until redeployed. `PLATFORM_PUBLIC_URL` (default `https://PLATFORM_HOST`) is where preview pods download their code.
- **Spend is the project's own.** Each project saves its own Anthropic key (encrypted, write-only); its caps (default $2 per run, $8 per day, $30 per build) apply per project. PicoPaaS pays nothing. Any member can spend a team project's key.
- **Limits.** Per project: `KAISEN_MAX_BUILDS_PER_PROJECT` (20), 300 files, 200 KB per file, 5 MB per build, 20 secrets per build, tests 120 s. Owners can also set per-member daily and per-build spend limits and turn on web access (each search costs `KAISEN_WEB_SEARCH_USD`) and the reviewer step in Kaisen settings; the user guide's "Kaisen limits" lists them all. Previews can ask for MySQL, PostgreSQL, a bucket and a volume (volumes only when enabled). Generated tests report back only once the runtime image is re-pinned. Previews count against the project's app limit and app caps like any app.
- **Hang watchdog.** A run with no progress is interrupted and retried automatically. Env (whole seconds, 5 to 86400; invalid values stop the app starting): `KAISEN_MODEL_CALL_SECONDS` (300, idle timeout of a model stream), `KAISEN_MODEL_CALL_MAX_SECONDS` (540, hard limit per model call), `KAISEN_TOOL_SECONDS` (420, one tool call), `KAISEN_HANG_SECONDS` (600, no-progress threshold; must exceed the two limits above), `KAISEN_HANG_RETRIES` (2, automatic retries, 0 to 10; after that the run stops with reason `hung`). Details in `KAISEN_OPS.md` section 2.
- **Instructions and Discuss.** Project instructions and per-build notes are each capped at `KAISEN_INSTRUCTIONS_MAX` (8192 characters); a Discuss run stops after `KAISEN_DISCUSS_MAX_TURNS` (6) model turns (both constants in `app/config.py`). The builder prompt is filled per run from the database engines that have a server (both: PostgreSQL recommended; one: only that one; none: no database offered), so adding or removing a server changes new runs only.
- **Jobs in built apps.** `kaisen.json` `jobs` become normal scheduled jobs on the preview app (limits above); Kaisen only removes the rows it created.
- **Other env.** `KAISEN_BUNDLE_FETCH_MAX` (120): fetches of the public code bundle per client IP per hour (a preview pod downloads once per boot). `KAISEN_HEARTBEAT_FILE` (`/tmp/kaisen-worker-heartbeat`): file the worker touches and the pod's liveness probe reads. `KAISEN_PUSH_STALE_S` (900): GitHub pushes run in the background; one still "running" after this long (the pod restarted) is shown as failed with code `interrupted`. Pushes skip `.env*` and key files from older builds.
- **Audit.** `kaisen.settings_update`, `kaisen.build_create`, `kaisen.build_delete`, `kaisen.run`, `kaisen.interrupt`, `kaisen.deploy`, `kaisen.push`, plus the usual `app.*` events for the preview app.

### Kaisen file uploads

Builders can attach images to use in the site ("assets") and CSS/HTML/TXT/MD files for Kaisen to read ("references"); the user view is User Guide section 16. It ships **switched off**: nobody can upload until you enable a project, and it needs the image pod (`kaisen-imgproc`, see `OPERATIONS.md`). Design and security review: `design/kaisen.md` section 16 and `PENTEST.md` (K76 to K84).

- **Per-project switch.** **Admin > Projects > Kaisen file uploads**: the **File uploads** switch in the row's **Features** dropdown (personal projects are found with the search box). API: `GET/PUT /admin/projects/{id}/features` (`kaisen_uploads`); the older `GET/PUT /admin/projects/{id}/kaisen-uploads` with `{"enabled": bool}` still works; audit `kaisen.uploads_flag`. Project owners can't change it. While it's off, the build page shows attaching grayed out with "Not enabled for this project yet"; existing files can still be deleted.
- **Global kill switch.** Platform setting `kaisen_uploads_enabled` (Admin > Settings > Accounts and volumes, "Kaisen file uploads (kill switch)"; default from env `KAISEN_UPLOADS_ENABLED`, `1`). Off blocks adding and replacing everywhere; listing, reading and deleting keep working. A project needs both the switch and its own flag.
- **Image pod.** `KAISEN_IMGPROC_URL` (default `http://kaisen-imgproc:8080`, the same-namespace Service) is where the API sends images to be decoded and re-encoded. `KAISEN_IMGPROC_ROLE=1` is set only on that pod (it lets the process start without `FERNET_KEY`; never set it on the API). If the pod is down, uploads answer 503 and nothing else is affected.
- **Limits** (all `app/config.py`; change by env or code, not in the UI): `KAISEN_UPLOAD_MAX_BYTES_IN` (4 MiB request body), `_MAX_BYTES_OUT` (8 MiB back from the pod), `_MAX_PIXELS` (8 MP), `_MAX_EDGE_IN` (8000 px), `_MAX_EDGE` (stored images are downscaled to 2560 px), `_JPEG_QUALITY`, `_WEBP_QUALITY`, `_MIN_LIBWEBP`, `_SVG_BYTES` (512 KiB), `_SVG_MAX_ELEMENTS` (5000), `_SVG_MAX_DEPTH` (40), `_SVG_MAX_IMAGES` (16 embedded bitmaps per SVG, each re-encoded like an upload), `_SVG_MAX_IMAGE_PIXELS` (16 MP decoded in total per SVG), `_MAX_FILES` (20 per build), `_BUILD_BYTES` (6 MiB of assets per build), `_REF_BYTES` (1 MiB of references per build), `_PROJECT_BYTES` (40 MiB), `_USER_BYTES` (100 MiB), `_PLATFORM_BYTES` (2 GiB) with `_PLATFORM_WARN_PERCENT` (80), `_TEXT_BYTES` (100 KiB per reference), `_READ_BYTES` (20 KiB the model reads per call), `_DESC_MAX` (200), `_NAME_MAX` (40), `_ORIG_MAX` (100), `_KINDS`, `_ASSET_TYPES` (png, jpeg, webp, svg), `_REF_EXTS` (css, html, txt, md), `_RATE_MAX` and `_RATE_WINDOW_SECONDS` (30 uploads per hour per user, project and client IP; rejected tries count), `_IMG_TIMEOUT` (15 s), `_IMG_QUEUE` (2 conversions in flight per API pod, then 503), `_IMG_MEM_MB` (the image process's address-space limit) and `_ORPHAN_DAYS` (1: assets of a deleted build are swept after a day). Every name above is prefixed `KAISEN_UPLOAD_`.
- **Storage summary.** `GET /admin/kaisen/uploads/summary` and the "Kaisen upload storage" line at the top of Admin > Projects show bytes used against the platform cap, file count and blocklist size, and flag the total from 80%. Files live in the database (`kaisen_assets`) and so in platform database backups.
- **Takedown and hash search.** Both are API calls (no UI yet). Search: `GET /admin/kaisen/uploads?sha256=&build_id=` finds uploads across builds by stored or as-received hash; it lists uploader emails, so it works from a **web session only** (an admin API key gets 403). Takedown: `DELETE /admin/kaisen/builds/{id}/uploads/{uid}?reason=...&suspend_app=false`. It deletes the bytes and every bundle of the build (the old public bundle URL answers 404), blocklists the stored and original hashes (exact match only, no perceptual matching; a blocked file is refused later with a neutral 422), and with `suspend_app=true` also suspends the live preview. The preview needs a redeploy afterwards. Audit `kaisen.upload_takedown`. Users' own adds, replaces and deletes are audited as `kaisen.upload_add`, `kaisen.upload_replace`, `kaisen.upload_describe`, `kaisen.upload_delete`, and refused adds as `kaisen.upload_rejected`.
- **What is sanitized.** Raster images are decoded and re-encoded in the pod (metadata dropped, animation refused). SVGs are rebuilt from an allow-list (no script, `foreignObject`, event handlers, animation, external links; CSS only with safe functions, K76). Files used in the site are public once deployed. Takedown matching is exact-hash only; keep that in mind for the Terms.
- **Before enabling a project.** (1) The `kaisen-imgproc` pod is running (`OPERATIONS.md`). (2) The managed MySQL `max_allowed_packet` is at least 16 MiB (a build with full-size assets stores an up to 11 MiB bundle row); if it's lower, lower `KAISEN_UPLOAD_BUILD_BYTES`. (3) Peak memory of the pod was measured with a roughly 8 MP image. (4) The runtime headers (`nosniff`, CSP on `/uploads/*`) and the sensitive-path guards need the current runtime image to be published and re-pinned; until then an SVG opened directly in its own tab isn't sandboxed on the preview and sanitizing is the only protection. The re-pin for the 2026-11-04 guards is pending (see `KAISEN_OPS.md`). Enable for trusted projects first.

### Kaisen browser errors

Lets the builder see JavaScript errors that browsers hit on a **static** Kaisen preview, so it can fix them. It ships **off** and needs two switches: you enable the project (**Admin > Projects > Features > Browser errors (Kaisen)**, `PUT /admin/projects/{id}/features` with `kaisen_browser_errors`, audit `kaisen.browser_errors_flag`), then a member turns on the build's own toggle (audit `kaisen.browser_errors_update`). Project owners can't change the project switch. Switching the project off wins over any build's setting; builds that already opted in simply stop reporting on their next deploy.

#### Enable it only for projects you trust (K169)

A preview page is tenant code, and anyone who can open the preview can send error text to it. That text reaches the builder model, a prompt-injection channel; Kaisen escapes, caps and labels it as untrusted data, which reduces the risk without removing it. The decision is recorded in `QUESTIONS.md`. The preview serves an unauthenticated, rate-limited report endpoint and an error list protected by a per-deploy token (a secret env var of the preview app, never shown in the API); while the feature is on, those paths shadow same-named files in the tenant's site. Python and Node builds aren't covered. Caps are in the config table above. Runtime changes need a re-pin of `KAISEN_RUNTIME_IMAGE` (see "Kaisen (Preview)"); until then opted-in builds get "could not be read" from the preview check. Design: `design/kaisen.md` section 18; ops: `KAISEN_OPS.md`.

## Settings

**Admin > Settings** (API: `GET/PUT /admin/settings`) holds the global limits an admin can change without a redeploy,
as **one row per tunable** with a **Default** and a **Ceiling** column (API: `row`, `column`, `ceiling_key`):

- **Per-app limits**: CPU, memory, scratch disk, image size, database size, blob storage, egress: Default is what every app
  gets unless overridden, Ceiling the most an admin can set on one app (Apps > Limits); default <= ceiling. An app with no
  override follows the default (existing apps pick up a change at their next deploy or restart). Database connections and
  replicas have only a ceiling.
- **Accounts and volumes**: apps per user (default for new accounts / ceiling) and apps per platform admin
  (`admin_default_app_limit`, default 5 / `max_apps_per_admin`, default 10). Admins use their own pair: every admin gets at
  least the admin default, an admin's own limit (Users) can raise that up to the admin ceiling; regular users use the user pair. Raising the user ceiling above the admin pair lifts the admin pair to match (admins never get fewer apps than users); lowering it doesn't.
  Also the user and admin volume ceilings and volumes platform-wide.
- **Backups**: backup storage per app (Default: what each app gets; Ceiling `backup_override_max_bytes_per_app`, default
  10 GiB: the most an admin can set on one app, also bounded by the platform total), platform total (Ceiling only), backups
  kept per app, on-demand backups and downloads per hour, and whether new apps start with scheduled backups on. Backups kept,
  rate limits and the toggle have no per-app override, so they have a Default only.

### Announcement Banner

**Admin > Settings > Announcement Banner** (API: `GET/PUT /admin/banner`) edits the notice shown on every page and the
login page. Set **Enabled**, a **Level** (`info` or `warning`) and the **Text** (up to 500 characters, required while enabled).
The text is Markdown: **bold**, *italic*, `code`, lists and links, such as `[status page](https://status.example.com)`. Links go to
`https://`, `http://` and `mailto:` addresses or to a page here (`/guide`), and open in a new tab when they leave the platform. HTML is shown as text, and images as their
description. The preview shows what everyone will see. Control characters and invisible Unicode are rejected.
Until you save one, the defaults from `BANNER_*` in `app/config.py` apply. Changes are audit-logged (`banner.update`).
The unauthenticated `GET /api/banner` serves it to the login page. See [API.md](API.md#platform-banner).

The CPU and memory ceilings can't exceed what one node can schedule (`NODE_CPU_CAP_M`, default 1500m, and
`NODE_MEM_CAP_MI`, default 2560 MiB, for the 2 vCPU / 4 GB node; raise them with the node size). Per-app overrides
(Apps > Limits) are validated against the ceilings. Settings, users and audit reads (`GET /admin/settings`,
`/admin/users`, `/admin/audit`, `/admin/audit/export`) need a browser session; an admin API key, any scope, gets 403.

The environment variables in the Configuration section (for example `MAX_REPLICAS`, `OVERRIDE_*`, `MAX_APPS_PER_USER`,
`VOLUME_MAX_GI`, `BACKUP_MAX_BYTES_*`, `BACKUP_OVERRIDE_MAX_BYTES_PER_APP`) only set each setting's **default**. A saved
value overrides it; resetting returns to the env value. Changes take effect within about 5 seconds on every replica and
are audit-logged (`settings.update`). Lowering a ceiling leaves values already set on apps alone and limits only future
changes. The floors (minimums) are fixed in code.

## Search engines

Off by default, so a new platform stays out of search results. Turn on **Admin > Settings > Accounts and volumes > Public pages indexable by search engines** (`public_pages_indexable`, audited as `settings.update`, applies within a few seconds) to let search engines and AI answer engines find the landing page and `/privacy` on the apex host (`APEX_HOST`). Everything else (the app, sign-in, `/api`, `/docs`, the platform host) stays `noindex`.

When it's on, the apex also serves `/robots.txt` (Googlebot, Bingbot, DuckDuckBot, Applebot and the AI search bots OAI-SearchBot, ChatGPT-User, Claude-SearchBot, Claude-User, PerplexityBot and Perplexity-User may fetch the public paths; training crawlers such as GPTBot, ClaudeBot, Google-Extended and CCBot are blocked; other crawlers get the same access as the search bots), `/sitemap.xml` and `/llms.txt` (a short summary and links, built from your settings; set `PLATFORM_NAME` and `BLOG_URL` to name your platform and list a blog). The pages carry a canonical link to the apex URL. Off, `/robots.txt` blocks everything on every host.

## Holiday snow

Light snow falls on the web app and the public pages from December 24 through January 1 (UTC), and stops by itself on January 2. It's on by default. To turn it off, clear **Admin > Settings > Accounts and volumes > Holiday snow** (`holiday_snow`, audited as `settings.update`, applies within a few seconds). Visitors whose system asks for reduced motion never see it, and it never blocks clicks. `HOLIDAY_SNOW=0` changes the default for a new deployment.

## Abuse

Admin > Abuse (`?tab=abuse`) groups the app-level abuse alerts per app: image on the proxy list, CPU pinned at the limit,
proxy-like traffic, high throughput, and outbound host scan, port scan, brute-force fan-out and blocked ports. The tab shows the open count. It only
reports; nothing is stopped automatically.

- **Summary**: open alerts by severity and kind, and apps flagged in the last 24 h and 7 d.
- **Flagged apps**: one row per app with owner, state (app and owner suspended or not), open signals with the evidence as text
  (for example "212 distinct hosts in 10 min, top ports 22, 443"). Sort by last seen or severity; "Show acknowledged" adds handled ones. Review opens
  `?tab=abuse&app=<id>`, a linkable detail.
- **Detail**: all alerts for the app (open and acknowledged), CPU use against the CPU limit for the last 3 hours, received and sent traffic per
  sample interval for the last 24 hours (a note says so when traffic sampling is off), and whether the image matches the list.
- **Outbound scanning** (host scan, port scan, brute-force fan-out, blocked ports): the leader replica follows Cilium
  Hubble's live flow stream (new outbound TCP connections from tenant pods to the internet, and flows the network policy
  dropped) and keeps a rolling 10-minute count per app in memory: distinct hosts, distinct ports, hosts per login port
  (SSH, MySQL, PostgreSQL, Redis, MongoDB, MSSQL, VNC) and dropped attempts. Every 5 minutes a job turns those counts into
  alerts; evidence is counts and ports, never the third-party addresses. A stream is used because Hubble's buffer holds only
  about 90 seconds on a busy node, too short to poll. The counts are bounded, so a flood from one app can't exhaust memory.
  The summary (`GET /admin/abuse/summary`, `flow_stream`) shows whether the stream is up, when the last flow arrived and how
  many flows were seen. It reflects the replica that answers: only the leader streams, so another replica reports it down.
  The server log line `abuse flows: stream up=..., N flows seen since last run, M namespaces, K alerts` is written every
  5 minutes, so a quiet zero is distinguishable from a dead stream. Tunables: `ABUSE_FLOWS_*` and `ABUSE_SCAN_*` in `app/config.py`.
- **Actions**: Acknowledge (one alert) or Acknowledge all, Suspend app, Suspend owner (and the matching Unsuspend), Open app, Open in Users. These use the same
  endpoints and dialogs as the Apps and Users tabs, so the reason is required and every action is in the audit log. Acknowledge all is audited as `abuse.acknowledge_all`.
- **Deleted apps**: alerts on deleted apps stay listed, marked "deleted", with only Acknowledge / Acknowledge all and Open in Users; the rules skip deleted apps and their CPU/traffic samples are purged.

## Security alerts

A background job (every `SECURITY_ALERT_POLL_SECONDS`, 300) reads the audit log, the login throttle and Kaisen spend and
raises alerts for machine-speed identity activity (the ARTEX pattern). No AI is involved and nothing is emailed: open
Admin > Security alerts (`GET /admin/security-alerts`, web login only; Health links to it when any are open; the Admin Health payload carries
`security_alerts_open`). Acknowledge an alert once handled (audited as `security_alert.acknowledge`). The same condition
merges into one open alert (`count`, `last_seen`); a fresh one opens only on new evidence after an
acknowledge. Acknowledged alerts are purged after 30 days; the table is capped at 500 rows.

| Rule (kind) | Fires when | Severity | What to do |
|---|---|---|---|
| `admin_burst` | one actor makes 10 or more admin identity/policy actions in 10 minutes | high | Check the Audit log for that actor; if it isn't you, suspend the account and reset its password. |
| `privilege_outside_web` | `user.promote` / `user.reset_password` run by `manage-cli` or the root management key | medium | Confirm it was you; rotate `ROOT_MANAGEMENT_KEY` if not. |
| `root_auth_failed` | any `root.auth_failed`; 5 in 15 minutes | medium / high | Someone is guessing the root key. Rotate it. |
| `new_key_burst` | a user creates an API key and within 30 minutes makes 30 or more audited actions or hits the key rate limit | medium | Ask the user; revoke the key (Admin > Users) if unexpected. |
| `login_pressure` | 50 failed logins across all emails in 15 minutes | medium | Credential stuffing. Check the IPs at the edge; consider pausing sign-ups. |
| `login_lockouts` | 5 or more different emails reached the per-email lockout in 15 minutes | medium | As above. |
| `invalid_api_keys` | 100 invalid API keys presented in one minute | medium | Key guessing. Check the edge logs. |
| `kaisen_spend_spike` | a project's Kaisen spend today is 3x its 14-day daily average and at least $2 | medium | Check the project's runs; a stolen Anthropic key used through Kaisen looks like this. |
| `kaisen_hour_spend` | one project spends $5 or more in one clock hour | medium | As above; lower the project's caps. |
| `kaisen_member_spend` | a member who isn't the project owner spends $5 or more in one hour | medium | Ask the owner; remove the member. |
| `mass_account_changes` | 20 or more approve/reject/delete in an hour | high | Look at who did it (also fires `admin_burst`). |
| `image_denylist` | an app's image repository names a proxy, VPN or Tor tool (xray, v2ray, sing-box, shadowsocks, gost, tor, squid, openvpn, wireguard and similar; whole path words only, so `monitor` or `vector` never match) | medium | Look at the app and its owner. The subject is the app; nothing is stopped for you. |
| `cpu_pinned` | any one pod of an app (web, cron or job pod) stays at 90% or more of the per-pod CPU limit for 3 hours; the pod may change between samples, so a cron that relaunches a miner still counts | medium | Typical of mining. Check the image and logs, then suspend if it isn't legitimate. Nothing is stopped automatically. |
| `proxy_traffic` | in 6 hours an app sent at least 2 GiB out and at least 4 times what it received | medium | Typical of a proxy or relay. Needs traffic sampling (below). |
| `high_throughput` | in 6 hours an app moved 10 GiB or more (in plus out) | low | A busy app or a relay; look at it next to `proxy_traffic`. |

These four are alerts only: the platform never suspends or changes an app because of them. Evidence is counts, windows
and app ids. The traffic rules read pod network counters from each node's kubelet (`ABUSE_TRAFFIC_ENABLED=1`, off by
default; it needs the `nodes/stats` RBAC rule in `deploy/platform/rbac.yaml`) and drop the interval around a pod restart
so a counter reset never looks like a spike.

Tunables are constants in `app/config.py` (block `SECURITY_ALERT_*`: poll, lookback, per-rule counts and windows, row cap,
retention; block `ABUSE_*` for the four abuse rules); `LOGIN_EMAIL_MAX_FAILS` sets the per-email lockout count rule 4 uses.

## Persistent volumes

Enable with `VOLUMES_ENABLED=1` after the cost is approved. Volumes are block storage billed per GiB per month while
they exist, including while the app is stopped: cost is (sum of volume sizes) x the provider's per-GiB price, bounded by
the count and size caps above. For an app with a volume the platform:
- Renders a PVC `app-<id>-data` (RWO, `VOLUME_STORAGE_CLASS`), mounts it at the app's mount path, and sets the pod
  `fsGroup` 10001 so the non-root user can write.
- Uses the `Recreate` strategy and exactly one replica (more is refused with 409). Every deploy,
  restart and node drain is a short outage while the volume detaches and reattaches.
- Adds `persistentvolumeclaims: 1` and `requests.storage: <size>` to the namespace ResourceQuota.
- Never deletes the claim on restart or redeploy. It goes with the app: deleting the namespace deletes the claim and, with
  `reclaimPolicy: Delete`, the CSI driver removes the volume. Check once with
  `kubectl get storageclass <class> -o jsonpath='{.reclaimPolicy}'` (DigitalOcean's `do-block-storage` is `Delete`; its
  `-retain` variant isn't suitable). If a claim ever leaves an orphaned PV, delete the PV by hand; the platform has no
  PersistentVolume permission on purpose.
- Grow with `PATCH /admin/apps/{id}/resources {"volume_size_gi": N}` (1 to `OVERRIDE_VOLUME_MAX_GI`, default 10, only up). The claim expands online (DigitalOcean's CSI driver expands the filesystem online), but this isn't yet tested live on this platform, so plan the size up front.
  The storage class can't be changed on an existing claim.
- Users can't detach a volume; deleting the app is the only way to drop it.
- Backed up by restic file copies once volume backups are on (`BACKUP_KEY_SCOPED=1`, see "Volume backups" under App backups below); until then a volume is one copy of the data.

Apply `deploy/platform/rbac.yaml` before enabling (it adds namespaced `persistentvolumeclaims` rights to `picopaas-app-ns`).

## App backups

Off by default (`BACKUPS_ENABLED=0`): nothing runs, no namespace exists and every backup endpoint says so.
Backs up **databases** (MySQL and PostgreSQL) and **blob storage buckets**, with an admin restore
helper, owner downloads and **volume backups** (both below; volumes sit behind `BACKUP_KEY_SCOPED`). **One backup is one set**: a manual click, scheduled slot or final backup creates a `backup_sets` row and one run per kind (database, blob storage, volume); the owner sees, downloads (one `.tar.gz` package) and deletes the set as one. **Scheduled backups are opt-in per app** (`BACKUP_DEFAULT_ENABLED`, default `0`; set `1` to make new apps default to on): owners enable them with `PATCH /apps/{id}/backups` / `picopaas backup enable`; a manual backup is always allowed. Existing config rows keep their value. Design: `docs/design/backups.md`.

How it works: a leader-only scheduler job (`BACKUP_TICK_SECONDS`, default 60) queues a run per app at its daily slot
(`BACKUP_SCHEDULE_HOUR` UTC plus a per-app minute offset) and starts a Kubernetes Job in namespace `picopaas-backup`
(at most `BACKUP_MAX_CONCURRENT`, one dump per DB server at a time). The Job gets an ephemeral Secret (the app's own DB
user, repo URL and password, bucket key), runs `mariadb-dump` or `pg_dump` into `restic backup --stdin`, then
`restic forget --prune` with the retention below, and the platform deletes the Job and Secret once it records the result.
A package download's `MANIFEST.json` records `image: {url, tag, digest}` of the app as it was when the backup was taken (null for backups made before this was recorded).
Each app has its own restic repository per kind (`<BACKUP_PREFIX>apps/<app id>/db` and `.../bucket`) and a random password stored encrypted in the
platform database (rotated with `FERNET_KEY`; lose the key and the database and the backups are unreadable).

Controls (Admin > Settings, `backup_*` keys; env vars are only the defaults): `backup_max_bytes_total` (platform ceiling), `backup_max_bytes_per_app` (default per-app ceiling), `backup_max_held_per_app` (default 14), `backup_manual_per_hour` (default 1), `backup_export_max_per_hour` (default 3; failed downloads don't count), `backups_enabled_default` (scheduled backups on for new apps).
- **Rolloff.** Each tick, an app holding more than the max or at its ceiling loses one backup through the owner-delete machinery (a `restic forget --prune` Job, so space is really freed): failed and partial first, then the oldest successful; the newest successful is never rolled off. Audit `backup.rolled_off`. A scheduled backup that finds the app or the platform at its ceiling is skipped and recorded as a failed backup with the reason ("Backup storage for this app is full (X of Y)" / "...for the platform is full..."); Health > Backups shows it under failures and the storage block warns (`over_cap`) when the platform total is reached.
- **Disable backups for one app.** `PUT /admin/apps/{id}/backups {"admin_disabled": true, "reason": "..."}` (lift with `false`). No scheduled or manual backup runs, the owner can't re-enable (403), existing backups are kept (the final backup on app delete still runs). The owner sees the reason. Audited (`backup.admin_disabled` / `backup.admin_enabled`). The same call sets a per-app ceiling with `"max_bytes"` (null clears it; audit `backup.ceiling_set`).
- **Deploy order.** The app image and `BACKUP_IMAGE` must move together: an export Job on an older backup image fails with "the repository is not configured" and the owner is told the platform tooling is out of date. Re-pin `BACKUP_IMAGE` (run the backup-image workflow) before or with the app rollout.

Enable:
1. Create the bucket and a key limited to it (keep it separate from the tenant Spaces key and the platform
   admin key). Put these in `picopaas-env`: `BACKUPS_ENABLED=1`, `BACKUP_BUCKET`, `BACKUP_REGION` (or `BACKUP_ENDPOINT`),
   `BACKUP_ACCESS_KEY_ID`, `BACKUP_SECRET_ACCESS_KEY`. With any of bucket, endpoint or key missing the feature is
   "misconfigured": the API answers 503, nothing runs, and the Health and `/admin/backups` pages say so. The tenant
   `SPACES_*` key is never used as a fallback.
2. Make the image pullable: `ghcr.io/seaburr/picopaas-backup` is built by `.github/workflows/backup-image.yml` from
   `images/backup/`. A new GHCR package is private; set it to **Public** once (GitHub > Packages > picopaas-backup > Package
   settings > Change visibility) so the cluster can pull it anonymously. Pin by digest with `BACKUP_IMAGE` in production.
3. Deploy: `deploy.yml` applies `deploy/platform/backup.yaml` (namespace, quota, minimal RBAC, NetworkPolicies limited to
   the DB CIDR and HTTPS to public addresses) only while `BACKUPS_ENABLED=1` in `picopaas-env`; it reads the DB CIDR from
   `MYSQL_EGRESS_CIDR` / `PG_EGRESS_CIDR`. Apply it by hand the same way if you deploy manually.

### Blob storage (`bucket` kind)

Scheduled in the same nightly window as the database dump, as its own run with its own
`bucket_last_*` status (an app is `failing` if either kind's last run failed). The Job copies every object of the app's bucket
into an emptyDir at `/work` with `s5cmd` (pinned, checksum-verified in `images/backup/Dockerfile`), checks that the number of
files copied equals the number of objects listed, runs `restic backup /work/bucket`, deletes the scratch copy, then forget/prune.
The app's own bucket key (held by the platform; there's no separate read-only key per backup) travels in the per-run Secret as
`SRC_*` and reaches only the `s5cmd` process environment, never an argument; the backup bucket's key is a different pair. The
emptyDir size is `BACKUP_BUCKET_MAX_BYTES` (default 512 MiB, plus headroom; the namespace quota in `deploy/platform/backup.yaml` allows two such Jobs at once, so raise both together): a bucket whose last measured size is larger fails the
run with a clear error rather than being half-copied. Bucket repo bytes count toward the per-app and platform caps, and a deleted
app gets a final bucket backup too. Note that `restic forget --keep-daily` keeps the newest snapshot of each day, so a second
backup on the same day (for example a manual one) replaces the earlier one when it's pruned.

### Downloading any app's backups (admin only, web UI)

Health > Backups > "Largest repositories": the Backups button on a row opens that app's backups (deleted apps included, until their purge date) with a Download button per backup. It prepares the same single .tar.gz package the owner gets and opens a 10-minute link once ready; it shares the app's limit of 3 downloads per hour. Browser session only: an API key, even a full-scope admin one, gets 403 (API: `/admin/apps/{id}/backup-sets`, see docs/API.md). Audited as `backup.download` and `backup.download_link` with the admin as actor and `admin` in the detail.

### Restore helper (admin only)

`POST /admin/backups/{run_id}/restore` with `{"target_app_id": N}` (CLI:
`picopaas admin backup restore <run_id> --to <app>`) restores a succeeded database or bucket run into the target app. It
**replaces** what is there: a database restore runs as the target app's own DB role, drops every table and view, then loads the
dump (DEFINER clauses are stripped so views and routines are created as the target role); a bucket restore empties the target
bucket, uploads the snapshot's files, then checks the object count. The run row belongs to the target app (trigger `restore`,
`source_run_id` points at the backup), so a target has only one backup or restore active; the Job/Secret lifecycle matches a backup's. Restoring over the app the backup came from is refused unless the body has `"overwrite_source": true`
**and** the app is suspended (`POST /admin/apps/{id}/suspend` first; checked again when the Job starts). The source may be a
deleted app whose repository is still within its 14 days. Audit: `backup.restore` (the admin, with run ids), then
`backup.restore_succeeded` / `backup.restore_failed` (actor system). Restores neither touch the target's backup summary nor send the owner an event.

### Owner restore (self-serve)

App owners and members restore their own app's succeeded database or bucket backup from App health (`POST /apps/{id}/backups/{run_id}/restore`, body `{"confirm": "<app name>"}`; User Guide section 7b). Same app only: restoring into another app, from a deleted app's retained backup, or a volume still needs an admin. A one-part safety backup of the current data is queued first and the restore starts only if it succeeds (it counts toward the manual-backups-per-hour limit). One backup or restore per app at a time, and `OWNER_RESTORES_PER_DAY` per app per rolling 24 hours (429). It's refused on a suspended app, including one suspended after the restore was queued. Audit: `backup.restore_requested` (the requester), then `backup.restore_succeeded` / `backup.restore_failed`; the app gets an event of kind `restore`. Watch progress in `GET /apps/{target}/backups`. Restoring a database snapshot taken on one engine into an app
on the other fails with "wrong engine". Run ids come from `GET /apps/{id}/backups` (`runs[]`, status `succeeded`). A snapshot
that retention already pruned fails with "restoring the snapshot from the repository failed".

### A backup Job that shows Running and prints nothing

Inside the DO VPC the Spaces endpoint resolves to a private IP, which the
namespace's "public addresses only" rule excludes; restic then retries silently for ~15 minutes per command. The
platform keeps a NetworkPolicy `allow-egress-spaces` (the endpoint's private /32s on 443) current from the scheduler tick
(the Role in `backup.yaml` grants that), the script prints `PICOPAAS_STEP ...` progress lines (read them with
`kubectl -n picopaas-backup logs job/bk-<run id>` or the diag workflow), every network step runs under `timeout`
(`QUICK_TIMEOUT` 120 s, `LONG_TIMEOUT` 1500 s), `mariadb-dump --connect-timeout=20` / `PGCONNECT_TIMEOUT=20`, Jobs have
`backoffLimit: 0` and `activeDeadlineSeconds` (`BACKUP_JOB_DEADLINE_SECONDS`, 1800), and the scheduler fails a run two minutes
after that deadline even if Kubernetes never reports it, freeing its DB-server slot.

Knobs (defaults in `app/config.py`): retention `BACKUP_KEEP_LAST` = 3 (newest snapshots per repo group, always restorable), `BACKUP_KEEP_DAILY`, `BACKUP_KEEP_WEEKLY` and `BACKUP_KEEP_MONTHLY` = 1 / 1 / 1 (Chas, 2026-10-23: owners archive anything older themselves); per-app cap
`BACKUP_MAX_BYTES_PER_APP` = 2 GiB; platform cap `BACKUP_MAX_BYTES_TOTAL` = 100 GiB (warning at 80%); `BACKUP_UPLOAD_LIMIT_KIB`
(2048 per Job); `BACKUP_JOB_DEADLINE_SECONDS` (1800); `BACKUP_DELETED_RETENTION_DAYS` (14); `BACKUP_DEFAULT_ENABLED` (0); `BACKUP_EXPORT_TTL_SECONDS` (3600); `BACKUP_KEY_SCOPED` (0; the gate for volume backups, see above); `BACKUP_VOLUME_UPLOAD_LIMIT_KIB` (2048); `VOLUME_FS_GROUP` (pod `fsGroup` of the volume backup Job); `BACKUP_VOLUME_EXPORT_MAX_BYTES` (1 GiB); `BACKUP_EXPORT_MAX_PER_HOUR` (3 downloads per app per hour); `PICOPAAS_VERSION` (`dev`, stamped in a package's manifest). A release that adds sets or volume backups needs the backup image republished and `BACKUP_IMAGE` re-pinned (new `MODE=prune|package`, `KIND=volume`), plus the deploy (migration `a7d3e9b1c5f2` creates `backup_sets` and groups existing runs into sets). Backup bytes don't count against
the 50 MB database or 100 MB storage caps. Over a cap, the backup is skipped with a failed run and an app event.

### Volume backups (kind `volume`)

Gated: until `BACKUP_KEY_SCOPED=1` in `picopaas-env`, nothing volume-related runs and the API/UI say "Volume backups need a bucket-scoped backup key; ask the admin." Set it only after replacing the shared full-access Spaces key with a key limited to the backup bucket (decisions log 2026-10-23), because this one Job runs in the TENANT namespace and holds `BACKUP_ACCESS_KEY_ID` / `BACKUP_SECRET_ACCESS_KEY` in a per-run Secret there. Apply `deploy/platform/rbac.yaml` (`picopaas-app-ns`, grants `batch/jobs` get/list/create/patch/delete and `batch/cronjobs` get/list/create/patch/delete in app namespaces) before turning the gate on. Volume backups need the volume `Bound` (else the run fails "the volume isn't ready yet"). Retention runs as a separate hidden `trigger=prune` run in `picopaas-backup` (audit `backup.pruned` / `backup.prune_failed`). Files the app's UID can't read fail the volume part ("some files on the volume could not be read"), and the set shows `partial`. Restore of a volume is phase 2: the data is in the repo and downloadable; there's no restore endpoint yet. Job spec, quota widening and NetworkPolicy details: `design/backups.md` "Moved from ADMIN_GUIDE (2026-12-04)".

### Owner downloads (export)

`POST /apps/{id}/backups/{run_id}/download` queues a `trigger=export` run; a whole-backup download (`POST /apps/{id}/backups/sets/{set_id}/download`) produces one `.tar.gz` package with a `MANIFEST.json` (stamped with `PICOPAAS_VERSION` from `picopaas-env`, default `dev`). The owner polls `GET /apps/{id}/backups/exports/{export_id}` and gets a 10-minute presigned link. Exports are deleted after `BACKUP_EXPORT_TTL_SECONDS` (3600). Limits: 3 downloads per app per hour, one active export per app, one package Job at a time platform-wide, a volume snapshot over `BACKUP_VOLUME_EXPORT_MAX_BYTES` (1 GiB) refused. The namespace ephemeral-storage quota in `backup.yaml` is 4Gi to fit the scratch space. Audit `backup.download` / `backup.export_succeeded` / `backup.export_failed`. Job internals: `design/backups.md` "Moved from ADMIN_GUIDE (2026-12-04)".

Backup audit actions (creating, deleting and downloading backups are all logged; details never hold a URL, object key or credential):

| Action | Actor | When | Detail |
|---|---|---|---|
| `backup.create` | the owner, or system | manual POST; scheduled enqueue; final backup on app delete (one row per enqueue, not per kind) | `trigger=manual\|scheduled\|final set=<id> kinds=db,bucket,volume` |
| `backup.succeeded` / `backup.failed` | system | a backup run ends | `run=<id> <kind> <trigger>` |
| `backup.pruned` / `backup.prune_failed` | system | after a successful db/bucket backup, `forget --prune` removed snapshots beyond the policy; for a volume, the separate prune run ends | `run=<id> kind=<kind> keep=daily:1,weekly:1,monthly:1` |
| `backup.purged` | system | the 14-day purge of a deleted app's repos, success or failure | `run=<id> kind=<kind> result=succeeded\|failed` |
| `backup.delete` | the owner or an admin | `DELETE /apps/{id}/backups/{run_id}` or `.../sets/{set_id}` accepted | `run=<id> kind=<kind> snapshot=<8 chars>`; for a set `set=<id> runs=<ids> kinds=<kinds>` |
| `backup.deleted` / `backup.delete_failed` | system | the MODE=forget Job ends (one per part) | `run=<id> kind=<kind> snapshot=<8 chars> delete_run=<id> [set=<id>]` (+ `: <error>` on failure) |
| `backup.download` | the owner | a new export is requested | `run=<id> kind=<kind> export=<id>`; for a package `set=<id> kinds=<kinds> export=<id>` |
| `backup.download_link` | the owner, or an admin (detail ends `admin`) | each time `GET .../backups/exports/{id}` returns a presigned link | `export=<id> run=<id> [set=<id>] kind=<kind> expires_in=600` |
| `backup.export_succeeded` / `backup.export_failed` | system | the export job ends | |
| `backup.export_deleted` | system, or the user who deleted the backup | the 1-hour sweep removed an export file (system), or its backup was deleted (user); one row per export | `export=<id> run=<id> [set=<id>] reason=expired\|backup_deleted` |
| `backup.restore`, `backup.restore_succeeded` / `_failed` | admin / system | admin restore | |
| `backup.restore_requested` | owner or member | owner self-serve restore (`backup.restore_succeeded` / `_failed` follow) | |
| `backup.config_changed`, `backup.retained` | owner / system | settings change; repos kept after app delete | |

### Going live needs: republish the backup image (backup-image workflow), re-pin `BACKUP_IMAGE` in `picopaas-env`, and deploy (migration `e5b1c7d9a2f4`, quota change)

Monitoring: `GET /admin/backups` and the `backups` block of `GET /admin/health` give ok / pending / stale (no success in
36 hours, 8 days for weekly) / failing counts, repo bytes against the cap and per-app detail. A failed run also adds a
`backup_failed` event to the app and an audit row (`backup.failed`, actor system).

Deleting an app: when scheduled backups are on for it, the platform takes one final backup (the delete waits for it, at most two hours; a failure doesn't block
it). When they're off (the opt-in default) no final backup is taken and the delete doesn't wait, but repositories left by earlier manual backups are still kept 14 days and purged (deliberate: a disabled app's owner declined automatic protection, and a final backup of a never-backed-up app would store data nobody asked us to keep). Either way the platform keeps the repositories for 14 days, then purges them (`backup.retained` is audited). Purge forgets all snapshots and prunes the
data; restic's small config and key files stay in the bucket. DigitalOcean's own managed-database backups remain the
disaster layer underneath.

Restore is manual until phase 2: read the snapshot with restic using the repo URL and the decrypted password (an admin
tool for this ships with phase 1b).

## Scaling

- **More compute:** add nodes (or raise the autoscaler maximum and set `MAX_NODES` to match). Apps request a small
  CPU/memory slice and are capped higher, so density is set by requests: node allocatable divided by the default
  request, minus the platform and add-ons. Plan a handful of apps per small node; Health reports capacity against limits.
- **More databases:** register another server of the same engine and raise capacity by `max_databases`. Keep
  per-app connection caps times databases within each server's connection limit; the connection budget, not disk, is
  usually the first wall (especially on small PostgreSQL servers).
- **More buckets:** limited by your provider's bucket-per-account cap.
- **Platform replicas:** run two or more for availability. Only the lock holder runs the reconciler and quota jobs, so
  extra replicas add API capacity and failover, not reconcile speed. Run a PodDisruptionBudget once you have two nodes.
- **Single node:** recycling a node (provider upgrades, autoscaling) causes a brief blip, and all platform replicas
  share it. Spread across nodes for real availability.
- **Costs and caps:** budget every new paid resource before adding it.

### Failed backups and the sweeper

Every `BACKUP_SWEEP_MINUTES` (10) the leader runs `app/backup_sweeper.py`. It fails runs stuck in `running`/`queued` whose Job is gone or past its deadline ("interrupted (platform restart or job lost)", with an app event; a Job that finished while the API was down is recorded normally), puts a stuck `deleting` backup back to `succeeded`, deletes unmatched backup Jobs, pods and per-run Secrets (platform and `app-*` namespaces, older than 15 min), aborts incomplete multipart uploads older than 24 h, and removes empty sets, dangling set links and exports of vanished runs. Tunables (defaults in `app/config.py`): `BACKUP_SWEEP_LIMIT` (50 objects or rows per phase per sweep), `BACKUP_QUEUED_MAX_SECONDS` (12 h, a queued run older than this never got a slot), `BACKUP_ORPHAN_MIN_AGE_SECONDS` (900), `BACKUP_STALE_UPLOAD_SECONDS` (24 h). Volume sizes shown to owners are measured by small stat Jobs at most every `VOLUME_STAT_INTERVAL_SECONDS` (900), each stopped after `VOLUME_STAT_DEADLINE_SECONDS` (120). Restic snapshots with no DB row and repo prefixes with no config row are never deleted, only listed as `orphan_repos`. Deletions are audited as `backup.orphan_cleaned` (counts only). The last result is `sweeper` in `GET /admin/health/backups` (`last_run_at`, `cleaned`, `errors`, `orphan_repos`). Details: `docs/design/backups.md` section 11.

## Backups and upgrades

- **Platform database:** the most important data. Use your provider's daily backups or your own dumps and test a
  restore. The in-cluster MySQL manifests include a nightly dump job.
- **App databases:** same servers, same backups. A restore brings back every tenant database on that server.
- **Blob storage:** buckets aren't backed up by the platform; tell owners.
- **Key copy:** keep `FERNET_KEY` and the provider credentials in a secret manager.
- **Upgrades:** build and publish a new platform image, then roll the Deployment. Migrations run in an init container before the start and
  only move forward, so prefer a forward fix when a migration has shipped. `kubectl rollout undo` works for a rollback
  that has no migration. Cluster upgrades recycle nodes; pick a quiet window.
- **Migrations:** the `migrate` init container does them. By hand: run the platform image with the argument `migrate` and the
  platform's environment.

## Runbooks

### Stuck deploy

Open the app's page for its status message and logs. A rollout not ready after 10 minutes fails with a
reason, then retries after 1, 5, 15, then every 60 minutes. For platform problems read the platform pod logs and
events. Typical causes: image pull failure, wrong port, a health check path that never returns 2xx, no free database
slot, unreadable secrets (wrong Fernet key). **Restart**, or saving the app, retries at once.

### Over-quota app

The app shows an over-cap badge. The owner frees space (`TRUNCATE`/`DROP`, **Free up space** for
buckets). To unblock them yourself, raise the quota in the app's limits. A PostgreSQL app past the stage-2 multiple has
had `CONNECT` revoked; it returns once the size falls below the cap or the quota is raised.

### Unknown hosts and suspended apps

An unknown host under your domain hits a low-priority catch-all Ingress and gets
the platform's 404 page. A suspended app has its Ingress removed (the Deployment stays at zero replicas), so its host
falls through to the same catch-all, which answers 503 with a suspended page.

### Teardown and rebuild

Deleting an app removes its namespace, database and bucket. After rebuilding a lost cluster,
install the add-ons, point DNS at the new load balancer and start the platform with the same database and keys: the
reconciler recreates every running app from the database. Delete a stale load balancer left by the old cluster if
names clash. If a database server was lost, restore it from backup first. Verify with `/healthz`, a login, the Health
page and one app.

## Security model

- **Tenant isolation:** each app has its own namespace with default-deny NetworkPolicies, then allows ingress from the
  ingress controller, DNS, the public internet and the database port. The internet allowance excludes private,
  link-local and reserved ranges and common abuse ports.
- **Pods:** run non-root with no privilege escalation; images that name a user are forced to a fixed UID.
- **Platform ServiceAccount:** writes inside `app-*` namespaces only through per-namespace RoleBindings, with an
  admission policy blocking bindings elsewhere. See `deploy/README.md` for the RBAC details.
- **Secrets:** Fernet-encrypted at rest; shown to their owner only. The audit log never stores them.
- **Accounts:** signups need admin approval; login and signup are rate limited; passwords are hashed.
- **Databases:** each app gets its own database and user with a connection cap, TLS required and the CA verified.

### Accepted risks

Review these for your own threat model; the test notes are in [PENTEST.md](PENTEST.md).

- A single node means node recycling causes brief downtime.
- The platform ServiceAccount can create, patch and delete Namespaces cluster-wide, and can read Secrets cluster-wide.
- If database servers share a network, tenant egress allows that whole network on the database port. Valid credentials
  are still needed; narrowing to each server's address means pinning managed IPs.
- On PostgreSQL, a tenant owns schema `public`, so trusted extensions such as `dblink` and `postgres_fdw` can open
  outbound TCP from the database server. They still need credentials on the target. Tenants can also read other apps'
  database and role names (not data or password hashes).
- A failed database or bucket delete during app deletion is logged and ignored, so provider-side orphans are possible.
- A public Kubernetes API unless your provider lets you restrict it to known networks.
- Blob storage credential theft isn't a goal of the platform's isolation.
