# PicoPaaS Architecture

Status: hosting approved (managed variant). This is a design record: §1 and `docs/deployment/` have the current numbers.
Cost figures in §1 were checked on 2026-10-20.

> **2026-10-19 cap change:** Chas lowered the platform caps to bucket 100 MB (was 250), DB 50 MB (was 100), image 256 MB
> (was 512; later restored to 512 MB so a persistent-uploads Ghost fits), CPU limit 200m (was 250m, briefly 100m — raised back to 200m 2026-10-20 after the Ghost load test showed Node SSR is CPU-bound), RAM limit 384Mi (was 512Mi); default requests stay 64m/128Mi. `bootstrap.md` still shows the
> old numbers and is pending his update. Single source of truth: `app/config.py` (env-overridable). Older figures below were updated in place.

## 1. Hosting cost

Prices checked 2026-10-20 (list prices, USD, before tax). History: this section used to plan a "lean" ~$30/mo setup
(no load balancer, in-cluster MySQL). Chas approved the managed variant instead (2026-10-19), so the
numbers below are what actually runs. `infra/variables.tf` is the source of truth for sizes.

| Item | What runs | Monthly |
|---|---|---|
| DOKS control plane | non-HA, NYC3 | $0 |
| Worker node | 1 × `s-2vcpu-4gb-amd` (Premium AMD, 2 vCPU / 4 GB) | $28 (*) |
| Managed MySQL | `db-s-1vcpu-1gb`, MySQL 8.4, single node, NYC3 (platform DB + MySQL app DBs) | $15.15 |
| Managed PostgreSQL | none since 2026-11-10 (torn down by Chas to save cost; was `db-s-1vcpu-1gb`, `picopaas-pg-nyc3`, request 0006; `use_managed_postgres = false`) | $0 (was $15.15) |
| Load balancer | 1 × regional DO LB (created by the Traefik Service) | $12 |
| Spaces | 1 subscription (bucket `pico-paas-s3-a` in ATL1 plus one bucket per blob-storage app) | $5 |
| DNS, VPC, GHCR (public images), Terraform Cloud (state only), GitHub Actions (public repo), Let's Encrypt | | $0 |
| **Baseline** | | **about $60.15** |
| **Worst case** (autoscaler at `max_nodes = 2`) | + 1 node while it is up | **about $88.15** |

(*) Confirmed by Chas from the DO bill (2026-10-20); DO's public pages don't list this size.

### What drives cost up
| Driver | Effect |
|---|---|
| Second node (autoscaler, up to `max_nodes = 2`) | +$28/mo while it exists (billed per second, so less if it scales back down) |
| Spaces storage beyond 250 GiB | +$0.02/GiB/mo. Unlikely: 100 MB × 100 buckets is about 10 GB |
| Spaces egress beyond 1,024 GiB | +$0.01/GiB. Unlikely at these caps |
| Spaces bucket count | Not a cost: DO's account limit is 100 buckets (see §3), so about 100 apps with blob storage is the wall. Raising it is a support request |
| Bigger MySQL | Standard plans: 2 GiB $30.45, 4 GiB $60.90 (+$15.30 and +$45.75 over today). Extra disk $0.215/GiB. A second 1 GiB server adds $15.15 |
| Load balancer | Flat $12. No bandwidth charge on regional LBs |

### Per-app marginal cost
About $0 until the node is full. An app requests 64m CPU / 128Mi and is capped at 200m / 384Mi, so one 4 GB node holds
roughly 8 to 12 apps next to the platform. After that each extra node ($28) holds about 8 to 12 more, which is
**about $2.50 to $3.50 per app per month**. A database adds nothing (about 25 app DBs fit one MySQL or PostgreSQL server). A bucket
adds nothing inside the Spaces allowance.

### Sources
- Load balancer $12: https://docs.digitalocean.com/products/networking/load-balancers/details/pricing/ and https://www.digitalocean.com/pricing/kubernetes (2026-10-20).
- Spaces $5, 250 GiB, 1,024 GiB egress, $0.02/GiB and $0.01/GiB overage: https://docs.digitalocean.com/products/spaces/details/pricing/ (2026-10-20).
- MySQL 1 GiB $15.15, 2 GiB $30.45, 4 GiB $60.90: https://www.digitalocean.com/pricing/managed-databases (2026-10-20). DO's docs page
  (https://docs.digitalocean.com/products/databases/mysql/details/pricing/) says "from $15.00"; we use the pricing page.
  Neither page prices the exact slug `db-s-1vcpu-1gb` separately, so treat $15.15 as the Regular 1 GiB plan.
- DOKS control plane free (HA $40): https://www.digitalocean.com/pricing/kubernetes (2026-10-20).
- Node $28: confirmed by Chas from the DO bill (2026-10-20). DO's public pages don't list Premium AMD 2 vCPU / 4 GB; the
  same-size Regular Droplet is $24 (https://www.digitalocean.com/pricing/droplets).
- Droplet transfer allowance for the node is not counted; app egress is small at these caps.

CLAUDE.md's hard rule still says "under $40/mo". The approved setup is about $60.15 (managed PostgreSQL added 2026-10-22 for +$15.15, torn down again 2026-11-10), tracked in `docs/QUESTIONS.md`.

## 2. Components

```
               *.picopaas.xyz (wildcard A → DigitalOcean load balancer)
                                │
                     Traefik (behind the load balancer, ports 80/443)
              default cert (TLSStore) = wildcard *.picopaas.xyz (cert-manager, DNS-01 via DO)
                ┌───────────────┴──────────────────┐
     platform.picopaas.xyz                 <pet>-<7char>.picopaas.xyz
   ns: picopaas-system                    ns: app-<id>  (one per app)
   ┌──────────────────────┐               ┌───────────────────────────┐
   │ api (FastAPI)        │──k8s API────▶ │ Deployment (1 replica)    │
   │ ui  (Vue, built into │               │ Service / Ingress         │
   │      the api image)  │               │ Secret (env + refs)       │
   │ reconciler (in api)  │               │ ResourceQuota/LimitRange  │
   └──────────┬───────────┘               │ NetworkPolicy (deny-all + │
              │                           │  traefik + mysql)   │
   ns: picopaas-data                      └───────────────────────────┘
   MySQL 8 StatefulSet ── db `picopaas` (platform) + db `app_<id>` per app
   DO Spaces ── bucket `pp-<id>` per app, per-bucket access key
```

### Platform service (Python + Vue, modeled on seaburr/tribal)
- FastAPI, SQLAlchemy 2, Alembic, PyMySQL, bcrypt + JWT session cookie, plus API keys for CLI/YAML use.
- Vue 3 + Vite + Pinia + Tailwind, built into the same image (same layout as tribal).
- **UI conventions** (the 2026-11 redesign; keep new screens to these): a collapsible left tree is the only navigation
  (Projects > project > app, Kaisen, Templates, Docs, Administration; it is a top bar with a Menu button under 760px)
  and the tree selects the project, so there is no project picker; every action is a text button or link, no icons;
  content is flat sections and tables, not cards; row actions are short text links (Health, Settings, Delete);
  dark and light themes via CSS variables (dark text `--fg` #d4d4d8, muted `--mut` #a0a5ac, kept soft for contrast without glare);
  one primary button per page, secondary buttons outlined, row actions plain text, danger styling only inside danger zones;
  usage is shown as gauges (label, value/limit, bar ok, warn from 75%, err from 90%) with a trend for CPU and memory;
  the docs page is wide with prose capped near 75ch; page width comes from `page-main`, never a per-page `max-w-*`.
  Kaisen's build page is a chat with a right rail and a pinned composer (Enter adds a line, Ctrl/Cmd+Enter sends).
  The user-facing description is in `USER_GUIDE.md`.
- Tests use pytest with the real login flow and no auth mocks. K8s, MySQL-admin, and Spaces clients sit
  behind thin interfaces with fake implementations for unit tests. CI also runs a MySQL integration job.
- Two replicas serve the API; the one holding a MySQL `GET_LOCK` also runs the in-process reconcile
  loop (APScheduler), with no separate operator. Desired state lives in the platform DB, and the loop converges k8s, MySQL, and Spaces toward it.

### Tenancy and isolation
- **Compute:** one namespace per app with a `ResourceQuota` (limits.cpu=400m, limits.memory=768Mi (2x the 200m/384Mi per-pod limits), pods=2
  to allow rolling updates; also `ephemeral-storage` requests/limits.ephemeral-storage at 2x the per-pod **250 MB scratch-disk** cap
  (`EPHEMERAL_LIMIT_MI`, request 64Mi; a pod over it is evicted -> `status_reason=disk`, retryable)). A `LimitRange` sets defaults. PodSecurity `restricted` is enforced.
  **Ceiling vs. owner choice (2026-11-05):** the numbers above are the platform defaults, which are the *ceilings*. An admin can raise or lower them per app (`resources.ceilings`), and the app owner can pick lower values for CPU, memory, scratch disk and bucket quota with sliders (`owner_*` columns on `apps`, NULL = follow the ceiling). What runs, and what the pod limits, LimitRange and ResourceQuota are sized from, is `resources.effective` = `min(owner, ceiling)`; requests are clamped to the limit. So an admin lowering a ceiling wins over an owner's choice, raising it leaves the choice alone, and an owner can never exceed an admin's grant. Floors (`OWNER_*_MIN_*` in `app/config.py`, higher for memory and scratch with a volume so the backup pod fits) never exceed the ceiling. Owner changes are rate-limited per app because each rolls the pod. Scheduling capacity (the "~12 apps" figure in section 3) is driven by requests, which sliders only ever lower.
  `automountServiceAccountToken: false`. Default-deny NetworkPolicy: ingress only from the Traefik namespace, egress
  to the internet and to MySQL on 3306, and no traffic to other app namespaces (DOKS uses Cilium, which
  enforces NetworkPolicy).
- **No root images (decided by Chas, 2026-10-18):** pods run with `runAsNonRoot: true`, so an image whose
  default user is root won't start. The deploy API should check the image config's `User` field ahead of
  time and reject root images with a clear 422 instead of letting the pod fail. Docs should show a
  `USER` line example. A named non-root user (kubelet can't verify it) is accepted and forced to
  `runAsUser`/`runAsGroup` = `NAMED_USER_RUN_AS_UID` (10001, `apps.run_as_uid`). Every app namespace also
  carries Pod Security Admission `enforce: restricted` (+ `enforce-version: latest`) as a backstop.
- **DB:** per-app databases are MySQL or PostgreSQL, chosen by `resources.db_engine` (`mysql` default, `pg`; immutable once the DB exists). The platform's own control-plane DB stays MySQL.
  PostgreSQL: a per-app database owned by admin plus a dedicated LOGIN role `app_<id>` with `CONNECTION LIMIT 5`, `REVOKE ALL ... FROM PUBLIC`, CA-verified TLS on port 25060.
  MySQL: one database plus one user per app (`GRANT ALL ON app_<id>.*`), `MAX_USER_CONNECTIONS` = `MAX_DB_USER_CONNECTIONS` (default 10, app/config.py; re-applied to every existing app user by `ALTER USER` on each reconciler sweep, so raising it self-heals),
  and a random 32-char password. MySQL has no per-database quota, so the reconciler polls
  `information_schema.TABLES` and, above 50 MB, revokes INSERT/UPDATE/CREATE/ALTER (leaving SELECT/DELETE/TRUNCATE/DROP so the
  user can clean up) and flags the app in the UI. DB is polled every 60s (`DB_QUOTA_POLL_SECONDS`) and
  re-enforced on every poll while over, because REVOKE does not touch open sessions: the provider also KILLs the
  user's sessions (in-cluster MySQL: `picopaas_ops.kill_app_sessions`), and if that can't be confirmed the app's pod
  is rolled once, which closes its connections.
- **Blob storage:** one Spaces bucket per app with a per-bucket read/write key. Spaces has no quotas, so the
  reconciler sums object sizes (every 5 min), and above 100 MB it swaps the key to read-only and flags the app.
  The old key is revoked once the app has rolled to the new one, and after about 10 minutes even if its new pod can't start. An over-cap app can't delete with a read-only
  key, so `POST /apps/{id}/storage/delete` deletes with the platform's credentials and restores the key at once.
  ⚠ Spike needed: per-bucket keys were UI-only at GA (Jan 2025). Confirm the DO API (`/v2/spaces/keys`) supports them now.
  Fallback: a shared bucket with a platform-side presigned-URL proxy.
- **Image size:** before deploying, the API reads the registry manifest and rejects the image if the summed
  compressed layer size exceeds 512 MB. Private images are read and pulled with a login per app and registry
  (`docs/design/private-images.md`).

### Public exposure (Chas, 2026-10-18)
Goal: the **DB server and Spaces** shouldn't be reachable from the public internet. The Kubernetes API
staying public is fine for now. `control_plane_allowed_cidrs` exists in Terraform but is off by default.
- **MySQL: private.** In-cluster ClusterIP only, or managed MySQL with trusted sources = the cluster only.
  The DO firewall refuses everything else, so the public hostname is unusable from outside.
- **Spaces: as private as DO allows on this budget.** The endpoint is inherently public (DO has no VPC
  endpoint for Spaces). Buckets are private and keys are per-bucket. Restricting by source IP would need
  bucket policies, which DO doesn't support with per-bucket keys, *and* a static egress IP (a DO NAT gateway,
  extra monthly cost). Revisit if DO ships VPC-only Spaces access. Credential theft is out of scope,
  and there's a credential-rotation action in the UI.
- **Nodes:** no inbound except 80/443, which come through the load balancer.
- Pentest items 8 and 10 (use of stolen creds) are informational, not blockers.

### Abuse & moderation (Chas, 2026-10-19)
- Search indexing (Chas, 2026-12-23, qualifies the old blanket noindex): the app itself (SPA, sign-in, dashboard, `/api`, `/admin`, `/docs`, every other path, the platform host) stays `noindex`. Only the apex landing page and `/privacy` may be indexed, and only when the admin setting `public_pages_indexable` is on (default off, so self-hosters keep today's behavior; production turns it on). Then the apex publishes `robots.txt` (search and answer bots allowed on the public paths, AI training bots blocked), `sitemap.xml` and `llms.txt`. Code: `app/seo.py`.
- Audience is an internal team, not the public.
- Signups are inert until the platform admin approves them.
- The platform admin can suspend or delete users and apps. An audit log records these actions.
- SMTP egress (ports 25/465/587) is blocked by NetworkPolicy.
- Apps and the platform live on the separate throwaway domain `picopaas.xyz`, which protects seaburr.io's reputation.
- `hostUsers: false` (user namespaces) was considered and not adopted.

### Reference variables
If an app requests a DB or blob storage, the platform exposes reference variables the user maps onto their
own env names, e.g. `DATABASE_URL: ${{ db.url }}`:
- `db.host`, `db.port`, `db.name`, `db.user`, `db.password`, `db.url`, `db.ca_cert`, `db.ca_cert_body`, `db.ca_file`, `db.tls`
- `storage.endpoint`, `storage.region`, `storage.bucket`, `storage.access_key`, `storage.secret_key` (`storage.endpoint` is a full URL, e.g. `https://atl1.digitaloceanspaces.com`)

A value may be literal text with up to `ENV_MAX_REFS_PER_VALUE` (16) refs mixed in and is at most `ENV_VALUE_MAX_BYTES` (8192 bytes, 422 above); `env_refs.resolve` substitutes in one pass
over the original value and never re-scans inserted text. For an app with a database whose `DbServer.ca_cert` is set,
the reconciler renders a second Secret `app-<id>-dbca` (key `db-ca.pem`) and the Deployment mounts it read-only as a
directory at `/etc/picopaas` (no `subPath`, so a rotated CA propagates; `defaultMode` 0444); `db.ca_file` resolves to
`/etc/picopaas/db-ca.pem`. With no CA the Secret is deleted. The path is reserved: volume mount paths under it are refused.

User secrets and resolved refs go into the app namespace's k8s Secret. In the platform DB they are
encrypted at rest with Fernet, keyed by a platform secret.

### YAML spec (v1)
```yaml
apiVersion: picopaas/v1
name: my-app              # display name only; hostname is generated
image: ghcr.io/me/app:1.2
port: 8080
resources: { db: true, storage: false }
env:
  LOG_LEVEL: info
  DATABASE_URL: ${{ db.url }}
secrets:                  # values supplied separately (UI or `--secret K=V`), never in the file
  - API_TOKEN
```

### Users and roles
- The first registered user becomes `platform_admin`. Everyone after that is `user`.
- `user.app_limit` defaults to 1. The platform admin can raise it per user in the admin UI, up to the hard max.
- **Hard per-account app cap** (`MAX_APPS_PER_USER`, default 5, app/config.py) applies to users. Platform admins have their own pair: `ADMIN_DEFAULT_APP_LIMIT` (5, the floor) and `MAX_APPS_PER_ADMIN` (10, the cap). Effective limit = `min(app_limit, max)` for users, `min(max(app_limit, admin default), admin max)` for admins (`resources.effective_app_limit`); both pairs are editable in Admin > Settings. Enforced at create only (existing apps are never deleted); `PATCH /admin/users/{id}` rejects `app_limit` above the target's cap (422). `/auth/me` returns `max_apps` and `app_limit_effective`.

### DNS and TLS
- Hostname format: `<adjective>-<animal>-<7 chars of [a-z0-9]>.picopaas.xyz`, with a uniqueness check in the DB.
- One wildcard A record `*.picopaas.xyz`. Explicit records that already exist still take precedence.
- One wildcard cert from cert-manager + Let's Encrypt, DNS-01 via the DO solver. It's the ingress default
  cert, so there's no per-app issuance and no LE rate-limit risk.

### IaC
- Terraform (DO provider) handles the cluster, node pool, firewall rule (80/443 to nodes), Spaces, and DNS.
  State and runs live in Terraform Cloud (org `seaburr`, workspace `picopaas`), the same as Chas's other projects.
- Helm/manifests in `deploy/` cover Traefik, cert-manager, MySQL, and the platform itself.

**Decision (Chas, 2026-10-19):** ingress-nginx is retired upstream, so the ingress controller is **Traefik**
(official chart, ns `traefik`, IngressClass `traefik` as default) using the standard Kubernetes Ingress API only (no
Gateway API, no IngressRoute). Traefik's CRDs are installed solely for the `default` TLSStore, which serves the
cert-manager wildcard cert (secret in ns `traefik`) to per-app Ingresses that have hosts-only `tls`.

## 3. Scaling

Principle: **the platform tracks capacity and tells the platform admin when more is needed, but never buys
infrastructure by itself.** Every new paid resource still goes through a `docs/requests/` approval
(bootstrap budget rule). What the platform does automate is *placement*: putting each new app on a
server that has room.

### What runs out first

| Resource | Unit we add | Capacity per unit | Ceiling signal |
|---|---|---|---|
| Compute | +1 node (`s-2vcpu-4gb-amd`, $28) | ~12 apps (requests 64m/128Mi, limits 200m/384Mi) | Pending pods / node allocatable |
| MySQL / PostgreSQL | +1 DB server per engine (managed 1 GiB, ~$15) | **~25 app DBs**, limited by connections: 76 max ÷ ~10 per app user (cap is a ceiling, not a reservation), oversubscribed. Disk alone would fit ~200 × 50 MB | allocated DBs ≥ 80% of `max_databases` |
| Spaces | the account limit, not money | **100 buckets per account**: a hard wall at ~100 apps with blob storage | bucket count ≥ 80 |

### Compute
The DOKS node pool gets `auto_scale = true` with `min_nodes = 1` and `max_nodes` set by Chas. That's
the spending ceiling, built into Terraform. The cluster autoscaler adds a node when app pods can't be
scheduled and removes it when nodes are idle. This is the only automatic scale-out, and it's bounded by an approved `max_nodes`.

### Database: many servers, one placement table
- `db_servers` table: each registered MySQL or PostgreSQL server (an `engine` column says which; host, port, encrypted admin creds, `max_databases`,
  status `active | draining`; `full` is a legacy value that behaves like `draining`). The first server comes from Terraform. More are added by the
  platform admin in the admin UI after a request is approved, or by Terraform outputs.
- `app_databases` table: which server each app's DB lives on (`db_server_id`), plus its size and quota flag.
  The reconciler builds the reference variables (`db.host`, `db.url`, …) from that row, so apps on different
  servers simply get different hosts.
- **Placement** (`app/db_placement.py`): a new DB goes on the `active` server of the app's engine with the most free slots (placement is per-engine). If
  there's no room, the deploy fails with a clear "no database capacity" error and the platform admin is alerted.
- **Tracking:** the reconciler's quota poll (it already measures per-DB size for the 50 MB cap) also
  rolls up per-server counts and bytes. When a server reaches 80%, the admin dashboard shows a banner and
  the platform logs a "capacity request" containing the text of a new `docs/requests/` entry
  (what / why / cost) to send to Chas.
- **Draining:** setting a server to `draining` stops new placements. Moving existing DBs between servers
  (dump → restore → swap secret → restart app) is a later admin action, not v1.
- Every server is the same kind of thing to the platform (per engine). In-cluster MySQL (the earlier, cheaper option) and managed MySQL
  can coexist, so mixing them later costs nothing.

### Spaces
The 100-bucket account limit hits before cost does. Before ~80 blob-storage apps, either ask DO
support for a higher limit (free), or switch to one shared bucket with per-app prefixes and access
through platform-signed URLs. The `ObjectStore` interface hides which one is in use, so apps don't change.

### Platform itself
Two replicas run (HA, 2026-10-19), so deploys and node drains don't take the API down. The reconciler uses a MySQL
`GET_LOCK`, so only one replica runs the loops.

## 4. Decisions on earlier open questions
New questions go in `docs/QUESTIONS.md`. Decided so far:
1. Hosting variant: managed MySQL and a load balancer (approved 2026-10-19), not the in-cluster "lean" setup.
2. Domain: the throwaway `picopaas.xyz`; never touch TXT records.
3. Region: NYC3 for compute and MySQL (ATL1 had no DOKS capacity, 2026-10-19); Spaces stays in ATL1. The node is
   `s-2vcpu-4gb-amd` ($28/mo, confirmed from the DO bill 2026-10-20).
4. Autoscaler `max_nodes = 2` (approved), so the worst case is +$28/mo over the static setup.

## Key management (2026-10-19)
`FERNET_KEY` encrypts every secret stored in MySQL (env-var secrets, app DB passwords, blob storage keys, DB server admin
passwords). The session signing key is derived from it unless `SECRET_KEY` is set. The key lives in the GitHub repo
secret `PICOPAAS_FERNET_KEY`; `bootstrap.yml` writes it into `picopaas-env`. It must never be generated per cluster:
a cluster replacement on 2026-10-19 did that and orphaned the encrypted data. Rotation (MultiFernet re-encrypt) is
implemented; see `docs/deployment/runbooks.md`.

## Locking and caps (K174)
Cap and last-one checks take a row lock (`FOR UPDATE`) that must be the first statement of its transaction (`app/db_locking.py`), or the checks after it must be locking reads, because MySQL REPEATABLE READ fixes the read view at the first plain SELECT. A test-suite guard enforces it. Rule, pattern and guard: `docs/DEVELOPMENT.md`.

## Auth throttling and security headers
- `/auth/login` and `/auth/register` are throttled by `app/ratelimit.py` using the `auth_throttle` table (fixed windows, hashed keys), so the limit holds across replicas. Login: 10 failures per email / 15 min (primary control, no IP dependence; applies identically to unknown emails; success clears it) and 30 per client IP (`LOGIN_IP_MAX_FAILS`). Register: 10 attempts per client IP / hour (`REGISTER_IP_MAX`). Wrong `ROOT_MANAGEMENT_KEY` attempts: 5 per client IP / 15 min (`ROOT_KEY_MAX_FAILS`; the right key is never blocked). Bearer tokens matching no API key: 30 per client IP / minute and 300 / hour (`INVALID_API_KEY_IP_MAX_PER_MINUTE`, `_PER_HOUR`), then 429 for wrong keys only (a valid key is never blocked by this); also counted in one global per-minute row for the security alert. All env-overridable. 429 + `Retry-After`. Store errors fail open (logged). Valid API-key traffic has its own per-key budget.
- Client IP = rightmost `X-Forwarded-For` entry (Traefik discards client-supplied XFF and writes the peer it saw). Measured 2026-11-18 with a throwaway echo app: the peer Traefik sees is the real client address, because the Traefik Service uses `externalTrafficPolicy: Local` and the DO LB (TCP mode) preserves the source IP; a forged `X-Forwarded-For` was dropped. PROXY protocol is therefore not needed (and was not enabled). Per-IP buckets are per client; in-cluster callers (Kaisen previews, tenant-to-tenant via the Traefik pod short-circuit) appear as pod IPs.
- Every response carries HSTS, nosniff, X-Frame-Options DENY and an enforcing CSP (`/docs`, `/redoc` exempt from CSP: they load a CDN).

## TLS policy (2026-12-03)
- One Traefik `TLSOption` named `default` (`deploy/traefik/tlsoption.yaml`, ns `traefik`) applies to every router without an
  explicit option: all tenant Ingresses, custom domains and the platform. TLS 1.2 minimum; TLS 1.2 limited to the AEAD ECDHE
  suites `ECDHE-{RSA,ECDSA}-AES128-GCM-SHA256`, `-AES256-GCM-SHA384`, `-CHACHA20-POLY1305` (the ECDSA ones only matter if an
  ECDSA cert ever appears; certs are RSA-2048 from Let's Encrypt). No CBC, no RSA key exchange. TLS 1.3 cipher suites are not
  configurable in Go and are all fine. Before this, TLS 1.0/1.1 were already rejected but the two CBC suites
  (`ECDHE-RSA-AES128-SHA`, `-AES256-SHA`) were accepted.
- `curvePreferences` is deliberately unset: setting it replaces Go's defaults, which since Go 1.24 include the hybrid
  post-quantum group X25519MLKEM768 (Traefik v3.7.14 negotiates it; proven again locally with the policy applied). `sniStrict`
  is deliberately unset: an unknown host must still be served the default cert so the edge path block and the 503/404 pages
  work.
- Applied by `kubectl apply` from `deploy.yml` and `bootstrap.yml`, not by the Traefik chart, so a normal deploy changes it
  without a helm run (the chart has `tlsOptions`, unused on purpose: one owner).
- Checked daily by the `tls-policy` workflow (`scripts/tlscheck/main.go`, Go crypto/tls): fails on TLS 1.0/1.1, any TLS 1.2
  suite outside the list, or TLS 1.3 not negotiating X25519MLKEM768. Runbook: `docs/deployment/runbooks.md` "TLS policy".

## Health advisor (phase 1, 2026-11-12)
Rule-based, no LLM, $0. Design and later phases: `docs/research/health-advisor-2026-11-11.md`. Phase 1 is read-only and built from rows we already have: `app/advisor.py` (16 pure rules over an `AppFacts` struct, thresholds in `ADVISOR_*` config, caps from `app/resources.py`), `app/routers/advice.py` (`GET /apps/{id}/advice`, `GET /admin/advice`). No migration, no scheduler job, no cluster call, no new permission, no dismiss, no stored findings. Applying a suggestion goes through the existing owner endpoints (`PATCH /apps/{id}`, `POST /apps/{id}/rollback`) after a confirm in the UI. At a ceiling a finding carries no action and no upsell. Phase 2 (hourly rollup and stored findings) and phase 3 (new data sources) are not started.

## Production hardening (deferred 2026-10-20)
This is a hobby/dev deployment. Before any real production use (tracked in docs/QUESTIONS.md):
- **Scope the cloud credentials.** The API pod's `picopaas-env` secret currently holds an account-wide DigitalOcean API token and a full-access Spaces key, so a code-execution bug in the API reaches the whole DO account. Replace with a DO token scoped to only what bootstrap/the reconciler need and a Spaces key limited as far as DO allows; update the GitHub/k8s secrets and re-run bootstrap.
- **CI/CD:** protect `main` (require PRs + checks) and move the Actions secrets into a protected GitHub Environment rather than repo-level. (Left open now because the repo is private and single-maintainer.)
- The 2026-10-20 pentest pass (SSRF/rebinding, registry content verification, auth rate limiting, security headers, per-namespace RBAC, CI hardening) is already fixed and deployed; these two are the remaining account-level items.

## Alternatives considered (2026-10-23)
Curiosity studies, no action planned. Details, prices (with sources and dates) and effort estimates are in the linked docs.

- **Other clouds: staying on DigitalOcean.** Like-for-like managed Kubernetes costs about $121/mo on Azure (AKS) and
  $155/mo on AWS (EKS) against $75 on DO. Only a self-run k3s VM beats DO (Azure ~$68, AWS ~$62, less without managed
  PostgreSQL), at the cost of running our own control plane. AWS is the better fallback (native S3 keeps tenant SDKs and
  the S3-compatible contract; ~20 agent-days vs ~26 for Azure, where Blob has no S3 API). Both would let us drop the
  long-lived cloud token via GitHub OIDC and workload identity. See [research/azure-port.md](research/azure-port.md) and
  [research/aws-port.md](research/aws-port.md).
- **CRD / operator model: not needed.** The reconciler already is an operator in all but name: the platform database is
  the desired state, and a leader-elected loop converges the cluster to it every 15 s. A CRD would mainly add GitOps and
  `kubectl get apps`, but a true source-of-truth CRD needs per-tenant namespaces and kube credentials, which reverses the
  zero-kube-credentials tenant model. GitOps is not a goal for a multi-tenant platform: programmatic deploys go through the
  REST API and API keys, and later a Terraform provider (ROADMAP). See [research/crd.md](research/crd.md).
