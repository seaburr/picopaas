# PicoPaaS roadmap

Where PicoPaaS sits: a strict, multi-tenant mini-PaaS (the self-hosted Dokku/CapRover/Coolify space). These are
the next changes to make it more useful/flexible, chosen to use the infra we already run (DOKS, Traefik,
cert-manager, metrics-server, MySQL, GHCR) with no new paid resources.

## Next: January 2027

The gaps we close first, with a one-week and a one-month plan: [PLAN_2027-01.md](PLAN_2027-01.md).

## In progress / recently built

### Custom domains + automatic TLS — SHIPPED + e2e VERIFIED 2026-10-20
Verified end-to-end against a real external domain: `demo.seaburr.io` CNAME'd to the LB + ownership TXT → verify →
cert-manager issued a **trusted prod Let's Encrypt cert** (`CN=demo.seaburr.io`) first try, served over HTTPS (HTTP
301→HTTPS). The live e2e caught three gaps in running the ACME HTTP-01 solver inside a hardened tenant namespace,
all fixed (commit c2494cd): solver Service forced `ClusterIP` (tenant quota forbids NodePort); ResourceQuota grants
+1 Service / +1 Pod of headroom only when a custom domain is attached; a narrow `allow-acme-solver` NetworkPolicy
lets Traefik reach the solver pod on 8089.
Users attach their own domain (e.g. `blog.example.com`) to an app, in addition to the generated
`*.picopaas.xyz` subdomain. **Shipped shape:** `App.custom_domain*` fields + migration
`f3b8d6c4a1e9`; `app/custom_domains.py` (ownership-TXT + CNAME→LB verification via `dnspython`, behind a `Lookup`
interface); owner endpoints `PUT/POST verify/DELETE /apps/{id}/domain`; reconciler renders a second Ingress
(`app-<id>-custom`) annotated for cert-manager + tears it down when detached; a new **HTTP-01 ClusterIssuer**
(`deploy/cert-manager/clusterissuer-http01.yaml`, staging + prod) because the existing DNS-01 issuers are
DO-zone-only; UI on the app detail page. **Remaining:** apply the HTTP-01 issuer (staging first) and verify a real
cert issues end-to-end against a `seaburr.io` test subdomain (Chas adds the CNAME + ownership TXT). The original
design sketch and DNS-verification research follow (kept for reference):
- New `custom_domain` field on `App` (admin-approved, or self-serve with verification).
- The user creates a **CNAME** from their domain to the platform LB hostname (the `lb` DNS record / LB IP
  129.212.135.231). Apex domains can't CNAME — require a subdomain or an ALIAS/flattening provider.
- **Verify ownership** before provisioning: confirm the CNAME actually resolves to our LB (stops someone
  claiming a domain they don't control / domain-takeover hygiene).
- The reconciler renders an extra Ingress for the custom host and a cert-manager `Certificate` issued by
  Let's Encrypt via the **HTTP-01** solver through Traefik (both already deployed — no DNS-01, no new wildcard).
- Serve the app on both its generated subdomain and the verified custom host; the unknown-host styled-404 path
  must treat a verified custom domain as "known."
- No new infra/cost. Watch Let's Encrypt rate limits and cert-issuance failures.

#### DNS verification + not mis-issuing a TLS cert (security/network review, 2026-10-20)
Chas's question: the "special TXT record" other platforms (Vercel `_vercel`, Netlify, GitHub Pages, Cloudflare for
SaaS) ask you to add. There are **two different TXT records** people conflate, and we want to be clear which we use:

1. **Ownership pre-verification TXT** — *our* check, not the CA's. We tell the user to add
   `_picopaas-challenge.<their-host> TXT <random-token-we-generated-and-stored>`, then poll public DNS until it
   appears. This proves the user controls the zone **before** we create any routing or attempt issuance. This is the
   record most "add this TXT to verify your domain" flows are. It is independent of ACME.
2. **ACME DNS-01 TXT** — the *CA's* proof of control: `_acme-challenge.<host> TXT <per-issuance-token>`. Only needed
   if we issue via DNS-01 (required for wildcards; lets you issue before traffic cuts over). Changes every
   issuance/renewal.

**What actually prevents a bad/mis-issued cert, in order of importance:**
- **The ACME challenge is the real gate, not our TXT check.** With **HTTP-01** (our tabled choice) a cert can only be
  issued once the user's CNAME already points at our LB and Traefik serves the `/.well-known/acme-challenge/...`
  token — i.e. control is *implicit*. An attacker who doesn't route the domain to us cannot get us to mint a cert for
  it. So HTTP-01 alone already stops cross-tenant cert mis-issuance.
- **Add the ownership TXT (#1) anyway, as a gate on creating the route.** HTTP-01 proves routing, but we still don't
  want to create an Ingress / mark a host "known" for a domain the user merely typed. Verify TXT ownership first, then
  provision. This also stops a tenant from pre-claiming a host they don't yet control (first-claim hijack) and is our
  hook for **dangling-CNAME / subdomain-takeover** hygiene: re-verify periodically and tear the Ingress + Certificate
  down when the CNAME stops resolving to us or the app is deleted, so we never keep serving (or holding a cert for) a
  domain that has moved on.
- **CAA records:** the user's zone may publish a `CAA` that forbids Let's Encrypt — issuance will then fail no matter
  what. Surface this in the UI pre-flight ("add `0 issue \"letsencrypt.org\"` or remove the blocking CAA") instead of
  a silent cert-pending hang.
- **Apex domains can't CNAME** (RFC) — require a subdomain, or an ALIAS/flattening provider; don't try to issue for a
  bare apex pointed by A-record unless the user accepts they must re-point on LB-IP change.
- **Rate limits:** Let's Encrypt caps certs/registered-domain/week and has a failed-validation limit. A verify-before-
  issue flow (don't fire ACME until TXT + CNAME both resolve) keeps us well under the failure cap; use the LE
  **staging** environment while building.
- **If we ever need wildcards or issue-before-cutover**, switch that path to **DNS-01 with CNAME delegation**: the
  user CNAMEs `_acme-challenge.<host>` to a zone we control, so we never hold the user's DNS credentials and never
  need a full-access DNS API token (scoped-token principle). Not needed for the HTTP-01 per-host plan above.

Net for PicoPaaS: **ownership TXT (#1) to gate provisioning + HTTP-01 for issuance + periodic re-verification for
takeover hygiene + a CAA pre-flight.** No new infra. Sources:
[ACME challenge deep dive](https://www.namesilo.com/blog/en/domain-security/acme-challenges-deep-dive-http-01-vs-dns-01-vs-tls-alpn-01),
[BYO-domain auto-SSL / DNS-01 at scale](https://www.dchost.com/blog/en/bring-your-own-domain-get-auto-ssl-how-dns-01-acme-scales-multi-tenant-saas-without-drama/),
[custom domains for multi-tenant SaaS](https://www.dchost.com/blog/en/custom-domains-and-subdomains-for-multi-tenant-saas/).

### Terraform provider (`terraform-provider-picopaas`) — future, 2026-10-20
Chas: "we've done it before for Tribal, so the whole thing is understood." A provider wrapping the existing REST API
(`terraform-provider-picopaas`) would let users declare apps/env/DB/blob storage as HCL — the IaC story PaaS users expect.
- Resources: `picopaas_app` (image, port, env/secrets, want_db, want_storage, health check, auto_update),
  data sources for templates and app status; auth via an API key (ties into API scopes, below — a CI token should be
  able to deploy without full account control).
- Build model copies Tribal's: Go + terraform-plugin-framework, acceptance tests against a throwaway account, released
  to the Terraform Registry. Pure API client, **no new platform infra or cost.**
- Prereq worth doing first: a documented, versioned API surface (and the `/api/` prefix, issue #10) so the provider
  isn't pinned to SPA-shared paths.

## Up next (planned 2026-12-03, Chas)

### CDN in front of apps
- **Shipped 2026-12-02:** custom domains behind Cloudflare's proxy verify (TXT ownership + every A/AAAA answer in
  Cloudflare's ranges; `app/cloudflare_ips.py`, K180). Tenant-owned CDN, $0 to us. Live-tested 2026-12-03 on app 292
  (proxied verify, HTTPS and the /.env block through Cloudflare). Later: first certificate issued with the proxy on from
  the start (fresh hostname), to confirm the USER_GUIDE advice.
- **Soon: Bunny CDN experiment.** A pull zone whose origin is an app's `*.picopaas.xyz` host, served on Bunny's
  `*.b-cdn.net` name (a custom hostname on Bunny would fail our verify, which accepts only our LB or Cloudflare).
  About $0.01/GB, $1/month minimum (from memory, check bunny.net). Paid, so it needs a `docs/requests/` request
  before anything is created. Open: should verify accept other CDNs (per-provider ranges, or a TXT-only mode)?
  Apps behind Bunny see Bunny's IPs, not the visitor's.
- Later, Chas's call: the whole platform behind Cloudflare (moves DNS off DO, changes client-IP trust).

### TLS
- **Shipped 2026-12-03 (applies with the next deploy):** TLS policy (TLS 1.2+, AEAD ECDHE suites only) plus a daily `tls-policy` check.
- Follow Let's Encrypt Merkle Tree Certificates and cert-manager support for them (2027); revisit the policy and the
  `tls-policy` probe when MTC certs appear.

### Mobile-friendly apps from Kaisen
Research: `docs/research/kaisen-mobile-apps.md`.
- **Soon: installable web apps (PWA).** Builder prompt guidance plus a starter: responsive layout, web app manifest,
  service worker, icons; optional reviewer check. No new infra, $0.
- Shipped 2026-12-03 (d142063), live-tested on build 58: installs and works offline on iPhone; Chrome reports no installability errors. iOS shows a letter tile (no SVG support). Next if wanted: PNG icons rendered by the platform from `icon.svg` (apple-touch-icon 180, 192, 512).
- Later: Expo starter (web-export preview on PicoPaaS, generated EAS GitHub workflow using the user's own token), then
  on-device preview through Expo Go.

## Kaisen (Preview): shipped 2026-10-29

Shipped: per-project settings (Anthropic key, model, effort, caps, output), builds with questions, feedback and resume, previews deployed as normal apps in the project, MySQL for previews, download and GitHub push (optional pull request), spend caps, audit events, the `kaisen-worker` Deployment and a pinned runtime image.

Added 2026-10-30 (code complete, awaiting push): web access, logs in `deploy_preview`, generated tests, reviewer step, PostgreSQL/bucket/volume previews, build secrets, per-member spend limits.

Next: re-pin the runtime image so generated tests report; run-level undo and diffs.

## Shipped (2026-10-20 round)
2. App templates / one-click catalog (`/templates`: Ghost, WordPress, Directus, Grafana, n8n, Shlink, status page, nginx static site) — DONE.
3. Instant rollback to a previous image digest (last 5 per app) — DONE.
4. Deploy health-gate + auto-rollback to the last good digest on a failed image rollout — DONE.
8. Per-app CPU/memory history on the app detail page — DONE.

## Backlog (free, common on other PaaS)
- **Second-region backup copy (deferred 2026-10-24).** Replicate `picopaas-backups` to a bucket in another
  region (SFO3/TOR1/AMS3) so backups survive an ATL1 loss. About $0 inside the Spaces allowance. Not now.
- **Scale-to-zero on idle (item 7, deferred 2026-10-20).** Sleeping idle apps to 0 replicas raises density
  (free capacity), but *transparent* wake-on-request needs an activator in the request path
  (Knative / KEDA http-add-on) = a new component, and auto-detecting idle needs a traffic signal we don't yet
  collect (Traefik access logs/metrics). Options when revisited: (a) manual Sleep/Wake (pause/resume) buttons —
  no infra, buildable anytime; (b) auto-sleep after idle + a platform "wake this app" page that scales to 1 and
  redirects (needs the traffic signal); (c) a real activator (new infra). Chas deferred the whole item for now.

## Shipped (2026-12-21 wave)
- Scheduled jobs (cron) per app and one-off runs (`picopaas run`, `picopaas cron`): small job pods, `picopaas-job` priority class, schedule jitter, cluster run cap. See USER_GUIDE 15b.
- Outbound notifications (Slack, Discord, signed webhook): retries, throttling, test send. See USER_GUIDE 15a.
- Deploy hook for CI (owner-only, Bearer token) and manual Sleep/Wake (`picopaas sleep` / `wake`; option (a) of scale-to-zero below). Auto-sleep on idle and a wake-on-request activator stay deferred.
- Two new templates (Wakapi on MySQL, Pocket ID on PostgreSQL; Shiori, HedgeDoc and Actual Budget dropped because their images run as root); Kaisen project instructions, build notes, Discuss mode, `jobs` in `kaisen.json`, email-API guidance and PostgreSQL-preferred engine offering.

## Researched, parked
- **AI gateway** (an opt-in proxy so built apps can call Claude on the project's key, with per-app caps). Researched 2026-12-21, not built; the decision is open in QUESTIONS.md and the research is in `docs/research/kaisen-ai-gateway-2026-12-21.md`. Today a built app uses a key the owner adds as a build secret.

## Backlog (free, common on other PaaS)
- Build from a Dockerfile/source in-cluster (kaniko/BuildKit Job → GHCR). Highest-impact (removes the
  "bring a prebuilt public image" barrier) but the one item that adds real node CPU/disk at build time, so
  opt-in + quota-bounded, not strictly free.
- Database name isolation on shared servers (pentest F3, Chas 2026-10-25: test/enhance later). Tenants can see other
  apps' database and role *names* via shared PostgreSQL catalogs (no data, no hashes). Test on a throwaway database how
  much DO lets us revoke; the only full seal is a dedicated instance per app (~$15/mo each).
- **`/.env` canary on the platform domain (idea, Chas 2026-12-19: backlog).** Instead of only blocking, answer
  `/.env` on the platform host at once with a small plausible file holding one or two canary credentials (e.g. a free
  Thinkst Canarytokens AWS key) that alert when someone tries them. Fixed response, no held connections, no extra
  bandwidth; tenant apps keep the plain edge path block. Rejected alternative: tarpitting plus a large file of fake
  keys (costs us connections and egress, scanners time out, real-format fake keys trip third-party secret scanners).
  Needs a short design note and a security review before building.

- **Sign in with Google (planned, not built).** Optional alongside email and password; accounts still need admin approval. Design:
  docs/design/google-signin.md (effort M); waiting on a Google Cloud OAuth client from Chas (see docs/QUESTIONS.md).
- Candidate recipes (research 2026-10-28; 2026-11-01: Miniflux, Forgejo, Wiki.js, Memos, Vaultwarden shipped as templates; Linkding and Uptime Kuma left (root images, wrapper needed)): build and test in this order:
  Miniflux (PG, public 14 MB image, no volume), Memos (PG), Vaultwarden (volume + backup restore showcase), Linkding
  (SQLite on volume), Forgejo/Gitea rootless (no SSH; needs CPU override). Reserve: Uptime Kuma (slim 185 MB). Not viable:
  Listmonk (SMTP blocked), Plausible (ClickHouse).
- Wiki.js 2.x re-test (previous blocker `sql_require_primary_key` is gone and PG is its recommended DB): throwaway app on
  PG, `requarks/wiki:2.5` (173 MB), measure RAM (expect admin override to ~512 MiB). Skip 3.0 betas (816 MB).

## Persistent volumes (block storage): backend built, disabled (Chas, 2026-10-22)
**Status 2026-10-23:** the backend is implemented behind `VOLUMES_ENABLED` (default off): `resources.volume` in the API and
spec, PVC + `Recreate` + `fsGroup`, single replica enforced, ResourceQuota, grow-only admin override (1 to 10 GiB),
`VOLUMES_MAX_TOTAL` capacity cap, RBAC for namespaced PVCs. Nothing is provisioned until
the flag is turned on. Still open: frontend UI, snapshot backups, pentest pass, usage (`statfs`) in the health views.
Detaching is intentionally not supported (delete the app). The original plan follows.
Today an app's only disk is its 250 MB scratch disk, which is wiped on every restart. Many self-hosted apps
expect a persistent folder: SQLite apps (Uptime Kuma, Vaultwarden), n8n's user folder (binary data, community
nodes, event log), and file uploads. Add an opt-in `resources.volume` that mounts one small block-storage
volume per app.
- **What DOKS already gives us (checked on the cluster):** the DigitalOcean block-storage CSI driver is installed,
  and `do-block-storage` is the default StorageClass. The driver attaches and detaches the volume when the pod moves
  to another node, so we don't write that logic. A node can attach up to 15 volumes, which is more than the
  ~8–12 apps a node runs.
- **Cost:** $0.10/GiB/month, billed while the volume exists, even when detached. The minimum size is 1 GiB, so
  about $0.10/month per app. Snapshots cost $0.06/GiB/month. A request in `docs/requests/` is needed before building.
- **What the platform has to handle:**
  - **One copy only:** volumes are ReadWriteOnce, so a volume app runs exactly one replica.
  - **Deploys:** they must use the `Recreate` strategy (a rolling update deadlocks on the attach), so each deploy
    has a short gap.
  - **Node drains:** about a minute of downtime while the volume moves.
  - **Permissions:** `fsGroup` so the non-root UID can write.
  - **Quotas:** a size cap per app, and a ResourceQuota on storage and PVC count.
  - **Deletion:** the app's volume goes with the app (reclaim `Delete`).
  - **Backups:** a snapshot policy.
  - **Sign-off:** a pentest pass.
- **Not a fix for n8n's database quota:** n8n's limit on PostgreSQL is the 50 MB database. A volume would fix its
  binary data and community nodes, not that.

## Managed PostgreSQL support: shipped 2026-10-22
Per-app PostgreSQL databases (`resources.db_engine: pg`) now run alongside MySQL on a managed `picopaas-pg-nyc3` cluster. Original design notes follow.
- Every isolation protection (per-app DB+role, `REVOKE ... FROM PUBLIC`, TLS, egress netpol, connection cap, rotation) maps
  cleanly to Postgres. The **50 MB size quota is the hard part**: no native cap and the tenant role owns its objects, so
  the recommended design is a two-stage hybrid (read-only default + session kill, then CONNECT lockout), weaker than
  MySQL's REVOKE against a hostile tenant. The `sql_require_primary_key` (Wiki.js) blocker disappears.
- Recommended path: in-cluster pilot (about $0-2/mo), then DO Managed PostgreSQL (about $15/mo, needs a budget request) if
  adopted. Run alongside MySQL; revisit retiring MySQL later (Ghost is MySQL-only and the control plane uses MySQL).
- Unlocks n8n, Listmonk, Miniflux, Wiki.js and more. Status: shipped (2026-10-22).

## Notes from the 2026-10-20 Ghost load test
On the old **100m CPU / 384 MB**, Ghost (Node SSR) was **CPU-bound**: a single concurrent reader already
pinned the 100m cap (~1 req/s, ~640 ms p50); ~5 concurrent started timing out. Memory stayed ~150 MB of 384.
Actions taken:
- **Default CPU limit raised 100m → 200m (Chas, 2026-10-20)** to rebalance for Node SSR; request stays 64m so
  scheduling density is unchanged. Per-app override still goes up to 1000m for sustained traffic.
- Documented "bump CPU for sustained traffic" (templates note, USER_GUIDE).
- **Caching not added (deferred).** A user who wants it can run their own DNS through Cloudflare and get CDN/edge
  caching in front of their app — no platform work needed. A built-in cache would be the bigger lever but is a
  separate feature.
