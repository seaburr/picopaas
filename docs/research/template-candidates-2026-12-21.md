# Template candidates (2026-12-21)

Author role: backend-dev. Chas asked for more apps to showcase. Method: GitHub API (archived, last push, license, latest release),
registry APIs (compressed amd64 size, image `User`, ports), upstream docs for env vars, then a **local Docker run** of the finalists as
UID 10001 with a read-only root filesystem, `/tmp` tmpfs, all capabilities dropped and a 384 MiB limit, against PostgreSQL 17
(TLS with a private CA for the verify-full checks). **None was run on the platform; every new template is "NOT live-tested".**
Candidates already evaluated in earlier notes (Vikunja, Umami, ntfy, Planka, Mealie, Stirling-PDF, Karakeep, Linkwarden, Docmost,
Outline, Hoppscotch, Plausible, Uptime Kuma) are not repeated; see `app-candidates-2026-11.md`.

## Added (5)

| Template id | Image | Size | RAM (local) | DB / storage | License | Notes |
|---|---|---|---|---|---|---|
| `wakapi` | `ghcr.io/muety/wakapi:2.20.0` | 20 MB | 30 MiB | PG | MIT | Runs as `nonroot`. DB TLS is `require` only (no CA option). Health `/api/health`. |
| `pocket-id` | `ghcr.io/pocket-id/pocket-id:v3.3.0` | 39 MB | 20-47 MiB | PG, uploads in DB | BSD-2-Clause | verify-full proven. `CACHE_PATH` moved to `/tmp` (workdir read-only). `/setup` is open until the first admin exists. |
| `shiori` | `ghcr.io/go-shiori/shiori:v1.8.0` | 13 MB | 4-7 MiB | PG | MIT | verify-full proven. `SHIORI_DIR=/tmp/shiori` (default dir not writable). Default login `shiori`/`gopher`. |
| `hedgedoc` | `quay.io/hedgedoc/hedgedoc:1.12.3` | 199 MB | 110 MiB | PG | AGPL-3.0 | CA-verified via `?ssl=true` + `NODE_EXTRA_CA_CERTS` (fails without the CA). `CMD_DOMAIN` must be set by hand (no hostname ref). Uploads on scratch disk; S3 path untested. |
| `actual-budget` | `actualbudget/actual-server:26.12.0-alpine` | 70 MB | 47 MiB | volume `/data` (required) | MIT | Root image but runs as 10001 once `/data` exists and is writable. First visitor sets the password. |

Platform change that would help: a `${{ app.host }}` ref (hostname without scheme) would make HedgeDoc one-click, and
would help other apps that want a bare domain.

## Rejected or deferred

| Candidate | Reason |
|---|---|
| Healthchecks (BSD-3, `healthchecks/healthchecks:v5.1`, non-root, PG, 190-250 MiB) | Sign-in is by emailed link and `hc.lib.emails` asserts a mailer is configured; with SMTP blocked there is no way in, and creating a superuser needs a shell. Memory also nears the cap with the default 4 workers. Revisit if the platform gets an outbound mail path. |
| Linkding (MIT, `sissbruecker/linkding:1.47.0-alpine`) | Root image. As UID 10001 with PG, uWSGI started but "no python application found" (it writes under `/etc/linkding`). Needs a wrapper. |
| Gotify (MIT, `gotify/server:3.2.0`) | Works with `GOTIFY_PLUGINSDIR=/tmp/plugins`, `GOTIFY_UPLOADEDIMAGESDIR=/tmp/images`, port 8080 and PG (22 MiB, `/health` 200), but it overlaps ntfy. Best sixth template if wanted. |
| Kutt (MIT, `kutt/kutt:v3.2.7`) | Root image whose entrypoint runs `npm` migrations; first-user flow assumes mail; duplicates Shlink. |
| Trilium Next (AGPL, 137 MB) | SQLite on a volume, root image, desktop-style UI; weaker showcase than Actual. Not tested. |
| Readeck | Upstream moved off GitHub (last GitHub push 2023); not evaluated further. |
| Glance, Homepage, Dashy | Dashboards driven by a YAML file; no way to ship the config without a volume or wrapper image. Glance's GHCR manifest was not readable. |
| Rallly (AGPL) | Email sign-in, needs SMTP. |
| NocoDB | License reported as NOASSERTION (sustainable-use style terms); heavy. Not added: Chas decides on non-OSI licenses first. |
| PrivateBin | License NOASSERTION (zlib/libpng-style); config is file-based, no env mapping for PG. |
| Beszel, changedetection.io | Beszel hub is PocketBase on SQLite (volume) and its agent has to run on the monitored host; changedetection needs a browser sidecar for JS pages. Not tested. |
| Mealie (AGPL, v3.33.0) | Upstream still sets ~1 GB; not retested. |

## License flags for Chas

None of the five needs a decision: MIT, BSD-2-Clause and AGPL-3.0 (HedgeDoc, user-run, like Forgejo/Vikunja). NocoDB,
PrivateBin and Gotify report NOASSERTION in the GitHub API (Gotify is MIT in its LICENSE file); nothing source-available
was added.

## Verification still owed (qa-tester)

Deploy each template on a throwaway app and confirm: health check goes green, the first-boot flow in the notes works,
RAM under the 384 MiB cap, and for `hedgedoc` that sign-in works after setting `CMD_DOMAIN`. Actual Budget needs volumes enabled.
