# PicoPaaS CLI

`picopaas` deploys and manages apps from your terminal. It's a thin HTTP client for the platform API: it
talks only to PicoPaaS (`PICOPAAS_URL`) and never connects to your database server or blob storage bucket.
It's a single file with nothing else to install.

## Install

**Account → API keys** links to the CLI that matches your platform's version. All versions are on the
[releases page](https://github.com/seaburr/picopaas/releases). In a terminal, this gets the newest one on a Mac with Apple
silicon:

```bash
curl -fL -o picopaas https://github.com/seaburr/picopaas/releases/latest/download/picopaas-macos-arm64
chmod +x picopaas
sudo mv picopaas /usr/local/bin/
picopaas --version
```

For another system, change the end of the address:

| System | File |
|---|---|
| macOS, Apple silicon | `picopaas-macos-arm64` |
| macOS, Intel | `picopaas-macos-amd64` |
| Linux, x86-64 | `picopaas-linux-amd64` |
| Linux, ARM64 | `picopaas-linux-arm64` |
| Windows, x86-64 | `picopaas-windows-amd64.exe` (rename it to `picopaas.exe` and put it in a folder on your `PATH`) |

To check a download, compare its SHA-256 with the line in `SHA256SUMS` from the same release: `shasum -a 256 FILE` on macOS,
`sha256sum FILE` on Linux, `Get-FileHash FILE` in PowerShell. With the GitHub CLI,
`gh attestation verify FILE --repo seaburr/picopaas` also proves that it was built from this repository.

### If macOS or Windows blocks it

The files aren't signed with an Apple or Microsoft certificate, so your system may refuse a copy that you downloaded in a
browser. Check its SHA-256 as above, then allow that one file:

- On macOS, run `xattr -d com.apple.quarantine picopaas-macos-arm64`. You can also try to open it once, then go to
  **System Settings → Privacy & Security** and choose **Open Anyway**. A copy downloaded with `curl` normally isn't blocked.
- On Windows, run `Unblock-File picopaas-windows-amd64.exe` in PowerShell. If SmartScreen shows a warning, choose
  **More info**, then **Run anyway**.

## Setup

Create a `pp_sk_` API key under **Account → API keys**, then:

```bash
export PICOPAAS_TOKEN=pp_sk_...            # PICOPAAS_URL defaults to https://platform.picopaas.xyz
picopaas apps
```

`PICOPAAS_TOKEN` (required) is your API key; `PICOPAAS_URL` is optional. `--help` (also per command) lists flags. `-v` (before the command) adds HTTP status codes to error messages.
Output is plain text for people; scripts should check the exit code (0 ok, 1 error), not the wording.

| Command | What it does |
|---|---|
| `apply -f FILE [--secret NAME=value ...]` | Create or update an app from a YAML spec. |
| `apps` | List your apps. |
| `status NAME` | Show state, URL, health, usage and, if it failed, why. |
| `logs NAME [--tail N] [--pod POD]` | Print recent logs. |
| `restart NAME` | Restart, pulling the latest image for the tag. |
| `check-image NAME` | Re-check the image tag now and roll out a new image. |
| `sleep NAME` / `wake NAME` | Scale an app to zero pods (database, storage and domains stay) / bring it back. |
| `events NAME` | Show recent restart events. |
| `versions NAME` / `rollback NAME DIGEST` | List earlier image versions / redeploy one. |
| `export NAME [-o FILE]` | Print the app as a YAML spec. |
| `usage NAME` | Show database and blob storage usage. |
| `rotate NAME --db` or `--storage` | Rotate the database password or bucket keys. |
| `storage upload NAME FILE [--key K]` | Upload a file to the app's bucket (default key: the file name). |
| `storage download NAME KEY [-o FILE]` | Download one object. |
| `storage-delete NAME --prefix P` or `--all` | Delete objects from the app's bucket. |
| `domain NAME [--set HOST \| --verify \| --remove]` | Manage the custom domain. |
| `delete NAME --yes` | Permanently delete the app. |

Commands take the app's `name`, not its id. A name you don't own prints `No app named X`.

## apply

```bash
picopaas apply -f app.yaml --secret API_TOKEN=s3cret
```

Deploys your app (creating it, or updating your existing app with that `name`) and prints the result with a next step:

```
Created my-app (queued). It'll be live in about a minute at https://<hostname>
Check progress: picopaas status my-app
```

If the app has already failed, the first line says so and gives the reason. On update, a secret without
`--secret` keeps its stored value, and anything you remove from the file (env, secrets, healthCheck) is removed from the
app. Repeat `--secret` per secret; each must be declared under `secrets:` in the spec.

Example `app.yaml` (max 64KB, no YAML anchors/aliases, unknown keys rejected):

```yaml
apiVersion: picopaas/v1
name: my-app
image: ghcr.io/me/app:1.2
port: 8080
healthCheck: { enabled: true, path: /healthz }   # optional; off by default, path defaults to /healthz
allowSensitivePaths: false                       # optional; true lets paths like /.env reach your app
resources: { db: true, db_engine: pg, storage: false }   # db_engine: mysql (default) or pg; fixed once created
                                                   # optional lowered limits: cpuM, memoryMi, scratchMi, storageMb (below)
env:
  LOG_LEVEL: info
  DATABASE_URL: ${{ db.url }}
secrets:
  - API_TOKEN
```

`image` above is a placeholder; use your own image (or start from a template on the Templates page), or `apply` fails with `error: Couldn't find that image, or it's private. Check the name and tag. If it's
private, add a login for its registry.` For a private image, set `PICOPAAS_REGISTRY_USER` and `PICOPAAS_REGISTRY_TOKEN` the first time; the login is saved with the app ([USER_GUIDE.md](USER_GUIDE.md), section 3e). Env values must be strings (quote numbers and booleans). `port` is 1024-65535.

`resources.cpuM`, `memoryMi`, `scratchMi` and `storageMb` (optional integers) lower CPU (millicores), memory (MiB), scratch disk (MiB) and bucket quota (MB) below the platform maximum, e.g. `resources: { memoryMi: 256, cpuM: 100 }`. A value outside the allowed range fails `apply` with a `resources:` error naming the range. Leaving a key out keeps the current value; `null` goes back to the maximum. An app accepts 12 changes per hour (`429`; `apply` prints the server's message). `picopaas export` doesn't write these keys, so applying an exported file leaves them unchanged. Details: [USER_GUIDE.md](USER_GUIDE.md), "Lowering resources".

`healthCheck.enabled` (default false) turns on HTTP readiness and liveness probes against `path` on your app's port;
2xx or 3xx is healthy. `path` must start with `/`, at most 255 characters, using only letters, digits
and `._~!$&()*+,;=:@/%-`. Changing it redeploys the app. The platform sets the `PORT` env var to your app's port
unless you set it. The full format is in [USER_GUIDE.md](USER_GUIDE.md), section 4.

## projects and --project

`projects` lists your projects (`SLUG NAME ROLE APPS MEMBERS`, apps as used/limit). Every command accepts `--project SLUG`
(slug, name or id; `personal` = your personal project) or env `PICOPAAS_PROJECT`. With `cron`, `storage` and `backup`, put it
before the subcommand, as in `picopaas storage --project acme upload my-app logo.png`:

- `apply` deploys into that project (the spec's `project:` key does the same; a conflict is an error). With neither, the app goes into your personal project.
- `apps` lists only that project's apps; other commands look the name up inside it.
- Without `--project`, names are looked up across all your projects; a name shared by two projects errors and asks for `--project`.

## apps and status

`apps` prints a `NAME  URL  STATUS` table, or `No apps yet. Create one with: picopaas apply -f app.yaml`.

`status NAME` shows `name`, `url`, `status`, then, when present, `detail` (why it failed and what to do),
`retry` (when it'll be retried) and `event` (a recent restart), then `image` and `health`. It also shows
`replicas` when more than one, the database `engine` (MySQL or PostgreSQL) and database and blob storage usage against caps. Statuses read `queued` (API `pending`) and `failed` (API `error`).

## logs

`logs NAME` prints the last 200 lines per pod (`--tail N`, 1 to 1000). With several replicas it prints every pod under `=== pod NAME ===` headers plus a stderr note listing the pod names; `--pod NAME` selects one. If no pod runs or logs can't be read, the reason goes to stderr.

## restart and check-image

`restart NAME` pulls the latest image for the tag and restarts; if the new image fails the checks
it's skipped and the old one restarts. `check-image NAME` re-resolves the tag now and rolls out a changed image
if it passes the checks (apps also check every 10 minutes unless `auto_update` is off). It reports whether
a rollout started, the new image was skipped (with the reason), or the app is current. A suspended app
can't be restarted (409).

## sleep and wake

`sleep NAME` scales the app to zero pods. Its database, storage, volume and domains stay, it still counts toward your
app limit, and its address answers 503 until you wake it. `wake NAME` brings it back; it's refused (409) if your
project is over its app limit or the app is suspended. The deploy hook and `restart` don't wake a sleeping app.

## events

`events NAME` lists recent restart events, newest first, as `WHEN  KIND  MESSAGE`; kinds are `disk`, `evicted`,
`oom` (out of memory) and `crashed`.

## versions and rollback

`versions NAME` lists up to five earlier image versions that ran successfully (digest, age, image ref), marking
the current one. `rollback NAME DIGEST` redeploys one; a digest not in the list is rejected.

## export

`export NAME` prints the app's current settings as a `picopaas/v1` spec on stdout, ready to edit and `apply`; `-o FILE` writes a file instead. Secret values are never exported, only their names under `secrets:`, so pass them again with `--secret` on apply.

## usage

`usage NAME` shows live database and blob storage bucket usage, printing
`size / cap MB` for each, flagging `OVER CAP, read-only`; for a bucket it also lists the largest prefixes. An app with
neither says so.

## rotate

`rotate NAME --db` or `--storage` replaces the database password or bucket access keys, printing
`Rotated the database password for NAME. The app is restarting.` (or `Rotated the blob storage bucket keys for ...`).
It fails with a 409 explanation if the database or bucket is still being created or the app has none.

## storage upload / download

`storage upload NAME FILE [--key K]` streams a local file into the app's bucket through a presigned link (the CLI never sees bucket
credentials). The file must fit the remaining quota and the bucket must not be over its cap. `storage download NAME KEY
[-o FILE]` streams one object to disk (a read-only key works); upload needs a full-scope key.

## storage-delete

`storage-delete NAME --prefix P` deletes objects in the app's bucket whose key starts with `P`; `--all` deletes every
object. Use it to free an over-cap bucket (read-only until under its cap), so writes work again. It deletes up to 5000 objects
per run and prints how many were deleted and how much is left; if more remain, run it again. Once under the cap, writes return and the app restarts. It touches only the bucket; there's no CLI
command for database contents (see below).

## domain

`domain NAME` shows the app's custom domain, if any. `--set HOST` attaches one and prints the DNS records to create
(a TXT ownership proof and a CNAME to the platform). `--verify` checks them: on success the domain turns `active`;
otherwise `problem:` says what is missing and it stays `pending`. `--remove` detaches it; the generated address keeps
working. If custom domains are disabled platform-wide, the command prints the server's explanation.

## backup

```
picopaas backup list <app>
picopaas backup run <app>
picopaas backup enable <app>      # scheduled (daily) backups on; they are opt-in
picopaas backup disable <app>     # scheduled backups off; `backup run` still works
picopaas backup download <app> [backup_id] [-o file] [--run RUN_ID]
picopaas backup restore <app> <run_id> [--confirm <app>]
```

A backup is one package of parts (database, blob storage, volume). `list` shows whether scheduled backups are on and the recent
backups, one row each (id, how, status `running`/`succeeded`/`partial`/`failed`, parts, size) with the error of any failed part, plus a note when
the volume isn't backed up (it needs a bucket-scoped backup key; ask the admin). `run` queues a backup now (one per app per hour) and prints its id.
`download` prepares the backup as one `.tar.gz` package (`MANIFEST.json`, `database.sql.gz` or `database.pgdump`, `blob-storage.tar.gz`,
`volume.tar.gz`; only the parts that succeeded), waits for it, and saves it. With no id it fetches the newest finished backup
(a partial one is fine; a note says what is missing) into the current directory, named by the platform; with an id (from `list`) it
fetches that one; `-o` sets the file name. `--run RUN_ID` fetches a single part (one run, in its own file) instead.
Preparing a file takes seconds to a few minutes; at most 3 downloads per app per hour.

`restore` puts a succeeded `db` or `bucket` run (run ids are on `list`'s "Restorable parts" line) back into the app. Before
sending anything it says what will happen: a safety backup of the current data is taken first, then the backup replaces the app's
current database or blob storage; if the safety backup fails nothing changes. You type the app's name to confirm; scripts pass
`--confirm <app>` (without a terminal and without `--confirm` the command errors and changes nothing). On success it
prints the restore's and the safety backup's run ids; follow them with `picopaas backup list <app>`, where restores appear under
"Restores:" (trigger `restore`). API errors show as the server wrote them (429 says how many minutes to wait). Limits: 3
restores per app per day, one backup or restore at a time. A backup whose snapshot retention removed shows `(expired)` in `list`, is left off the "Restorable parts" line, and `restore` of it exits with the 409 message (using no daily restore).

## wiring

```
picopaas wiring <app> [--json]
```

Shows what the app is connected to: a first line for the app (health, replicas, CPU and memory used/limit, restarts), then one line
per connection, grouped: `routes` (domains that reach the app), `service` (the cluster Service in front of the pods: ports and ready endpoints from the latest sample), `uses` (database, storage, volume with used/cap), `backed up to` (backups
status and last success), `references` (other apps whose URL appears in this app's env vars, with the env key). An app with nothing
attached prints only its line and domain. `--json` prints the raw `GET /apps/{id}/wiring` response.

## admin backup restore

Platform administrators only (an admin's full-scope key).

```
picopaas admin backup restore <run_id> --to <app> [--overwrite-source]
```

Restores a succeeded database or blob storage backup run (ids are in `GET /apps/{id}/backups`) into `<app>` (name, or numeric id
when names clash across owners), **replacing** its database tables or bucket contents. The source app is refused unless
`--overwrite-source` is given and that app is suspended. The restore runs as a Job within a minute; see `GET /apps/{id}/backups` for the result.

## run

`run NAME [--timeout SECONDS] -- COMMAND...` starts the command once in the app's environment (its image, env vars and secrets,
same caps and network rules), waits for it and prints its output. The exit code is 0 only when the command succeeded; when it failed, `picopaas run` exits with the command's own exit code (1 if none was reported); a failure
prints the reason on stderr (for example `DeadlineExceeded` when it ran past the time limit). Options such as `--timeout` and
`--project` go before or after `NAME`, but before the command. Everything after `--` is the argument
list and **replaces the image entrypoint**, so use `-- sh -c "..."` when you need a shell. One run at a time per app, 30 per day,
only while the app is running. Output is shown when the run ends (last 1000 lines, 64 KiB, secrets masked).

```bash
picopaas run myapp -- python manage.py migrate
picopaas run myapp --timeout 60 -- sh -c "ls -la /data"
```

## cron

Scheduled jobs of an app (UTC, five-field schedules at least 5 minutes apart, up to 3 per app).

```bash
picopaas cron ls myapp
picopaas cron add myapp nightly "0 3 * * *" -- python cleanup.py
picopaas cron logs myapp nightly      # output of the latest run (kept about an hour)
picopaas cron rm myapp nightly
```

`cron ls` shows `NAME  SCHEDULE  STATE  LAST RUN  COMMAND`; `STATE` is `active`, `disabled` or `paused` (the app is asleep or suspended).

## delete

`delete NAME --yes` permanently deletes the app and its database and blob storage data. Without `--yes` it
refuses and changes nothing.

## kaisen (Preview)

Drive Kaisen builds from scripts and CI. BUILD is a numeric id or a build name or slug (a name shared by several builds is
refused; use the id or `--project`). Everything returns 404 when Kaisen is off. A read-only API key is enough for `ls`
and `status`; the other commands start runs that spend the project's Anthropic budget, within its caps.

| Command | What it does |
|---|---|
| `kaisen ls [--project P]` | List builds: id, name, status, app URL, cost, open questions. |
| `kaisen new NAME --brief-file PATH\|- [--project P] [--plan-first\|--no-plan-first] [--no-start]` | Create a build from a brief file (`-` reads stdin) and start it. `--no-start` creates it idle; start it with `resume`. Without a plan flag the project default applies. Exits 1 if the build was created but couldn't start (for example no Anthropic key in the project's Kaisen settings). |
| `kaisen status BUILD [--watch]` | Name, id, status, app URL and state, cost, last error, and open questions with their inbox ids. |
| `kaisen answer BUILD TEXT [--item ID]` | Answer the build's open question. With several open, `--item ID` is required; with none, exits 1. |
| `kaisen change BUILD TEXT` | Ask for a change to a finished build. |
| `kaisen deploy BUILD` | Deploy the build's files to its app. |
| `kaisen stop BUILD` | Stop a run that is waiting on a question (a running run can't be stopped, in the CLI or the UI). |
| `kaisen resume BUILD` | Start, or resume a stopped or failed build. |

`status --watch` polls every few seconds, prints only when something changes, and exits when the build finishes or needs
you, so a CI job can branch on the code:

| Exit | Meaning |
|---|---|
| 0 | done (the run finished; `status` shows whether the app is live) |
| 1 | failed, stopped, or never started |
| 2 | waiting on an open question (answer it with `kaisen answer`) |
| 130 | interrupted with Ctrl-C; the build keeps running |

```bash
picopaas kaisen new todo-check --brief-file brief.md --project demo
picopaas kaisen status todo-check --project demo --watch; echo "exit $?"
```

Settings, the Anthropic and GitHub keys, restore and fork stay in the web UI.

## Database access

The CLI doesn't connect to your database server, which is reachable only from your running app: put
`DATABASE_URL: ${{ db.url }}` (or `db.host`, `db.port`, `db.name`, `db.user`, `db.password`, `db.ca_cert`, `db.ca_cert_body`, `db.ca_file`; a value may mix text and up to 16 refs, and is at most 8 KiB) under `env:`
in the spec and read it in your code. Change data or schema from the app (for example a migration at
startup). Check size with `usage`; if the database is over its cap, delete rows or drop tables from the app and
writes return once it's under the limit. Connection and TLS examples per engine: [USER_GUIDE.md](USER_GUIDE.md), section 6.

## Errors

Errors print `error: <message>` and exit 1, with the server's plain-language explanation (for example
`error: Your blob storage bucket is still being created. Try again in a minute.`); `-v` prefixes the HTTP code. A missing
token, a 429 (this API key's request budget, with the wait in seconds), a 401, an unreachable server and a timeout each say what to check (`PICOPAAS_TOKEN`, `PICOPAAS_URL`, your
network).
