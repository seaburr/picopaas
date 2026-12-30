# Go rewrite: status, spec check and measurements

The server specification is a claude.ai doc, "PicoPaaS server specification for the Go rewrite" (2026-12-19). The Go
server is a drop-in replacement: same database, API, sessions, keys and Kaisen outputs, and no new features. The code is
in `server/`. It isn't deployed anywhere, and it refuses to start outside `ENVIRONMENT=dev` until it's complete.

## The spec no longer matches the Python server

The spec was accurate when it was written: its appendices match the code of that day (6b5c2cd). Nothing in it has been
removed since. The Python server has gained these features that the spec doesn't have (compared with 2304bf2, 2026-12-29):

| Area | Added since the spec |
|---|---|
| Routes | 31, from 177 to 208 (209 with the catch-all) |
| App features | scheduled jobs, one-off runs, notifications, deploy hook, sleep and wake |
| Admin | abuse signals (4 routes), banner `abuse_contact` and `snow` |
| Kaisen | project instructions, Discuss mode, app foundation, spend per project |
| Page load | `/bootstrap`, ETag/304 on `/auth/me` and other reads, Brotli |
| Public pages | `security.txt`, sitemap, `llms.txt`, conditional indexing, templates |
| Tables | `app_jobs`, `app_runs`, `app_traffic_samples`, `notification_channels`, `notification_outbox` |
| Settings | `abuse_contact_email`, `holiday_snow`, `public_pages_indexable` |
| App fields | `uptime_seconds` became `running_since`; new `sleeping` field and status |

Kaisen's outputs also changed, which the spec said must not happen during the rewrite: foundation files in bundles, new
`kaisen.json` fields, edited builder and reviewer prompts, newer models.

Not compared line by line: `config.py`, the Kaisen builder, packages and HTTP tool, and the CLI.

The Go server follows today's Python server, not the older spec, because the live frontend already depends on the
additions. `server/testdata/` is generated from the Python code (`server/tools/gen_golden.py`), so a rerun shows new drift
as a diff.

Chas decided on 2026-12-29 to port the whole server, additions included, and to freeze new features in `app/` until the
switch. Fixes and dependency updates still land there; rerun `gen_golden.py` after each one.

## What's built

30 of 209 routes:

- **Slice 1:** `/healthz`, `/auth/*` and `/api/keys`, plus what every later route needs: encryption, password hashes,
  sessions, API keys, throttles, audit log, account guards, CSRF guard, host routing, security headers, static files and
  request validation with FastAPI's error bodies.
- **Slice 2:** projects, members and invites, `/bootstrap`, the banner, admin settings and `/root/admin-reset`. The
  settings registry is exported from Python (`internal/settings/registry.json`), not retyped.

`TestRoutesMatchReference` fails if the Go server has a route the Python server doesn't, or a different guard on one.

## What's next

In this order, because each step needs the one before it:

1. Admin accounts: users, their keys, projects, audit log, suspension and the kill switch.
2. Apps: create, edit, delete, env vars, spec files, templates, usage, wiring, custom domains.
3. Providers and the reconciler: Kubernetes, MySQL, PostgreSQL, object store, registry, manifests with the same
   `rendered_hash`.
4. Jobs, runs, notifications, deploy hooks, sleep and wake.
5. Backups, abuse signals, security alerts.
6. Kaisen: API, worker, builder, packages, uploads, foundation.
7. Public pages, compression, `/metrics`, `app.manage`, the `migrate` command, then staging and the cutover.
8. After the cutover: the CLI.

## How it's checked

`server/parity/run.sh` sends the same requests to both servers and compares status, headers and bodies. It then compares
every table of the two databases row by row, audit log included, and tries each server's session on the other. All 480
checks pass on SQLite, and all 482 on MySQL 8.4 and PostgreSQL 17. The two extra ones send requests at the same moment: one
single-use invite accepted by two people, and two owners leaving one project (K174).

Go tests also have each server read the other's encrypted values, password hashes and API key hashes, so a rollback stays
possible.

Known differences:

- Three garbage inputs crash the Python server with a 500 and get a 4xx from Go: `NaN` in a refused body, half a surrogate
  pair in a string, and an id beyond 64 bits on SQLite or 32 bits on PostgreSQL.
- `/root/admin-reset` words a JSON syntax error differently (same status and shape).

Go's own tests cover 97.5% of `server/internal` over the three databases. Python's suite covers 96.2% of the whole
platform, and 99% of the lines in the modules ported so far. Most of what's left is handling for database errors that can't be provoked in a test.
`server/parity/pytest.sh` runs Python's own tests, the pentest and security ones included, against the Go server. Tests
for routes that aren't ported yet are skipped, and most still are.

The `go-server` job in `ci.yml` runs all of this. It hasn't run on GitHub yet. [go-guide.md](go-guide.md) explains the
code, the packages and the migration plan.

## Measurements (2026-12-29)

`server/parity/bench.py`: Linux containers on an Apple silicon laptop, 1 CPU and 384 MB each (production's limits), one
server at a time, same local MySQL 8.4 and rows. Two runs agreed; this is the first.

| | Python | Go |
|---|---|---|
| Idle memory | 99 MB | 5 MB |
| Highest memory after a load case | 131 MB | 10 MB |
| Start to first answer | 0.99 s | 0.32 s |
| Image on disk | 771 MB | 18 MB |
| `/auth/me`, one connection, median | 1.66 ms | 0.24 ms |
| `/auth/me`, one connection, CPU per request | 1.72 ms | 0.15 ms |
| `/auth/me`, 32 connections | 521 req/s | 12,134 req/s |
| `/auth/me`, 32 connections, median / p95 | 58 / 144 ms | 1.5 / 3.4 ms |
| Login (bcrypt) CPU | 220 ms | 201 ms |

How to read them:

- The Python process carries the whole platform; the Go one carries this slice. A separate Go program with the
  Kubernetes, S3 and Anthropic SDKs linked in idled at 7 MB with a 29 MB binary, so a full server should stay far below
  Python, but its real working memory isn't known until it exists. The Go image also lacks the frontend files.
- Login gains almost nothing: the cost is bcrypt, by design.
- MySQL was next door. In production each query also pays a network round trip that no language removes.
- The Kaisen worker mostly waits on the Anthropic API and wasn't measured.
- Production CPU, memory and traffic weren't checked in this pass.
