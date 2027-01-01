# Ghost on PicoPaaS

A real, mainstream CMS (Ghost 6) running on PicoPaaS within the platform's constraints — proof that the
platform can host a genuine app, not just toy test images. Live demo: deployed as app `ghost-blog`.

## What works
- **Ghost serves**: homepage, `/ghost/` admin, and `/rss/` all return 200.
- **Persistent**: all content lives in the PicoPaaS **MySQL** database, so it survives restarts/redeploys
  (verified: restarted the app — pod replaced, ephemeral disk wiped — and the site + data were intact).
- **Fits the caps**: image ~**185 MiB** (< 512 MB image cap), boots and runs within **384 MB RAM** (0 restarts),
  schema uses ~3 MB of the 50 MB DB.

## Why a custom image (not the stock `ghost` image)
The official `ghost:N-alpine` image starts as **root** and `su-exec`'s down to `node`; PicoPaaS rejects root
images and forces a non-root numeric UID (10001). So this image:
1. Runs as **UID 10001** directly, skipping the stock root entrypoint.
2. Adds an **/etc/passwd entry** for 10001 — Node's `os.userInfo()` throws for a UID with no passwd entry
   (the Node analog of the Python `getpass.getuser()` gotcha; see the User Guide troubleshooting).
3. **Seeds `content/`** (default themes incl. the active "source" theme) from `content.orig` at build, because
   the stock entrypoint normally does this and we bypass it — and PicoPaaS `content/` is ephemeral anyway.
4. Ships an **entrypoint that translates** PicoPaaS's `UPPER_SNAKE` env refs into Ghost's lowercase,
   `__`-nested config keys (PicoPaaS env keys must match `^[A-Z_][A-Z0-9_]*$`, so Ghost's `database__*` can't
   be set directly).
5. `chown`s **only `content/`** (chowning the whole tree doubled the image via a duplicate layer).

## Deploy it
1. Build: push to `examples/ghost/**` → the `examples` workflow publishes
   `ghcr.io/seaburr/picopaas-example-ghost6:latest` and `:<sha>` (make the GHCR package **public**: PicoPaaS pulls anonymously).
2. Create an app with a **database** and a **blob storage bucket**, port **2368**, image
   `ghcr.io/seaburr/picopaas-example-ghost6:latest` (pin a `:<sha>` for production blogs), and these env refs:
   `DB_HOST=${{ db.host }}`, `DB_PORT=${{ db.port }}`, `DB_NAME=${{ db.name }}`, `DB_USER=${{ db.user }}`,
   `DB_PASSWORD=${{ db.password }}`, `DB_CA_CERT=${{ db.ca_cert }}`, `S3_ENDPOINT=${{ storage.endpoint }}`,
   `S3_REGION=${{ storage.region }}`, `S3_BUCKET=${{ storage.bucket }}`, `S3_ACCESS_KEY=${{ storage.access_key }}`,
   `S3_SECRET_KEY=${{ storage.secret_key }}`, `SITE_URL=${{ app.url }}`.
3. **Single step**: `${{ app.url }}` gives Ghost its public URL at deploy time, so there is no second deploy.
4. Finish setup at `/ghost/`.

## Health check
Turn it on in Settings after the first start: path `/ghost/api/admin/site/`, timeout 30 seconds. It's Ghost's own public endpoint and
answers only once the database works, so visitors stay on the old version until the new one is ready. Leave it off for the very
first start: creating the tables can take longer than the check waits.

Give the app 384 MiB. At 256 MiB, several large uploads in a row can end in an out-of-memory restart.

## Migrating from WordPress
See [MIGRATING-FROM-WORDPRESS.md](MIGRATING-FROM-WORDPRESS.md) (approach, limits) and the hands-on
[WORDPRESS-TO-GHOST-WALKTHROUGH.md](WORDPRESS-TO-GHOST-WALKTHROUGH.md). Script: `tools/wp-to-ghost.py`.

## Uploaded images
The published image (built by `.github/workflows/examples.yml` with `WITH_S3=1`) includes the
`ghost-storage-adapter-s3` adapter, so uploads persist in the PicoPaaS blob storage bucket. The entrypoint sets the adapter's
`assetHost` to the public Spaces URL (`https://<bucket>.<region>.digitaloceanspaces.com`) so image links resolve
(the adapter default is AWS-style). A plain local `docker build` defaults to `WITH_S3=0` (uploads on ephemeral disk).

## Staff device verification
The entrypoint sets `security__staffDeviceVerification=false`. PicoPaaS blocks outbound SMTP, so the sign-in
verification email can't be delivered and would lock the admin out. Trade-off: this also drops optional email 2FA.

## Platform findings (what hosting a real CMS surfaced)
- Image cap is on **compressed** layers; the S3 variant (~185 MiB) fits the 512 MB cap.
- Non-root enforcement + forced UID 10001 means stock images with root entrypoints need a wrapper.
- `os.userInfo()`/`getpass.getuser()` crash for passwdless UIDs on modern bases (Python 3.13, Node) — set a
  passwd entry and `USER`/`HOME`.
- `${{ app.url }}` ref added, so apps can know their own URL in one deploy.
- Uppercase-only env keys → apps wanting lowercase/nested config need an in-container translation shim.
- No persistent filesystem → state must go to MySQL and/or the bucket; the DB-backed CMS model fits well.

## Upgrading to Ghost 6 (runbook)

### Image tags
`ghcr.io/seaburr/picopaas-example-ghost6:latest` and `:<sha>` (the Ghost 5 build and `GHOST_MAJOR` were removed 2026-10-25).
The live blogs (apps 98 and 164) run `ghost6:1b53971` (Ghost 6.85.2, pinned, `auto_update` off), moved on 2027-01-01 from `ghost6:2304bf2` (Ghost 6.85.1) after a manual backup of each (98: set 135, 164: set 136). To go back: suspend the app, restore that set with `overwrite_source`, re-pin `2304bf2`.
Earlier: they ran `ghost6:b1709bc` (Ghost 6.79, pinned, `auto_update` off), moved on 2026-11-29 from `ghost6:72f3f07` (Ghost 6.75) after a manual backup of each (sets 85 and 86) and a green rehearsal on a throwaway app restored from set 85 (Ghost 6.76 to 6.79 add tables such as segments and rate_limits; they migrated cleanly, `sql_require_primary_key` is off since request 0009). Before that: 2026-11-05 `ghost6:14ac3a1` (Ghost 6.72) to `72f3f07`. Rollback to `72f3f07`: suspend the app, restore the pre-upgrade set (98: set 85, 164: set 86) with `overwrite_source`, re-pin `72f3f07`; migrations are one-way. That image no longer patches Ghost's code. Earlier cutovers are in the sections below.
Pin a sha, never a moving `:latest`; back up first. To go back, restore the pre-upgrade backup and set the image to the previous tag (`:72f3f07`). Don't revert to `ghcr.io/seaburr/picopaas-example-ghost:6-bb61e2e` once a blog has run a newer Ghost; migrations are one-way.

### Facts (checked 2026-10-25)
- Ghost 6.0 shipped 2025-08-04 (ghost.org/changelog/6). Ghost 5 is now the LTS line and its end of life is January 2026 (docs.ghost.org/faq/major-versions-lts): treat 5 as unsupported and insecure.
- Requirements: Node 22 only, MySQL 8 only (docs.ghost.org/changes). The base image carries Node 22; DO managed MySQL 8 is fine.
- Removed: AMP, `GET /admin/session/` (use `/users/me/`), `?limit=all` (max 100 per page, paginate), DB columns `created_by`/`updated_by`, extension-less theme files from the theme root. Admin API URL and `Accept-Version` behave as in 5 (no change in 6.0).
- ActivityPub and Tinybird analytics are separate optional services; the stock image runs without them. Self-hosted analytics needs a Tinybird account, so it stays off here. Mail is blocked on PicoPaaS, so nothing changes for staff verification (entrypoint still disables it).
- The Docker Compose install is a preview and is not our model (we run the single `ghost` image with external MySQL).
- Upgrade: Ghost runs DB migrations on boot, migrations are one-way, and the docs do not name a minimum 5.x. Take the latest 5.x first (the `ghost:5-alpine` base is rebuilt weekly, 5.x latest) and expect a direct 5 -> 6 jump to work; the rehearsal proves it on our data.
- S3 adapter: `ghost-storage-adapter-s3@2.8.0` (latest, aws-sdk v2) has no 6-specific docs. Local test of the 6.72.0 image against MySQL 8: boots, migrates, serves `/`, `/ghost/`, admin site API with `storage__active=s3`, and the adapter module loads. Uploads to a real bucket are checked in the rehearsal. Image: ~207 MiB compressed with S3 (cap 512 MB).
- The favicon `IMAGE_SIZE_URL` error in logs when browsing `http://localhost` is a local self-fetch artifact, not an app fault.

### Cutover plan (per blog: do app 98 first, then 164)
Needs an admin full-scope key; backups must be enabled for the platform. The restore endpoint is admin-only.
1. Fresh backup: `POST /apps/{id}/backups` (db + bucket); poll `GET /apps/{id}/backups` until the new set is `succeeded`.
   Do not continue unless it is. Also record the current image (`:latest`, note the digest from GHCR) and the app's env.
   Optionally download the package (`POST /apps/{id}/backups/sets/{set_id}/download`) and keep it off-platform.
2. Rehearse on a throwaway app: create an app with a DB and a bucket, image `ghcr.io/seaburr/picopaas-example-ghost6:latest`,
   the env refs from "Deploy it" (port 2368), then `POST /admin/backups/{run_id}/restore` with `{target_app_id}` for the db run and the bucket run
   (the restore replaces contents), restart/redeploy so Ghost 6 migrates the restored DB. SITE_URL must be the throwaway's URL.
   Check: `/ghost/` admin login; posts and pages render; images load from the bucket and a new upload persists across a restart;
   Admin API works with the release-blogger token (mint JWT as in deploy/ghost/README.md; GET `/ghost/api/admin/site/` and `/posts/?limit=1`, and a draft create+delete);
   RSS; theme (check Admin > Design for gscan warnings; the custom code injection is stored in the DB and carries over).
   Delete the throwaway app when done.
3. Switch the real app: change its image to `ghcr.io/seaburr/picopaas-example-ghost6:latest` (PATCH the app / redeploy). Ghost migrates the DB on first boot (watch the logs, allow a few minutes; 384 MiB RAM is tight, so watch for OOM).
   Verify: homepage, `/ghost/` login, a recent post, an image, RSS, `blog.*` TLS, Admin API with the blogger token; then re-run the branding PUT only if the code injection looks lost.
4. Rollback: migrations are one-way, so Ghost 5 cannot read the upgraded DB. Set the image back to the recorded Ghost 5 ref, AND restore the pre-upgrade backup into the same app
   (`POST /admin/backups/{run_id}/restore` with `overwrite_source: true`; the app must be suspended first), then redeploy and verify.
   Keep the pre-upgrade backup set undeleted until the blog has run on 6 for at least a week.
5. Done: the Ghost 5 build was retired.

### Rehearsal finding 2026-10-25 (blocks the cutover)
Restoring the devlog's Ghost 5.130 database and booting `:6-bb61e2e` fails on DO managed MySQL: migration
`6.61/...add-tier-checkout-field-tables` creates `automation_trigger_tiers` (and similar) without a primary key, and the cluster
enforces `sql_require_primary_key=ON`, so Ghost rolls back and crash-loops (ER_NO_SUCH_TABLE noise from the rollback hides the cause; the
real error is only in the first container's log). Reproduced locally by restoring the dump into MySQL 8 with
`SET GLOBAL sql_require_primary_key=1`; with it off the same dump migrates fine. Fresh installs on 6 are likely affected as well.
Options: patch the migration in the image so the table gets a primary key (keeps the platform policy), or relax the setting on the cluster (see docs/RECIPES.md on why we keep it).
Also: restore into a rehearsal app only while it is suspended (admin suspend, restore, unsuspend), otherwise Ghost boots against the empty DB mid-restore.

**Decision (Chas, 2026-10-25): do not patch Ghost.** Upstream will not change the migration, so `sql_require_primary_key` is turned off on the managed MySQL cluster instead. The Dockerfile stays unpatched. Rerun the rehearsal after that setting is applied: the same dump should then migrate on `:6-bb61e2e` (locally it migrates with the setting off).

### Result 2026-10-25 (setting turned off): Ghost 6 cutover DONE for app 98
- Rehearsal (throwaway app, restore of backup set 19 = db run 60 + bucket run 61, image `:6-bb61e2e`): migrations ran and Ghost booted
  in 28s with 0 restarts. `/`, `/ghost/`, `/rss/` (5 items), a recent post, Admin API (site, posts) with the blogger token and an image
  upload (lands in the bucket, still served after a restart) all OK. Memory ~140 MiB sampled during first boot (limit 384 MiB), CPU peak ~370m
  (app 98's 500m override helps; the default 200m is untested). Log noise `IMAGE_SIZE_URL` "Probe unresponsive" and ActivityPub "fetch failed" is harmless.
- App 98 (blog.picopaas.xyz) cut over after a fresh pre-cutover backup (set 20, db run 70 + bucket run 71): migrated, booted in 26s, same checks green.
- Blogs pin the sha tag (`:6-bb61e2e`), not `:latest` or `:6`; bump the tag deliberately (backup first). App 164 is still on Ghost 5 `:latest`.
- Rollback if needed: Ghost 5 image + restore backup set 20 (or 19) into the suspended app.

### Result 2026-10-25: Ghost 6 cutover DONE for app 164 (blog.chasberndt.com)
- Before: image `:latest` (Ghost 5.130, digest sha256:46d26179...), auto_update on, 500m CPU override already set (plus db_max_connections 15), 79 posts, ~3.2 MB bucket.
- Rehearsal (throwaway app, restore of backup set 21 = db run 72 + bucket run 73 while suspended, image `:6-bb61e2e`, same overrides): migrated and booted, 0 restarts.
  Homepage `<head>` identical to the live site apart from the generator and sodo-search version (theme and code injection carried over), RSS items identical,
  `/ghost/` and the admin site API OK, about 50 of 79 posts 200 (three timed out at 30 s under crawl load, then 200 in ~5 s). Restored bucket size matched the live bucket byte for byte (3,238,372).
  Post images are absolute `pp-164-*` bucket URLs, so they were served from the live bucket (HTTP 200). Memory ~170 MiB, CPU peak ~250m. Admin API / upload checks skipped: no Admin API key for this blog in the env file.
  First render of an uncached page takes ~5 s on Ghost 6 (the `IMAGE_SIZE_URL` probe timeout), then it is cached and fast.
- Cutover after a fresh backup (set 22, db run 76 + bucket run 77; manual backups are limited to 1 per hour per app): image set to `:6-bb61e2e`, auto_update turned off, booted, 0 restarts.
  Verified on https://blog.chasberndt.com/: generator `Ghost 6.72`, homepage head unchanged, posts, RSS identical, `/ghost/` 200, images 200, Let's Encrypt cert valid to 2027-01-23, http redirects to https. Backup sets 21, 22 kept.
- Both blogs now run Ghost 6. The Ghost 5 build row was retired afterwards.

### Known log noise: IMAGE_SIZE_URL private IP block
Both Ghost 6.72 and 6.75 log `IMAGE_SIZE_URL` with "non-permitted private IP block" when a page renders and the site icon is stored on Spaces (the bucket URL). Pages still render and are fast (150 to 330 ms in Ghost's log on 2026-11-05). The cause hasn't been investigated, so treat the line as noise, not as a fault, unless pages also slow down or the icon stops showing. It is not the 5 s self-fetch below.

### Performance: set a site icon, or pages take about 5 s
- With no site icon or logo, Ghost checks the size of the site's own `/favicon.ico` on every page render. Pods can't reach their own public URL (LB hairpin, docs/PENTEST.md #11), so each render waits out Ghost's 5 s image-size timeout. Measured 2026-10-25: 5.16 to 5.31 s to first byte, with `IMAGE_SIZE_URL Probe unresponsive` in the log.
- **Fix: upload a site icon or logo in Ghost Admin (Settings > Design) right after the first start.** It is stored in the bucket, which the pod can reach, so the check succeeds once and is cached. Measured 2026-11-05 on both blogs with a favicon: about 0.3 s.
- The image doesn't modify Ghost's code. `Error fetching ... to discover webmention endpoint` in the log after publishing is the same hairpin in a background job: it doesn't slow pages and needs no action.
- ENV defaults in the image: `privacy__useUpdateCheck=false`, `privacy__useRpcPing=false`, `caching__frontend__maxAge=120` (2 min browser cache for HTML; publish edits show after at most 2 min).
- Not the cause: gzip/brotli (on, served by Ghost), asset caching (already 1 year).
- UPPER_SNAKE env cannot set Ghost's lowercase `__` keys on a running app, so these defaults ship in the image rather than per-app env.
