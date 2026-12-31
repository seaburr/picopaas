# A guide to the Go server

For anyone who knows the Python server and is new to Go: what each part does, which package does it, and where to look.
Status, decisions and measurements are in [go-rewrite.md](go-rewrite.md).

## Five things that differ from Python

- **You ship one file.** `go build` compiles everything, packages included, into a single binary. The image holds that
  binary and the CA certificates: no interpreter, no `pip install`, no shell.
- **Errors are return values.** `x, err := f()` followed by `if err != nil { return err }` replaces exceptions. It's
  repetitive, but every place that can fail is visible.
- **Every request runs on its own goroutine** (a very light thread), so there's no async/await and no worker count.
  Anything shared between requests needs a lock. `go test -race` finds the places that forgot one.
- **There's little framework.** The standard library has the HTTP server, SQL interface, TLS, JSON and tests. We add a
  package only where the standard library stops.
- **`internal/` is private.** Go refuses to let other projects import it. Capitalized names are visible to other
  packages, lowercase ones aren't.

## Where Python code went

| Python | Go (`server/`) | Job |
|---|---|---|
| `entrypoint.sh`, uvicorn | `cmd/api/main.go` | Starts the process, stops it cleanly |
| `app/main.py` | `internal/httpapi/pipeline.go`, `server.go` | Host routing, security headers, CSRF, static files, route table |
| `app/routers/*.py` | `internal/httpapi/auth.go`, `keys.go`, `projects.go`, `apps.go`, `appwrite.go`, `admin.go`, `adminapps.go` | One function per route |
| `app/seo.py`, `app/static_cache.py` | `internal/httpapi/public.go`, `compress.go` | The landing page, `robots.txt`, sitemap and `security.txt`; compressed files |
| `app/routers/admin_docs.py`, `docs_content.py`, FastAPI's `/docs` | `internal/httpapi/docs.go` | The guides and the description of the API |
| `app/metrics.py` | `internal/metrics` | Counts requests for Prometheus |
| `app/manage.py` | `internal/manage` | `grant-admin`, `list-admins` and `reset-password`, for when no administrator can sign in |
| `alembic/` | `internal/store/migrate.go`, `internal/store/migrations/` | Changes the tables |
| `app/routers/app_ops.py`, `app/log_fetch.py` | `internal/httpapi/ops.go`, `logs.go` | How an app is doing (logs, events, metrics), and restart, image check and rollback |
| `app/routers/usage.py`, `wiring.py` | `internal/httpapi/usage.go`, `wiring.go` | Files, sizes and credentials of an app's database and bucket; the diagram of what it's connected to |
| `app/routers/jobs.py`, `app/jobs.py` | `internal/httpapi/jobs.go`, `internal/reconciler/cronjobs.go` | Scheduled jobs, one-off runs, sleep and wake |
| `app/routers/notifications.py`, `hooks.py`, `app/notifications.py` | `internal/httpapi/channels.go`, `internal/reconciler/deliver.go` | Notification channels and sending to them; deploy hooks |
| `app/providers/notify.py` | `internal/notify` | Which addresses are allowed, what a message looks like, and its signature |
| `app/cronspec.py` | `internal/cron` | Reads schedules, and spreads them so that jobs don't all start at once |
| `app/log_redact.py` | `internal/redact` | Masks secrets in logs |
| `app/dependencies.py` (`Depends(...)`) | `internal/httpapi/guards.go` | Who may call a route; each line of the route table names its guard |
| `app/schemas.py` (pydantic) | `internal/pyval` | Validates requests, with the same error bodies |
| `app/models.py`, `app/db.py` | `internal/store` | SQL and row types; `dialect.go` has the MySQL and PostgreSQL differences |
| `app/config.py` | `internal/config` | Environment variables |
| `app/platform_settings.py` | `internal/settings` | Admin settings and their limits |
| `app/resources.py` | `internal/resources` | What an app may use: defaults, an administrator's changes, the owner's choices |
| `app/custom_domains.py`, `app/cloudflare_ips.py`, `app/naming.py` | `internal/domains` | Custom domains, their DNS checks, fixed subdomains, and made-up hostnames |
| `app/spec.py`, `app/env_refs.py`, `app/health_path.py` | `internal/spec` | Spec files, and the rules for env vars and paths |
| `app/providers/registry.py`, `app/image_check.py` | `internal/registry` | Looks up an image and decides whether it may run |
| `is_public_ip` in `app/notifications.py` | `internal/netsafe` | An HTTP client that can't reach the platform's own network |
| `app/ratelimit.py` | `internal/ratelimit` | Login, signup and API key throttles |
| `app/security.py` | `internal/security` | Passwords, sessions, API key hashes |
| `app/crypto.py` | `internal/fernet`; the list of encrypted columns is in `internal/store/secrets.go` | Encrypted values in the database |
| `app/reconciler.py`, `app/quota.py`, `app/scheduler.py` | `internal/reconciler` | Makes the cluster match the database, enforces data limits, follows image tags, and runs all of it on a schedule in one process at a time |
| `app/k8s_manifests.py` | `internal/manifests` | What each app gets in the cluster, and the hash that shows a change |
| `app/providers/kube.py` | `internal/kube` | Talks to the Kubernetes API |
| `app/providers/mysql.py`, `postgres.py` | `internal/dbadmin` | Creates, limits, freezes and drops apps' databases |
| `app/providers/spaces.py`, `garage.py` | `internal/objectstore`, on `internal/s3` | The same for buckets |
| `app/backups.py`, `backup_sweeper.py`, `platform_backup.py`, `app/providers/backup.py` | `internal/backup` | Schedules, queues and starts backups, restores and downloads, keeps the right ones, and cleans up |
| `app/routers/backups.py` | `internal/httpapi/backups.go` | The routes for that, for owners and administrators |
| `app/security_alerts.py`, `abuse_signals.py`, `abuse_flows.py` | `internal/alerts`, `internal/hubble` | The rules for security alerts, and which addresses apps connect to |
| `app/kaisen/` (settings, builds, runs, files, uploads, restore points, foundation, spend, masking, pushes, deploys) | `internal/kaisen` | Kaisen's builds |
| `app/kaisen/worker.py`, `watchdog.py`, `builder.py` | `internal/kaisen/worker.go`, `step.go`, `workspace.go` | The worker, one step of a run, and the tools that read and write files |
| `app/kaisen/packages.py`, `pkgindex.py`, `reviewing.py` | `internal/kaisen/steward.go`, `registry.go`, `review.go` | The package check and the reviewer |
| `app/kaisen/checks.py`, `httptool.py`, `llm.py`, `prompts/` | `internal/kaisen/checks.go`, `httptool.go`, `model.go`, `prompts/` | Warnings about files, requests to the preview, calls of the model, and what it's told |
| `app/health.py`, `app/admin_diag.py` | `internal/reconciler/health.go`, `internal/httpapi/health.go` | How the cluster, the database servers and the backups are doing |
| `app/advisor.py`, `app/routers/advice.py` | `internal/advisor`, `internal/httpapi/advice.go` | The rules that give advice about an app |
| `json.dumps` behavior | `internal/pyjson` | Byte-identical JSON, which ETags and hashes depend on |

Three packages exist only for tests, and the server never imports them: `internal/kube/kubetest` (a small Kubernetes API that
keeps objects in memory), `internal/registry/registrytest` (images listed in a file) and `internal/servicetest` (databases,
buckets and notification channels in memory, and a bridge to the fakes of Python's tests).

## Third-party packages in use

`server/go.mod` lists them (it's `requirements.txt`), and `go.sum` pins their checksums.

| Job | Python | Go | Third party? |
|---|---|---|---|
| HTTP server | FastAPI, Starlette, uvicorn | `net/http` | No |
| Validation | pydantic, email-validator | our `pyval`, plus `golang.org/x/net` and `x/text` for international domains | Go team |
| Database access | SQLAlchemy | `database/sql` with SQL we write | No |
| MySQL driver | PyMySQL | `go-sql-driver/mysql` | Yes |
| PostgreSQL driver | psycopg | `jackc/pgx/v5` | Yes |
| SQLite, for dev and tests | built in | `modernc.org/sqlite` | Yes |
| Password hashes | bcrypt | `golang.org/x/crypto/bcrypt` | Go team |
| Session tokens | PyJWT | `golang-jwt/jwt/v5` | Yes |
| Encrypted values | cryptography (Fernet) | our `fernet`, on Go's `crypto/aes` and `crypto/hmac` | No |
| Spec files (YAML) | PyYAML | `go.yaml.in/yaml/v4`, from the YAML project | Yes |
| Image registries | httpx | `net/http` | No |
| Kubernetes | kubernetes | our `kube`, on `net/http` | No |
| Object storage | boto3 | our `s3`, on `net/http` | No |
| Network flows | grpclib | our `hubble`, on `net/http` | No |
| Anthropic API | anthropic | `anthropics/anthropic-sdk-go/v2`, the official one | Yes |
| GitHub | httpx | our `kaisen/github.go`, on `net/http` | No |
| Brotli compression | brotli | `andybalholm/brotli` | Yes |
| Metrics | prometheus-client | our `metrics`, on `net/http` | No |
| Migrations | Alembic | `pressly/goose/v3` | Yes |
| Scheduler | APScheduler | a goroutine with a timer per job | No |
| Logs | logging | `log/slog` | No |
| Tests | pytest | `testing` | No |
| Image processing | Pillow | none: it stays Python, in its own container | |

Other lines in `go.mod` marked `// indirect` are packages that these packages need.

There's no ORM on purpose. The queries are few and must match Python's exactly, row locks included, and SQL is easier to
compare than an ORM's output. `fernet` and `pyjson` are ours because their output must stay readable by the Python server.
Golden files made by Python check both.

`kube` and `s3` are ours because the server needs little of either: about a dozen kinds of Kubernetes objects and nine S3 calls.
The official libraries (`client-go`, `aws-sdk-go-v2`) would add dozens of packages to review and update for that. The cost is
that a new kind of call has to be written here. `s3` is checked against URLs that boto3 signed and a real Garage; `kube`
against what Python's client made of the same objects, and once by hand against a real cluster (k3s).

`hubble` makes one call, a stream of network flows, and reads seven fields of each. `net/http` already speaks the protocol
underneath (HTTP/2), so gRPC and protobuf weren't worth two more packages. It's checked against messages made by Python.

The model is the exception: `anthropic-sdk-go` is the official library, and Python uses the official one too. The API changes
often, answers arrive in pieces, and the worker has to send the model's own blocks back unchanged, so our own client would be a
lot to keep up with. It needs 15 more packages. A project's key is passed in with each call, and the library is told to ignore
keys in the server's environment.

`metrics` writes one kind of counter, one kind of histogram and a few numbers in Prometheus's text format, which is about 100
lines. The official library needs eight more packages. The comparison with Python reads both servers' `/metrics` after
thousands of requests.

## Database migrations

**Until the switch, nothing changes.** Alembic owns the schema, and `entrypoint.sh` runs `alembic upgrade head` before
the app starts. The Go server never changes the schema of a real
installation.

**After the switch**, `api migrate` applies SQL files built into the binary, with goose. Atlas's free edition drafts them. Each
change is three files with the same name, in `internal/store/migrations/`: one each for MySQL, PostgreSQL and SQLite. What was compared and tested is in [go-database.md](go-database.md).

What you'd notice:

- **Drafts still exist.** Atlas compares the schema you want with the current one and writes the SQL, much like Alembic's
  autogenerate. You review it.
- **MySQL can't undo half a migration**, with either tool, so keep one schema change per file.
- **Rollbacks work the same way.** Add a column in one release and stop using the old one in a later release, so the
  previous version still runs on the new schema.
- **Two pods starting together** are safe: `migrate` takes a lock, and the second one waits.
- **The databases can't drift apart.** `TestTablesAreTheSameEverywhere` fails if a table, column, length or unique key exists in
  one and not in the others.

`00001_baseline.sql` makes the tables as Alembic leaves them, with production's names for keys and indexes. When `migrate`
finds a database at Alembic's last revision, it counts that file as done and leaves the tables alone. At any other revision it
stops with an error.

Keep the Python image and the `alembic_version` table until you're sure you won't roll back to Python.

## Everyday commands

Run these in `server/`:

| Task | Command | Python equivalent |
|---|---|---|
| Run it | `ENVIRONMENT=dev DATABASE_URL=sqlite:///path/to.db go run ./cmd/api` | `uvicorn app.main:app` |
| Test | `go test ./...` (SQLite), `./test.sh` (all three databases) | `pytest` |
| Test one thing | `go test ./internal/httpapi -run TestCaps` | `pytest -k` |
| Coverage | `go test ./... -coverpkg=./internal/... -coverprofile=c.out && go tool cover -html=c.out` | `pytest --cov` |
| Format, lint | `gofmt -w . && go vet ./...` | `ruff` |
| Add or update a package | `go get github.com/x/y@latest && go mod tidy` | edit `requirements.txt` |
| Look for inputs that break something | `./fuzz.sh`, `./fuzz.sh 120` for longer | |
| Update the tables | `ENVIRONMENT=dev DATABASE_URL=... go run ./cmd/api migrate` | `alembic upgrade head` |
| Make someone an administrator | `api manage grant-admin <email>` | `python -m app.manage` |
| Compare with Python | `parity/run.sh`, `parity/run.sh mysql`, `parity/run.sh postgres` | |
| Python's tests against Go | `parity/pytest.sh` | |

## The command line

`cli-go/` is a separate module, so the CLI doesn't pull in database drivers. `internal/cli` has one function per command,
`internal/argparse` reads the arguments and writes the help text, and `internal/py` matches Python's text and JSON output. Its
only third-party package is `golang.org/x/term`, from the Go team. Run `cli-go/test.sh` for the tests, `cli-go/parity/run.sh` to
compare it with `cli/picopaas.py`, and `cli-go/parity/pytest.sh` to run Python's CLI tests against it.

## How Kaisen's worker works

`api worker` is the same binary as the API, in a pod of its own that can't reach the cluster. `worker.go` picks the oldest
run and does one step of it (`step.go`). A step is a few turns with the model, and each turn goes like this:

1. It loads the run and its settings, and checks the caps and whether someone stopped it.
2. It asks the model, without a transaction open, and records the cost first. If that fails, the run stops: nothing goes on
   that nobody pays for.
3. It runs each tool that the model called. The results and the model's answer are saved in one transaction.
4. When the model says it's done, the package check and the reviewer have a look. Either can send it back once.

Every write first locks the run and looks at it again, in `hold`, because a person can stop or delete it at any time. If the
worker dies, the next one finds the run in the database and goes on after the last saved step. A tool gives up after a while,
and a run without a sign of life is started again twice, then stopped.

To add a tool, describe it in `tools.json` and add it to `call` in `step.go`, or to `workspace.go` if it only touches files.

## How one request flows

`PATCH /projects/3`, for example:

1. `pipeline.go` checks the host, adds the security headers and refuses cross-site writes.
2. `server.go` finds the line in the route table: method, path, guard, function.
3. `guards.go` loads the session or API key and applies the guard. No match means 401 or 403.
4. The function in `projects.go` reads the body through `pyval`, then reads and writes through `store`.
5. It returns a value, which `pyjson` writes, or an error, which `server.go` turns into the status and body.

A query must be constant text with `?` for each value. To put one together in steps, start with `store.SQL("...")` and add
constants. If the compiler says it can't use a `string` as a `literal`, the query contains data: pass that as a value.

To have an app deployed again, call `store.RequeueApp`. It skips suspended apps, so a change to one can't start it. Don't
write `status` from a value you read earlier: put the condition in the `UPDATE` instead, as `verifyDomain` does.

To add a route, add a line to the table in `server.go` and write its function. `TestRoutesMatchReference` fails if the
Python server doesn't have the same route with the same guard. If the route reads a body or query parameters, add them to the lists in
`injection_test.go`.
