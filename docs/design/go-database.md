# Go server: database library and migrations

Researched and tried on 2026-12-30 for Chas's requirement: the platform's own database must run on MySQL and PostgreSQL.
Chas approved all of it on 2026-12-30.

## Decisions

1. **Queries:** keep plain SQL, and add a small layer in `internal/store` that adapts it to each database.
2. **Migrations:** goose applies them, from inside the binary. Atlas's free edition drafts them on a developer's machine.
3. **CI** runs the Go server's tests against both databases on every change. This is what keeps the independence real,
   whichever library we use.

## How independent the Python server really is

Tested with today's code on PostgreSQL 17 and MySQL 8.4:

| Check | Result on PostgreSQL |
|---|---|
| Create the 41 tables from the models | Works |
| The 30 ported routes, same requests to both databases | The same answers, with one exception below |
| `alembic upgrade head` on an empty database | **Fails**: a migration uses MySQL's `FROM DUAL`. Later ones weren't reached |
| An id too large for the column (`DELETE /api/keys/999...`) | **500** instead of 404 |
| Only one replica runs the reconciler | **No lock.** `app/scheduler.py` lets every replica run it on anything but MySQL |
| Only one Kaisen worker runs | Its lock is also MySQL's `GET_LOCK`; not tested |
| Backup of the platform's own database | MySQL only |

So SQLAlchemy kept the queries portable, and the parts around them weren't. Go has to solve those parts with any library.

## Queries: what was compared

The same small program ran with each library on MySQL, PostgreSQL and SQLite: insert and read back the id, detect a
duplicate, store hostile text, and hold a cap of 5 against 20 simultaneous requests (K174). All three passed those checks
on all three databases (duplicate detection wasn't tried with Bun).

| | Plain SQL plus our layer | GORM | Bun |
|---|---|---|---|
| Feels like | Writing SQL | SQLAlchemy's ORM | SQLAlchemy Core |
| Lookup time, MySQL / PostgreSQL | 317 / 156 µs | 321 / 158 µs | 169 / 155 µs |
| Values sent apart from the SQL | Yes | Yes | **No**, it writes them into the SQL text |
| Main risk | SQL that only one database accepts; CI catches it | Conditions that silently disappear | Relies on Bun's own escaping |
| Code already written | 94 statements stay | Rewrite | Rewrite |

- **GORM** is the closest to what Python has. But `Where(&Project{Key: ""})` drops the empty condition and matches every
  row; in the trial it returned a row that didn't match. In a permission check, that's a security hole. There are ways
  around it, and each query has to remember them.
- **Bun** is faster on MySQL because it skips a round trip, for the reason in the table. Correct escaping passed our test,
  but separate values are the stronger protection.
- **Plain SQL** needs a small file to cover the differences: `?` or `$1`, quoting a column named `key`, getting a new
  row's id, recognizing a duplicate, and named locks.

Ruled out without a trial: **sqlc** generates code per database and doesn't do dynamic filters, which the admin pages
need. **Ent** has its own schema language and generates a lot of code. **go-jet** generates separate code per
database. **sqlx** hasn't had a release since April 2024.

PostgreSQL's driver would be `jackc/pgx/v5`. Versions before 5.9.2 have known security holes; the current one is 5.14.1.

## Migrations: what was compared

| | goose + Atlas for drafts | Atlas alone | golang-migrate | Keep Alembic |
|---|---|---|---|---|
| MySQL and PostgreSQL | Yes | Yes | Yes | Yes, after fixes |
| Drafts migrations for you | Yes | Yes | No | Yes |
| Built into the binary | Yes | Not tried | Yes | No: needs a Python image |
| Safe with several pods starting | Yes, tested | Not tried | Not tried | Not today |
| One file for both databases | No | No | No | **Yes** |
| License | MIT; Atlas Apache 2.0, only a dev tool | Apache 2.0, extras paid | Open source | MIT |

**Tested:**

- Atlas drafted a new table and an added column correctly for both databases, in goose's file format.
- Three copies of goose started at the same moment on each database. One applied the migrations and the others waited.
- A migration whose second statement fails left nothing behind on PostgreSQL. **On MySQL the first statement stayed**, and
  the retry then failed on it. That's MySQL, not the tool, and Alembic has it too. So: one schema change per file.

**Why not keep Alembic?** Its real advantage is one file for both databases. The price is a Python image, plus Python
models kept in step with the Go code forever, only for migrations.

**The cost of the recommendation:** each schema change is three files with the same name, for MySQL, PostgreSQL and the SQLite
that development and tests use. Atlas drafts them. A test fails if their tables, columns or unique keys differ.

## How it would work

- **Until the switch**, Alembic owns the schema, as now.
- **At the switch**, each database gets a baseline file. Production has `alembic_version` at the last revision, so the
  `migrate` command records its baseline as done without running it. At any other revision it stops.
- **The baseline is what production has**, not what the Python models say. Compared on MySQL 8.4 on 2026-12-31, all columns are
  the same. One foreign key is only in the models (`kaisen_builds.app_id`), because its Alembic migration leaves it out.
- **PostgreSQL starts at its baseline.** The old Alembic files never have to run there.
- **Deploys** run `migrate` before the API starts. A failure stops the rollout and the old version keeps serving.

Production stays on MySQL. This doesn't include a tool to move an existing installation from one database to the other.

## What's built

`server/internal/store/dialect.go` holds everything that differs between the databases. Queries are written once:

- `?` for a value and backticks around a column named after a keyword. A thin wrapper around PostgreSQL's driver turns them
  into `$1` and `"key"`, so a query can't forget to.
- `TRUE` and `FALSE`, never 1 and 0.
- Only constant text is a query. Values always go through `?`, and anything else doesn't compile (`query.go`).
- `db.Insert` for a new row's id, `db.ForUpdate()` for a row lock, `db.TryLock` for a lock that one process holds. On MySQL
  it can take the same named lock as the Python server, so the two never both run the reconciler.

`server/test.sh` runs the Go tests on SQLite, PostgreSQL and MySQL at the same time, and `server/parity/run.sh postgres`
compares both servers on PostgreSQL. Both are in CI. The first PostgreSQL run found a real bug: `is_personal = 0` failed
every project creation.

**Differences that stay**, in both servers, because they come from the database:

- MySQL ignores case and accents when it compares text, so "Ünï" and "uni" count as the same project name. PostgreSQL and
  SQLite don't.
- MySQL's times have whole seconds; PostgreSQL's have microseconds. Lists sorted by time can differ within a second.

`server/internal/store/migrate.go` is the `migrate` command, and `TestAdoptAlembic` plays the switch on every database.
`server/parity/run.sh` does the same with a database that Alembic really made. Platform self-backup for PostgreSQL belongs to the
backups slice.

## Also decided

- **CLI:** works unchanged against the Go server. It's rewritten in Go (`cli-go/`), as one downloadable file.
- **Kaisen's app foundation** stays Python, because it's copied into customers' apps. So does the preview runtime image.
- **Image processing** already runs as its own container. It stays in Python, because Go has no equal to Pillow
  in its standard library and the container is isolated anyway.

Sources: [goose](https://github.com/pressly/goose), [Atlas community edition](https://atlasgo.io/community-edition),
[GORM](https://github.com/go-gorm/gorm), [Bun](https://github.com/uptrace/bun), [sqlc](https://docs.sqlc.dev),
[pgx](https://github.com/jackc/pgx).
