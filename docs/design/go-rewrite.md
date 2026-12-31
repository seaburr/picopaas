# Go rewrite: status, spec check and measurements

The server specification is a claude.ai doc, "PicoPaaS server specification for the Go rewrite" (2026-12-19). The Go
server is a drop-in replacement: same database, API, sessions, keys and Kaisen outputs, and no new features. The code is
in `server/`. The API and Kaisen's worker run it; the image pod (`kaisen-imgproc`) stays in Python.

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

Not compared line by line: `config.py`, the Kaisen builder, packages and HTTP tool.

The Go server follows today's Python server, not the older spec, because the live frontend already depends on the
additions. `server/testdata/` is generated from the Python code (`server/tools/gen_golden.py`), so a rerun shows new drift
as a diff.

Chas decided on 2026-12-29 to port the whole server, additions included, and to freeze new features in `app/` until the
switch. Fixes and dependency updates still land there; rerun `gen_golden.py` after each one.

## What's built

All 209 routes, the worker and the commands:

- **Slice 1:** `/healthz`, `/auth/*` and `/api/keys`, plus what every later route needs: encryption, password hashes,
  sessions, API keys, throttles, audit log, account guards, CSRF guard, host routing, security headers, static files and
  request validation with FastAPI's error bodies.
- **Slice 2:** projects, members and invites, `/bootstrap`, the banner, admin settings and `/root/admin-reset`. The
  settings registry is exported from Python (`internal/settings/registry.json`), not retyped.
- **Slice 3:** admin accounts: users and their keys, project oversight, suspensions and the kill switch, the audit log and its
  export.
- **Slice 4a:** the apps routes that don't need the image registry: list, read, move, delete, custom domains, `/templates`, and
  all of `/admin/apps`.
- **Slice 4b:** creating and editing apps, by form and by spec file, with the client that checks images in a registry.
- **Slice 5a:** the reconciler, with no routes yet: deploys, rollbacks, data limits, image updates, restarts and deletions, and
  the clients for Kubernetes, MySQL, PostgreSQL, Spaces and Garage. It runs in the server when `RECONCILER_ENABLED=1`.
- **Slice 5b:** the routes that ask the cluster, the databases and the buckets: logs, pod events, metrics, alerts, restart,
  image check, rollback, new credentials, file links, usage, deleting files, and the wiring diagram. New limits take effect
  at once.
- **Slice 6:** scheduled jobs, one-off runs, sleep and wake, notification channels, and deploy hooks. The reconciler now also
  brings jobs into the cluster, ends runs that are over time, and sends the notifications that wait.
- **Slice 7a:** security alerts and the abuse pages, database servers with their login check, and the platform's own logs. The
  reconciler now also measures what apps use and send, follows their network flows, and checks the alert rules.
  `server/parity/alerts.py` gives both servers the same random history and compares the alerts.
- **Slice 7b:** the backup engine, with no routes yet: scheduled backups of databases, buckets and volumes, retention, restores,
  downloads, deletions, the last backup of a deleted app, the platform's own database, and the sweep that cleans up after a
  crash. `server/parity/backups.py` plays the same random weeks on both servers and compares the rows, every answer, and
  everything sent to the cluster and the bucket, down to each job's manifests.
- **Slice 7c:** the routes for all of that: backups with their settings, restores, downloads and deletions, for owners and for
  administrators, and downloads of the platform's own database. Also the health page and the advice pages. The 16 advice rules
  give the same words as Python's on 180 random apps (`server/testdata/advice.json`).
- **Slice 8a:** Kaisen's settings, spending and builds: create, run, ask, answer, stop, restore, fork, secrets, output, the
  file and diff views, the download, and the bundle that a preview fetches. A run is queued as before, and Python's worker
  still does the work. The credential scan, the masking of secrets, the app foundation, diffs, restore points and every message
  to the model are compared with Python on thousands of made-up cases (`server/testdata/kaisen_*.json`).
- **Slice 8b:** what a Kaisen build does outside: uploads, pushes to GitHub, deploying the preview, *Improve brief*, and the tests
  of a project's key and token. A deployment goes the way of every other spec, but now in one transaction: it happens
  completely or not at all, and the preview that runs keeps its files when a new deployment is refused.
  `server/internal/servicetest/outside.go` stands in for GitHub and the model. Both servers talk to it over HTTP with their
  real clients, and the comparison also checks what each of them sent.
- **Slice 8c:** Kaisen's worker, which does the runs: it asks the model, runs the tools that the model calls, deploys the
  preview and looks at it, has the packages and the result checked by a second model, and stops at the caps. It's the same
  binary with the command `worker`. It takes the same database lock as Python's worker, so the two never both work, and either
  can go on with a run that the other began. Python's tests drive it step by step, and
  `server/tools/golden_worker.py` compares the checks, previews, reviews and requests on made-up cases.
  `TestEveryStatement` lets each of the 616 database statements of a long run fail once. The run then goes on and ends as it
  should, or stops because its cost couldn't be recorded.

- **Slice 9:** what browsers, search engines and operators get: the landing and privacy pages, `robots.txt`, the sitemap,
  `llms.txt`, `security.txt`, the guides, the description of the API, compressed files and `/metrics`. Then the commands
  `manage` and `migrate`. `server/parity/pages.py` compares 2,203 answers and the metrics of both servers.

`server/parity/reconcile.py` gives both reconcilers the same random apps, cluster and failures, and compares the rows, the
cluster's objects and every call after each step. It's part of `server/parity/run.sh`.

`TestRoutesMatchReference` fails if the Go server has a route the Python server doesn't, or a different guard on one.

## What's next

1. An independent security review: the first one was done by the author of the code.
2. After a quiet week or two in production: remove the Python server. `app/imgproc` and what it needs stay. Until then, every
   change to the server or the database has to be made in both, or a rollback stops being possible.

## The cutover, rehearsed

`scripts/dev/local-up.sh` installed the Python version on a throwaway cluster, with apps that have a database, a bucket and
secrets. The running installation was then switched to Go, back to Python, and to Go again. No app's pod restarted, and no
object in an app's namespace changed. The live and pentest suites, with the slow quota tests and a victim's leaked
credentials, have the same results on both servers. The platform's pod uses 13 MB there, Kaisen's worker 7 MB.

What changes in the manifests: the image tag ends in `-go`, an init container runs `migrate`, and the worker's command and
probe are `worker` and `worker-alive`. `migrate` takes over the database at Alembic's last revision without touching a table.
[OPERATIONS.md](../OPERATIONS.md#going-back-to-the-python-server) has the way back.

The CLI is done: `cli-go/`, released from version 0.2.0 on. `cli/picopaas.py` stays in the repo for one more release, because
`cli-go/parity/run.sh` compares the two (324 cases).

## How it's checked

`server/parity/run.sh` sends the same requests to both servers and compares status, headers and bodies. It then compares
every table of the two databases row by row, audit log included, and tries each server's session on the other. All 5,679
checks pass on SQLite, and so does the same run on MySQL 8.4 and PostgreSQL 17. No check asks a real service: both servers read their
images from `server/parity/registry.json`, their pods from a stand-in cluster (`server/parity/cluster`), and what is in
databases and buckets from `server/parity/services.json`. Each server has a cluster of its own, and what they wrote to it must
be the same too. The two extra ones send requests at the same moment: one
single-use invite accepted by two people, and two owners leaving one project (K174).

Go tests also have each server read the other's encrypted values, password hashes and API key hashes, so a rollback stays
possible.

Known differences:

- Four garbage inputs crash the Python server with a 500 and get a 4xx from Go: `NaN` in a refused body, half a surrogate
  pair in a string, an id beyond 64 bits on SQLite or 32 bits on PostgreSQL, and a NUL character in text on PostgreSQL.
- `/root/admin-reset` words a JSON syntax error differently (same status and shape).
- Spec files are read by another YAML library. Both servers read the same values, but Go words some syntax errors
  differently, refuses `!!set` and unknown `%` directives, and accepts a tab or an unquoted `?` inside a value. The cases are
  listed in `server/tools/gen_golden.py`.
- Go refuses a few notification addresses that Python stores and then never reaches, and it never reports an event that is
  older than the 20 it keeps for an app.
- Python holds the project's lock while a registry answers. Go takes it afterwards and checks everything again, so a slow
  registry never makes other requests wait. An app that gets suspended in between is a 403 in Go; Python saves the change and
  leaves the app suspended.
- Python also compresses pictures and answers of a few bytes, which makes them longer. Go sends those as they are.
- Both servers refuse request bodies over 64 KB without a login and over 4 MB with one. Go checks the login before it reads a
  long body; Python goes by whether the request has a cookie or a key at all.
- `DB_POOL_TIMEOUT` has no effect. A request waits for a free database connection until its client gives up, not 10 seconds.
- `DB_METRICS_ENABLED` isn't ported. It's off by default, and DigitalOcean's managed MySQL doesn't answer it.
- When a database server or the cluster can't be reached, Go leaves out the name of the Python exception.

Go's own tests cover 97% of `server/internal` over the three databases. Python's suite covers 96.2% of the whole
platform, and 99% of the lines in the modules ported so far. Most of what's left is handling for database errors that can't be provoked in a test.
`server/parity/pytest.sh` runs Python's own tests, the pentest and security ones included, against the Go server. Tests
that never reach a server are skipped, such as those that call or replace a Python function. 2,497 of about 6,000 count.

### SQL injection and fuzzing

Plain SQL means nothing escapes values for us, so there are three layers:

- **The compiler refuses unsafe queries.** The store's methods take a query type that only constant text converts to. A
  query joined with a variable or built by `Sprintf` doesn't compile. `TestQueriesAreConstant` checks that this holds and
  that nothing goes around it.
- **Attacks on every input.** `injection_test.go` puts about 30 payloads into every path parameter, query parameter, body
  field and header that the routes read, on all three databases. No request may fail with a 500, wait, show a database
  error or change who can do what. A new route with a body fails the test until it has an example.
  `tests/test_sql_injection.py` does the same to every route of the Python server, found through its OpenAPI document, and
  `tests/pentest` has a short version for production.
- **Fuzzing.** Go's fuzzer makes up inputs for the parsers, the PostgreSQL query translator, stored text and whole requests.
  Every test run replays the known inputs. `server/fuzz.sh` looks for new ones, for 15 seconds each in CI.

The first runs found three bugs in the Go server, all fixed: a NUL character in text gave a 500 on PostgreSQL, invalid bytes
in a query string weren't replaced as Python does, and the email check accepted such bytes. None was an injection.

The `go-server` and `go-parity` jobs in `ci.yml` run all of this. [go-guide.md](go-guide.md) explains the
code, the packages and the migration plan.

## Measurements (2026-12-31)

In production, before and after the switch (0.14.4 and 0.15.0), from one laptop over the internet. Both servers had just been
restarted. 40 requests per route on one connection, 8 for Admin > Health; memory is what the cluster reports.

| | Python | Go |
|---|---|---|
| Memory of the two API pods | 187 and 154 MB | 19 and 17 MB |
| Memory of Kaisen's worker | 73 MB | 10 MB |
| `/healthz`, median (mostly the network) | 35 ms | 32 ms |
| `/auth/me`, median | 72 ms | 52 ms |
| Project list, median | 75 ms | 60 ms |
| App list, median | 115 ms | 71 ms |
| One app, median | 85 ms | 60 ms |
| Admin > Health, median | 279 ms | 180 ms |

The slowest requests gained less: the 95th percentile of the app list is 168 ms on both. After some hours the Python pods
used 204 and 162 MB; there's no such figure for Go yet.

`server/parity/bench.py` with the complete servers: Linux containers on an Apple silicon laptop, 1 CPU and 384 MB each, one
server at a time, the same local MySQL 8.4 and rows.

| | Python | Go |
|---|---|---|
| Idle memory | 101 MB | 7 MB |
| Highest memory after a load case | 147 MB | 11 MB |
| Start to first answer | 1.24 s | 0.34 s |
| Image on disk | 747 MB | 38 MB |
| `/auth/me`, one connection, median | 1.66 ms | 0.25 ms |
| `/auth/me`, 32 connections | 503 req/s | 11,008 req/s |
| `/auth/me`, 32 connections, median / p95 | 59 / 145 ms | 1.6 / 4.3 ms |
| List of 25 apps, one connection, median | 7.4 ms | 1.5 ms |
| List of 25 apps, 32 connections | 125 req/s | 877 req/s |
| List of 25 apps, CPU per request | 8.1 ms | 1.2 ms |
| Login (bcrypt) CPU | 249 ms | 202 ms |

How to read them:

- Login gains little: the cost is bcrypt, by design.
- In production every query pays a network round trip that no language removes, so a page gains 20 to 40%, not 80%.
- Kaisen's builds wait for the model most of the time, so they don't get noticeably faster.
