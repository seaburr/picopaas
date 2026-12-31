"""Python's backup engine against Go's: the same random apps in two databases, and the same made-up cluster and bucket. Backups,
restores, downloads and deletions are asked for, jobs end well or not, and time goes by. After every step the rows, the answer,
and everything sent to the cluster and the bucket, down to each job's manifests, must be the same.

    backups.py <python db url> <go db url> <go test binary of internal/backup> [rounds]

Backups are configured by the environment of run.sh.
"""
import json
import logging
import os
import random
import re
import subprocess
import sys
from datetime import datetime, timedelta
from pathlib import Path

sys.path[:0] = [str(Path(__file__).parents[2])]
os.environ["DATABASE_URL"] = sys.argv[1]
PY_URL, GO_URL, BINARY = sys.argv[1:4]
ROUNDS = int(sys.argv[4]) if len(sys.argv) > 4 else 40

from sqlalchemy import DDL, create_engine, event, func, insert, inspect, select, text  # noqa: E402
from sqlalchemy.orm import Session as Base_, sessionmaker  # noqa: E402

from app import backup_sweeper, backups, config, crypto, models, platform_backup, platform_settings  # noqa: E402
from app.db import Base  # noqa: E402
from app.providers.backup import BackupRunner, BackupRunnerError, JobStatus, job_manifests, parse_pod_output  # noqa: E402

logging.disable(logging.CRITICAL)
config.DATABASE_URL = "mysql+pymysql://pico:p%40ss%2Fw@db.example.com:25060/platform"  # what the jobs for it are told; Go has the same
START, DAY = datetime(2031, 3, 4, 2, 58, 1), 24 * 60
MIB = 2 ** 20
TABLES = [t for t in Base.metadata.sorted_tables if t.name in {
    "users", "projects", "apps", "db_servers", "app_databases", "app_storage", "app_events", "app_backup_config", "backup_sets", "backup_runs", "platform_backup_runs",
    "notification_channels", "notification_outbox", "audit_log", "platform_settings"}]
SECRET = re.compile("_encrypted$|_enc$")


@event.listens_for(Base_, "do_orm_execute")
def in_order(state):
    """Python leaves the order of many rows to the database, and PostgreSQL's changes with every update. Go says "by id"."""
    s = state.statement
    if state.is_select and not s._order_by_clauses and not s._group_by_clauses and s._limit_clause is None and len(s.column_descriptions) in (1, 2):
        d = s.column_descriptions[0]
        if d["expr"] is d["entity"] and d["entity"] is not None and not s._distinct:
            state.statement = s.order_by(*inspect(d["entity"]).primary_key)


class Runner(BackupRunner):
    def __init__(self, step):
        self.step, self.calls = step, []

    def note(self, *call):
        self.calls.append(list(call))
        if call[0] in self.step["broken"] or call[0] in ("start", "status") and call[-1] in self.step["broken"]:
            raise BackupRunnerError("refused")

    def start(self, spec):
        self.calls.append(["manifests", *job_manifests(spec)])
        self.note("start", spec.name)

    def status(self, job_name, namespace=None):
        self.note("status", namespace or config.BACKUP_NAMESPACE, job_name)
        end = self.step["ends"].get(job_name, {"state": "missing", "lines": []})
        result, error = parse_pod_output(end["lines"])
        if end["state"] == "succeeded":
            return JobStatus("succeeded", result=result)
        return JobStatus(end["state"], error=error or "the backup job failed" if end["state"] == "failed" else None)

    def cleanup(self, job_name, namespace=None):
        self.note("cleanup", namespace or config.BACKUP_NAMESPACE, job_name)

    def sweep(self, active):
        self.note("sweep", config.BACKUP_NAMESPACE, sorted(active))
        return 0

    def sweep_namespaces(self, namespaces, active):
        for ns in namespaces:
            self.calls.append(["sweep", ns, sorted(active)])
        return 0

    def sweep_orphans(self, namespaces, active, min_age_seconds, limit):
        self.note("orphans", namespaces, sorted(active), min_age_seconds, limit)
        return dict(zip(("jobs", "pods", "secrets"), self.step["orphans"]))

    def delete_exports(self, keys):
        self.note("delete", list(keys))

    def sweep_exports(self, older_than_seconds):
        self.note("exports", older_than_seconds)
        return self.step["old"]

    def abort_stale_uploads(self, older_than_seconds, limit):
        self.note("uploads", older_than_seconds, limit)
        return self.step["uploads"]

    def repo_app_ids(self):
        self.note("repositories")
        return set(self.step["repositories"])


class Round:
    def __init__(self, seed):
        self.r = random.Random(seed)
        self.now, self.jobs, self.seen = START + timedelta(minutes=self.r.randrange(3 * DAY)), {}, {}

    def maybe(self, v, odds=0.5):
        return v if self.r.random() < odds else None

    def fill(self, s):
        r, maybe, enc = self.r, self.maybe, lambda v: "unreadable" if r.random() < 0.02 else crypto.encrypt(v)
        s.add_all(models.User(email=f"u{i}@example.com", password_hash="x") for i in range(3))
        s.flush()
        users = [u.id for u in s.query(models.User)]
        s.add_all(models.Project(name=f"p{i}", slug=f"p{i}", created_by=users[0], status="active") for i in range(2))
        for i in range(2):
            s.add(models.DbServer(name=f"s{i}", host=f"db{i}.example.com", port=3306 + i, admin_user="root", admin_password_encrypted=enc("x"), max_databases=30, status="active",
                                  engine=("mysql", "pg")[i], ca_cert=maybe("a certificate"), flavor="do-managed"))
        for key, values in {"backups_enabled_default": (1,), "backup_max_held_per_app": (1, 2, 3), "backup_max_bytes_per_app": (100 * MIB,), "backup_max_bytes_total": (400 * MIB,),
                            "backup_export_max_per_hour": (1, 2)}.items():
            if r.random() < 0.4:
                s.add(models.PlatformSetting(key=key, value=str(r.choice(values))))
        s.flush()
        servers, projects = [x.id for x in s.query(models.DbServer)], [p.id for p in s.query(models.Project)]
        for i in range(1, r.randrange(3, 7)):
            db, bucket, volume = r.random() < 0.7, r.random() < 0.5, r.random() < 0.4
            a = models.App(owner_id=users[0], project_id=maybe(r.choice(projects), 0.8), name=r.choice((f"app {i}", f"-_é{i}/x", "é", "a" * 70)), hostname=f"h{i}", port=80, created_at=START - timedelta(days=9),
                           image=r.choice(("nginx", "ghcr.io/x/y:1.2", "localhost:5000/a", "a.b:5/c/d:e@sha256:" + "0" * 64)), image_digest=maybe("sha256:" + "1" * 64), want_db=db, want_storage=bucket,
                           status=r.choice(("running", "running", "running", "error", "suspended")), run_as_uid=maybe(1234), volume_size_gi=1 if volume else maybe(0, 0.1),
                           volume_phase=r.choice(("Bound", "Bound", "Bound", "Pending")) if volume else None, mem_limit_mi=maybe(r.choice((64, 512)), 0.3), cpu_limit_m=maybe(100, 0.3))
            s.add(a)
            s.flush()
            if db and r.random() < 0.9:
                s.add(models.AppDatabase(app_id=a.id, db_server_id=r.choice(servers), db_name=f"app_{a.id}", db_user=f"user_{a.id}", password_encrypted=enc("p@ss/w:rd")))
            if bucket and r.random() < 0.9:
                s.add(models.AppStorage(app_id=a.id, bucket=f"pp-{a.id}-abc", endpoint="https://atl1.example.com", region=r.choice(("atl1", "")), access_key="k", size_bytes=r.choice((0, 5, 600 * MIB)),
                                        secret_key_encrypted=enc("not-the-password"), over_quota=r.random() < 0.1))
            if r.random() < 0.8:
                s.add(models.AppBackupConfig(app_id=a.id, enabled=r.random() < 0.8, schedule=r.choice(("daily", "daily", "weekly", "off")), admin_disabled=r.random() < 0.05,
                                             max_bytes_override=maybe(r.choice((60 * MIB, 3 * 2 ** 30)), 0.2), next_backup_at=self.now + timedelta(minutes=r.randrange(-60, 60))))
            if r.random() < 0.5:
                s.add(models.NotificationChannel(app_id=a.id, kind="webhook", name="c", url_encrypted="x", url_host="x", enabled=True, events=["backup_failed"]))
        s.commit()
        self.users, self.projects = users, projects

    def finish(self):
        """How the jobs that are there now are doing."""
        r, ends = self.r, {}
        snapshots = ["%064x" % r.getrandbits(256) for _ in range(2)]
        for job, info in self.jobs.items():
            if r.random() < 0.25:
                ends[job] = {"state": "running", "lines": []}
                continue
            if r.random() < 0.05:
                continue
            size = r.choice((5, 40, 90)) * MIB
            result = r.choice([{"snapshot_id": f"{r.getrandbits(32):08x}", "bytes_added": size // 2, "repo_bytes": size, "used_bytes": size}] * 9 + [
                {"snapshot_id": "", "bytes_added": -4, "repo_bytes": 1.7}, {"snapshot_id": None, "used_bytes": True, "bytes_added": None}, {}])
            if info["mode"] in ("export", "package"):
                result = {"bytes": size}
            lines = ["something else", "PICOPAAS_RESULT [1]", "PICOPAAS_RESULT {", "PICOPAAS_RESULT " + json.dumps(result)]
            if self.known and r.random() < 0.4:
                lines.insert(r.randrange(5), "PICOPAAS_FORGOTTEN x " + " ".join(k + s[len(k):] for k, s in zip(r.sample(self.known, min(2, len(self.known))), snapshots)))
            if r.random() < 0.2:
                lines = [] if r.random() < 0.2 else ["PICOPAAS_ERROR " + r.choice((
                    "database dump failed", "retention cleanup failed: repository is already locked", "snapshot not found", "Repository is not configured", "GET https://x.example.com/a?b=c at /work/a/b//c/d: it's the-bucket",
                    "password = abc Token:x", "é" * 300, " ", "Traceback (most recent call last): x\ty"))]
                ends[job] = {"state": "failed", "lines": lines}
            else:
                ends[job] = {"state": "succeeded", "lines": lines}
        return ends

    def step(self, s):
        """What happens next, and what changes in both databases before it."""
        r, sql = self.r, []
        self.now += timedelta(minutes=r.choice((1, 1, 1, 2, 7, 31, 33, 61, 13 * 60, DAY, 26 * 60, 8 * DAY)), seconds=r.randrange(60))
        pick = lambda q: r.choice(rows).id if (rows := s.query(q).all()) else 0  # noqa: E731
        last = s.query(func.max(models.BackupRun.id)).scalar() or 0  # SQLite would use its id again
        apps = [a.id for a in s.query(models.App).filter(models.App.deleted_at.is_(None))]
        app = r.choice(apps) if apps else 0
        if app and r.random() < 0.35:
            sql.append(r.choice((
                f"UPDATE apps SET status = '{r.choice(('running', 'suspended'))}' WHERE id = {app}", f"UPDATE apps SET deleted_at = '{self.now}' WHERE id = {app}",
                f"UPDATE app_backup_config SET schedule = '{r.choice(('daily', 'weekly', 'off'))}' WHERE app_id = {app}", f"UPDATE app_backup_config SET enabled = {r.choice(('TRUE', 'TRUE', 'FALSE'))} WHERE app_id = {app}",
                f"UPDATE app_backup_config SET admin_disabled = {r.choice(('TRUE', 'FALSE', 'FALSE'))} WHERE app_id = {app}", f"UPDATE app_storage SET size_bytes = {r.choice((1, 600 * MIB))} WHERE app_id = {app}",
                f"UPDATE projects SET status = '{r.choice(('active', 'active', 'suspended'))}' WHERE id = {r.choice(self.projects)}", f"UPDATE apps SET volume_phase = 'Bound' WHERE id = {app}",
                f"DELETE FROM app_databases WHERE app_id = {app}", f"UPDATE backup_runs SET set_id = NULL WHERE set_id = {pick(models.BackupSet)}",
                f"DELETE FROM backup_runs WHERE id = {pick(models.BackupRun)} AND id < {last}", f"DELETE FROM backup_runs WHERE `trigger` = 'delete' AND status = 'queued' AND id < {last}",
                f"UPDATE backup_runs SET job_name = NULL WHERE status = 'running' AND id = {pick(models.BackupRun)}")))
        do = r.choice(["tick"] * 9 + ["sweep"] * 2 + ["final", "into", "into", "restore", "restore", "delete", "delete set", "delete set", "export", "export set", "platform", "platform export"])
        made = s.query(models.BackupRun).filter(models.BackupRun.trigger.in_(backups.BACKUP_TRIGGERS)).all()
        good = [m for m in made if m.status == "succeeded" and m.app_id in apps]
        run = r.choice(good) if good and r.random() < 0.9 else r.choice(s.query(models.BackupRun).all() or [None])
        have = {c.app_id for c in s.query(models.AppBackupConfig)}  # Python makes settings for an app that has none, only to refuse then
        if do in ("into", "restore", "delete", "export", "export set", "delete set"):
            if run is None or run.app_id not in apps or run.app_id not in have:
                do = "tick"
            else:
                app = run.app_id if do != "into" or r.random() < 0.4 else app
        if do == "final":
            gone = [a.id for a in s.query(models.App).filter(models.App.deleted_at.is_not(None))]
            app, do = (r.choice(gone), "final") if gone else (0, "tick")
        self.known = [m.snapshot_id for m in made if m.snapshot_id]
        keys = [m.export_key for m in s.query(models.BackupRun).filter(models.BackupRun.trigger == "export") if m.export_key]
        return sql, {"do": do, "now": self.now.isoformat() + "Z", "app": app, "run": run.id if run else 0, "set": run.set_id or 0 if run else 0, "over": r.random() < 0.7, "admin": r.choice(self.users),
                     "platform": pick(models.PlatformBackupRun), "ends": self.finish(), "old": r.sample(keys, r.randrange(min(3, len(keys) + 1))), "uploads": r.choice((0, 0, 2)), "orphans": [r.choice((0, 0, 1)) for _ in range(3)],
                     "repositories": r.sample(range(1, 2000), 14) if r.random() < 0.5 else [app],
                     "broken": [c for c in ("cleanup", "sweep", "orphans", "delete", "exports", "uploads", "repositories", *(f"bk-{n}" for n in range(3000, 0)), *self.jobs) if r.random() < 0.06]}


def answer(s, runner, step):
    """What Python says to a step."""
    now = datetime.fromisoformat(step["now"][:-1])
    get = lambda kind, key: s.get(kind, step[key]) if step[key] else None  # noqa: E731
    app, run, of = get(models.App, "app"), get(models.BackupRun, "run"), get(models.BackupSet, "set")
    if run is None and step["do"] in ("into", "restore", "delete", "export"):
        return None  # the change before this step deleted it, and the routes look first
    try:
        match step["do"]:
            case "tick":
                backups.tick(s, runner, now)
            case "sweep":
                backup_sweeper.sweep(s, runner, now)
            case "final":
                return backups.final_gate(s, app, now)
            case "into":
                return backups.enqueue_restore(s, run, app, step["over"], now).id
            case "restore":
                backups.lock_app(s, app)
                return [x.id for x in backups.enqueue_owner_restore(s, app, run, now)]
            case "delete":
                queued, gone = backups.enqueue_delete(s, app, run, runner, now)
                return [queued.id, [x.id for x in gone]]
            case "delete set" if of:
                queued, gone = backups.enqueue_delete_set(s, app, of, runner, now)
                return [[x.id for x in queued], [x.id for x in gone]]
            case "export":
                x, made = backups.enqueue_export(s, app, run, now)
                return [x.id, made, backups.export_filename(app, run, x.export_key.partition(".")[2]), backups.export_state(x, now)]
            case "export set" if of:
                x, made = backups.enqueue_set_export(s, app, of, now)
                return [x.id, made, backups.export_set_filename(app, of.id), backups.export_state(x, now)]
            case "platform":
                x = platform_backup.enqueue(s, "manual", now)
                return x.id if x else 0
            case "platform export" if step["platform"]:
                x, made = platform_backup.enqueue_export(s, get(models.PlatformBackupRun, "platform"), step["admin"], now)
                return [x.id, made, platform_backup.export_state(x, now)]
    except (backups.RestoreRefused, backups.DeleteRefused, backups.ExportRefused) as e:
        s.rollback()
        return [e.status, str(e), getattr(e, "retry_after", None) or 0]
    finally:
        s.commit()


def rows(engine):
    out, passwords = {}, set()
    with engine.connect() as c:
        for t in TABLES:
            got = []
            for row in c.execute(select(t)).mappings():
                row = dict(row)
                if t.name in ("audit_log", "app_events", "notification_outbox"):
                    row.pop("id")
                for k, v in row.items():
                    if isinstance(v, datetime):
                        row[k] = "now" if abs(v - datetime.utcnow()) < timedelta(minutes=5) else str(v)
                    elif v and (SECRET.search(k) or row.get("key") == platform_backup.PASSWORD_KEY and k == "value") and (plain := crypto.try_decrypt(v)):
                        if k in ("repo_password_enc", "value"):
                            passwords.add(plain)
                            plain = len(plain)
                        row[k] = plain
                if row.get("key") == backup_sweeper.STATE_KEY:
                    last = json.loads(row["value"]) if row["value"].endswith("}") else {}
                    row["value"] = last | {"errors": [e.partition(":")[0] for e in last.get("errors", [])]}
                got.append(json.dumps(row, sort_keys=True, default=str))
            out[t.name] = sorted(got)
    return out, passwords


def plain(calls, passwords):
    text = json.dumps(calls)
    for p in passwords:
        text = text.replace(p, "<password>")
    return json.loads(text)


def difference(want, got):
    for what in want:
        a, b = want[what], got[what]
        if a == b:
            continue
        if isinstance(a, list) and isinstance(b, list):
            what += f" ({len(a)} and {len(b)})"
            a, b = [x for x in a if x not in b] or a, [x for x in b if x not in a] or b
            if a and b and str(a[0]).startswith("{"):
                m, n = json.loads(a[0]), json.loads(b[0])
                a, b = ({k: o.get(k) for k in o if m.get(k) != n.get(k) or k in ("id", "app_id", "action")} for o in (m, n))
        return f"{what}\n  python {str(a)[:1200]}\n  go     {str(b)[:1200]}"
    return None


def main():
    engines = [create_engine(u) for u in (PY_URL, GO_URL)]
    Session = sessionmaker(bind=engines[0], autoflush=False)
    go = subprocess.Popen([BINARY, "-test.run", "^TestParity$", "-test.timeout", "20m"], env={**os.environ, "DATABASE_URL": GO_URL, "PARITY": "1"}, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                          stderr=None if os.environ.get("VERBOSE") else subprocess.DEVNULL, text=True)
    steps, bad, seen, first = 0, 0, {}, int(os.environ.get("SEED", 0))
    for seed in range(first, first + ROUNDS):
        for e in engines:
            with e.begin() as c:
                for t in reversed(TABLES):
                    c.execute(t.delete())
        x = Round(seed)
        with Session() as s:
            x.fill(s)
        with engines[0].connect() as a, engines[1].begin() as b:
            for t in TABLES:
                if data := [dict(row) for row in a.execute(select(t)).mappings()]:
                    b.execute(insert(t), data)
        if engines[1].dialect.name == "postgresql":  # ids were given to one of them, so its counters stand still
            for e in engines:
                with e.begin() as c:
                    for t in TABLES:
                        if "id" in t.c:
                            c.execute(select(func.setval(func.pg_get_serial_sequence(t.name, "id"), select(func.coalesce(func.max(t.c.id), 0) + 1).scalar_subquery())))
        elif engines[1].dialect.name == "mysql":
            for e in engines:
                with e.begin() as c:
                    for t in TABLES:
                        if "id" in t.c:
                            c.execute(DDL("ALTER TABLE %(table)s AUTO_INCREMENT = 1").against(t))  # MySQL makes that the first free id
        platform_settings.invalidate()
        backups._last_export_sweep.clear()
        for number in range(40):
            with Session() as s:
                sql, step = x.step(s)
            for statement in sql:
                for e in engines:
                    with e.begin() as c:
                        c.execute(text(statement if e.dialect.name == "mysql" else statement.replace("`", '"')))
            go.stdin.write(json.dumps(step | {"reset": number == 0}) + "\n")
            go.stdin.flush()
            runner = Runner(step)
            with Session() as s:
                said = answer(s, runner, step)
            reply = go.stdout.readline()
            if not reply.startswith("{"):
                sys.exit(f"seed {seed} step {number} ({step['do']}): Go stopped: {reply}{go.stdout.read()}")
            reply = json.loads(reply)
            steps += 1
            (want, p1), (got, p2) = rows(engines[0]), rows(engines[1])
            whole = [re.sub(r"this app's .* backups", "this app's backups", json.dumps(v)) for v in (said, reply["said"])]  # Python doesn't say which one of several
            want, got = {"answer": whole[0], "calls": plain(runner.calls, p1)} | want, {"answer": whole[1], "calls": plain(reply["calls"] or [], p2)} | got
            swept = [json.loads(v) for v in want["platform_settings"] if backup_sweeper.STATE_KEY in v]
            if swept and len(swept[0]["value"].get("orphan_repos", [])) in (0, 5):  # it was too long, and then Go leaves out other things than Python
                for side in (want, got):
                    side["platform_settings"] = [v for v in side["platform_settings"] if backup_sweeper.STATE_KEY not in v]
            for k in [step["do"] + (f" {said[0]}" if isinstance(said, list) and isinstance(said[1], str) else "")] + [json.loads(m)["action"] for m in want["audit_log"]]:
                seen[k] = seen.get(k, 0) + 1
            if d := difference(want, got):
                print(f"seed {seed} step {number} ({step['do']}, app {step['app']}, run {step['run']}; {sql}): {d}")
                bad += 1
                break
            with engines[0].connect() as a, engines[1].begin() as b:  # each made up its own passwords
                for id, value in a.execute(text("SELECT app_id, repo_password_enc FROM app_backup_config WHERE repo_password_enc IS NOT NULL")).all():
                    b.execute(text("UPDATE app_backup_config SET repo_password_enc = :v WHERE app_id = :i"), {"v": value, "i": id})
            for call in runner.calls:
                if call[0] == "manifests":
                    x.jobs[call[1]["metadata"]["name"]] = {"mode": call[1]["stringData"]["MODE"]}
                elif call[0] == "cleanup":
                    x.jobs.pop(call[2], None)
        if bad >= int(os.environ.get("MAX_BAD", 4)):
            break
    go.stdin.close()
    print(json.dumps(seen))
    missing = {"final", "into", "restore", "delete", "delete set", "export", "export set", "platform", "platform export", "backup.purged", "backup.pruned", "backup.prune_failed", "backup.rolled_off",
               "backup.retained", "backup.deleted", "backup.delete_failed", "backup.restore_succeeded", "backup.restore_failed", "backup.export_succeeded", "backup.export_deleted", "backup.orphan_cleaned",
               "platform_backup.pruned", "platform_backup.export_succeeded"} - set(seen) if ROUNDS >= 60 else set()
    print(f"backups: {steps} steps, {bad} rounds differ" + (f"; never seen: {sorted(missing)}" if missing else ""))
    sys.exit(bad > 0 or len(missing) > 0)


main()
