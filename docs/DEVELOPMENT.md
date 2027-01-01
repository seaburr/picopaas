# Development notes

## Where new work goes (2027-01-01)

New features and fixes go into the Go server (`server/`) only. The Python server (`app/`) stays as the way back until its code is
removed, and the comparison with it still guards everything it can do. So when you add something that only Go has:

- **A route:** list it in `added` in `server/internal/httpapi/server_test.go`, describe it in `server/internal/httpapi/openapi.json`
  (edited by hand now), and add a body that works to `bodies` in `injection_test.go` and a line to the calls in `faults_test.go`. The
  tests say so if you forget.
- **A table or column:** add a file with the same name for all three databases in `server/internal/store/migrations/`, one schema change per file. Then
  run `UPDATE_TABLES=1 go test ./internal/store -run TestTablesAreTheSame`. Only add: Python must still start on the same database.
  An encrypted column goes into `secrets` in `internal/store/secrets.go` too.
- **Another text for something Python has:** add a mask to `MASKS` in `server/parity/parity.py` and `masks` in `replay_test.go`.

## Locking and caps (K174)

**Rule.** A `SELECT ... FOR UPDATE` (or `FOR SHARE`) that guards a cap or a "last one" check must be the first statement of
its transaction, or every check after it must itself be a locking read.

**Why.** On MySQL (InnoDB, REPEATABLE READ) a transaction's consistent read view is fixed at its first plain (non-locking)
SELECT. Request auth, `_get_app_or_404` and friends are plain reads, so by the time a route reaches its lock helper the view
is already fixed. A request that then wins the lock counts with that older snapshot and misses what the request ahead of it
just committed: both pass the cap. SQLite ignores FOR UPDATE and serialises writers, so the bug never shows there. K171
(backup enqueue) and K174 (project caps, volumes capacity, last admin) were this bug.

**Right pattern.** `app/db_locking.py` has the details.
1. Lock first: `db_locking.lock_first(session, stmt)` commits the open read transaction, then runs the locking SELECT. Use the
   helpers built on it: `projects.lock_project(db, project_id)` / `projects.lock_projects(db, ids)` (ascending ids, one
   statement, so no deadlock) and `backups.lock_app`. Read ids BEFORE the call: the commit expires loaded objects, and
   touching one afterwards runs a plain SELECT before the lock.
2. Or make the check a locking read: InnoDB answers locking reads from the latest committed rows. When the locked read IS the
   count (`volumes._locked_total_in_use`, `admin._active_admin_count`, the Kaisen `_fenced` check), mark it with
   `db_locking.locked_read(stmt, "reason")`; use this when committing first would persist a half-edited object.
3. Take several locks in one fixed order (ascending id), never loop `lock_project` (the second call would read between locks).

**The guard.** `db_locking.install_guard()` listens to the ORM `do_orm_execute` hook, remembers per transaction whether a plain
SELECT ran, and raises `LockOrderViolation` when a locking read follows it unless the statement carries the `k174_ok`
execution option (set by `locked_read`, reason mandatory). It reads the intent from the statement, so it works on SQLite where
FOR UPDATE is not rendered. tests/conftest.py installs it for every test. In dev set `K174_GUARD=1` (ignored outside
`ENVIRONMENT=dev`, never on in production). Each locking site also needs a SQLite statement-order test and a
`@pytest.mark.mysql` two-session test, see tests/test_backups_lock_mysql.py and tests/test_k174_locking.py (the MySQL tests
use `MYSQL_TEST_ROOT_URL` or `MYSQL_ADMIN_URL`, run by the mysql-integration CI job).

## A suspension always wins (K252)

Routes and the scheduler load an app, wait for something outside (a registry, DNS, Kubernetes), then set its status. If an
administrator suspends the app during that wait, the late write must not start it again. A `before_flush` listener in
`app/db_locking.py` handles this for every ORM write: when an app's status changes, it reads the row again under a lock and
keeps `suspended`.

- To lift a suspension, read `app.status` first. If the session never loaded the old status, the listener treats the write
  as a stale one and the app stays suspended.
- The listener doesn't see `Query.update()` or raw SQL. Put `status != 'suspended'` in the `WHERE` there.
- `tests/test_suspension_races.py` and the two-session MySQL test in `tests/test_k174_locking.py` cover this.
