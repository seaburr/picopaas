"""Python's security alerts against Go's: the same random audit log, throttles, spending, measurements and network flows in two
databases. After every run of the rules the alerts must be the same.

    alerts.py <python db url> <go db url> <go test binary of internal/alerts> [rounds]
"""
import json
import logging
import os
import random
import subprocess
import sys
from datetime import datetime, timedelta
from pathlib import Path

sys.path[:0] = [str(Path(__file__).parents[2])]
os.environ.update(DATABASE_URL=sys.argv[1], ABUSE_FLOWS_ENABLED="1")
PY_URL, GO_URL, BINARY = sys.argv[1:4]
ROUNDS = int(sys.argv[4]) if len(sys.argv) > 4 else 40

from sqlalchemy import create_engine, insert, select  # noqa: E402
from sqlalchemy.orm import sessionmaker  # noqa: E402

from app import abuse_flows, models, security_alerts  # noqa: E402
from app.kaisen.models import KaisenEvent  # noqa: E402
from app.providers.base import FlowRecord  # noqa: E402

logging.disable(logging.CRITICAL)
START = datetime(2026, 12, 20, 12, 34, 56)
IMAGES = ["nginx:1", "ghcr.io/a/tor", "tor.example.com/app:2", "x/monitor-tor:1", "a/tor_exit-node", "teddysun/xray", "localhost/gost", "a.b/wg-easy@sha256:00", "vector"]
GIB = 2 ** 30


class Round:
    def __init__(self, seed):
        self.r = random.Random(seed)
        self.now, self.rows, self.measured = START, [], set()

    def add(self, table, **row):
        self.rows.append((table, row))

    def at(self, minutes):
        return self.now - timedelta(seconds=self.r.randrange(0, int(minutes * 60) + 1))

    def often(self, n, minutes, **row):
        """About n lines in the audit log, all within some minutes of the last three hours."""
        end = self.r.choice([0, 0, 30, 100, 119, 170])
        for _ in range(max(0, n + self.r.choice([-1, 0, 0, 5]))):
            self.add(models.AuditLog, at=self.at(minutes) - timedelta(minutes=end), **row)

    def again(self, what, app, seconds):
        """Whether the app has a measurement of that time already: Python doesn't say which of two comes first."""
        key = (what, app, self.now - timedelta(seconds=seconds))
        known = key in self.measured
        self.measured.add(key)
        return known

    def start(self):
        for i in range(1, 7):
            self.add(models.User, id=i, email=f"u{i}@example.com", password_hash="x", role="user", status="active")
        for i in (1, 2):
            self.add(models.Project, id=i, name=f"p{i}", slug=f"p{i}", created_by=i)
            self.add(models.ProjectMember, project_id=i, user_id=i, role="owner")
            self.add(models.ProjectMember, project_id=i, user_id=i + 2, role="developer")
        for i in range(1, 6):
            self.add(models.App, id=i, name=f"a{i}", owner_id=1, project_id=1, hostname=f"a{i}", port=80, image=self.r.choice(IMAGES), created_at=self.at(9000),
                     cpu_limit_m=self.r.choice([None, 100, 400]), owner_cpu_limit_m=self.r.choice([None, None, 60]),
                     deleted_at=self.now if self.r.random() < 0.2 else None)
        if self.r.random() < 0.2:
            for i in range(self.r.choice([499, 520])):
                acked = self.r.random() < 0.3
                self.add(models.SecurityAlert, kind="old", severity=self.r.choice(["high", "medium", "low"]), message="m", evidence={}, first_seen=START, dedupe_key=f"old{i}",
                         last_seen=START - timedelta(minutes=i + 1), count=1, acknowledged_at=START - timedelta(days=self.r.choice([1, 29, 31])) if acked else None)

    def happen(self):
        r = self.r
        who = [dict(actor_id=1), dict(actor_id=2, actor_email="u2@example.com"), dict(actor_email="manage-cli"), dict(actor_email="root-management-key"), dict(actor_email="else")]
        for _ in range(r.randrange(6)):
            n = r.choice([
                lambda: self.often(10, r.choice([5, 12]), action=r.choice(["user.approve", "settings.update", "dbserver.create"]), **r.choice(who)),
                lambda: self.often(r.choice([1, 3]), 60, action=r.choice(["user.promote", "user.reset_password"]), target_id=r.choice([None, "3", "4"]), **r.choice(who)),
                lambda: self.often(r.choice([1, 5]), 15, action="root.auth_failed"),
                lambda: self.often(20, 60, action=r.choice(["user.approve", "user.delete", "user.reject"]), actor_id=5),
                lambda: self.often(50, 15, action="login.failed", actor_email=r.choice(["a@example.com", "A@example.com", None])),
                lambda: [self.often(10, 14, action="login.failed", actor_email=f"l{i}@example.com") for i in range(r.choice([4, 5, 6]))],
                self.keys, self.throttled, self.spend, self.measure, self.traffic])
            n()

    def keys(self):
        for user in self.r.sample([1, 2, 3], 2):
            made = self.at(100)
            self.add(models.AuditLog, at=made, action="apikey.create", actor_id=user, target_id=f"{self.now:%d%H%M}{len(self.rows)}")
            for _ in range(self.r.choice([0, 29, 30, 31])):
                self.add(models.AuditLog, at=made + timedelta(seconds=self.r.randrange(0, 1900)), action="app.update", actor_id=user)
            if self.r.random() < 0.3:
                self.add(models.AuditLog, at=made + timedelta(seconds=self.r.randrange(-60, 1900)), action="api_key.rate_limited", target_id=str(user))

    def throttled(self):
        for _ in range(3):
            t = self.at(150)
            self.add(models.AuthThrottle, key=f"{self.r.choice(['invalid-api-key:global:', 'invalid-api-key:x:'])}{self.now:%d%H%M}{len(self.rows)}", window_start=t, count=self.r.choice([99, 100, 250]))

    def spend(self):
        project = self.r.choice([1, 2])
        for days in (0, 0, self.r.randrange(1, 16)):
            base = self.now - timedelta(days=days, minutes=self.r.randrange(200))
            for _ in range(self.r.choice([3, 50])):
                self.add(KaisenEvent, project_id=project, user_id=self.r.choice([None, 1, 2, 3, 4]), model="m", at=base + timedelta(seconds=self.r.randrange(1500)), usd=self.r.choice([0.1, 0.1, 0.07, 0.013, 1.5]))

    def measure(self):
        app, limit = self.r.randrange(1, 6), self.r.choice([60, 100, 400, 1000])
        for i in range(self.r.choice([150, 161, 163, 181])):
            cpu = limit if self.r.random() < self.r.choice([0.9, 0.97, 1]) else 3
            pods = self.r.choice([1, 2])
            if self.again("use", app, 60 * i):
                continue
            self.add(models.AppMetricSample, app_id=app, ts=self.now - timedelta(seconds=60 * i), cpu_m=cpu * pods, mem_mi=5, pods=pods,
                     per_pod=self.r.choice([json.dumps({"a": [cpu, 1], "b": [1, 1]}), json.dumps({"a": [cpu, 1]}), "", None, "{}", "[", '{"a": []}', '{"a": [null, 2]}']))

    def traffic(self):
        app, rx, tx, step, share = self.r.randrange(1, 6), 5, 5, self.r.choice([0, GIB // 40, GIB // 5]), self.r.choice([1, 4, 5])
        for i in range(self.r.choice([1, 40, 90]), 0, -1):
            if self.r.random() < 0.05:
                rx = tx = 0
            rx, tx = rx + step // share, tx + step
            if self.again("traffic", app, 300 * i):
                continue
            self.add(models.AppTrafficSample, app_id=app, ts=self.now - timedelta(minutes=5 * i), rx_bytes=rx, tx_bytes=tx)

    def flows(self):
        r, out = self.r, []
        for app in r.sample(range(1, 6), r.randrange(4)):
            n, hosts, ports = r.choice([(210, 210, [443]), (450, 900, [22, 443]), (300, 9, range(1, 400)), (300, 5, range(200)), (120, 90, [22, 3306]), (260, 3, [25, 6667])])
            drop = r.random() < 0.4
            out += [(app, f"203.0.113.{r.randrange(hosts)}", r.choice(ports), drop, self.now - timedelta(seconds=r.randrange(700))) for _ in range(n)]
        out.sort(key=lambda f: f[4])
        return out


def alerts(engine):
    with engine.connect() as c:
        t = models.SecurityAlert.__table__
        return [{**r, "acknowledged_at": r["acknowledged_at"] is not None} for r in c.execute(select(t).order_by(t.c.id)).mappings()]


def main():
    engines = [create_engine(u) for u in (PY_URL, GO_URL)]
    session = sessionmaker(bind=engines[0], autoflush=False, expire_on_commit=False)()
    go = subprocess.Popen([BINARY, "-test.run", "^TestParity$"], stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True, env={**os.environ, "DATABASE_URL": GO_URL, "PARITY": "1"})
    first, bad, seen = int(os.environ.get("SEED", 0)), 0, {}
    tables = [m.__table__ for m in (models.User, models.Project, models.ProjectMember, models.App, models.AuditLog, models.AuthThrottle, KaisenEvent, models.AppMetricSample,
                                    models.AppTrafficSample, models.SecurityAlert)]
    for seed in range(first, first + ROUNDS):
        for e in engines:
            with e.begin() as c:
                for t in reversed(tables):
                    c.execute(t.delete())
        x = Round(seed)
        x.start()
        flows = abuse_flows.FlowAggregator()
        for step in range(4):
            x.happen()
            for t in tables:
                rows = {}
                for model, row in x.rows:  # rows with the same columns go in together
                    if model.__table__ is t:
                        rows.setdefault(tuple(sorted(row)), []).append(row)
                for same in rows.values():
                    for e in engines:
                        with e.begin() as c:
                            c.execute(insert(t), same)
            x.rows = []
            new, ack = x.flows(), []
            for app, host, port, dropped, at in new:
                flows.add(FlowRecord(f"app-{app}", host, port, "dropped" if dropped else "forwarded", at, not dropped))
            session.expire_all()
            security_alerts.run(session, x.now)
            flows._ns = dict(sorted(flows._ns.items()))  # Go's order; Python's is the one in which the apps appeared
            abuse_flows.run(session, x.now, flows, True)
            for a in session.scalars(select(models.SecurityAlert).where(models.SecurityAlert.acknowledged_at.is_(None)).order_by(models.SecurityAlert.id)).all():
                if x.r.random() < 0.3:
                    ack.append(a.id)
                    security_alerts.acknowledge(session, a, SimpleAdmin)
            go.stdin.write(json.dumps({"reset": step == 0, "now": x.now.isoformat() + "Z", "ack": ack,
                                       "flows": [{"App": a, "Host": h, "Port": p, "Dropped": d, "At": t.isoformat() + "Z"} for a, h, p, d, t in new]}) + "\n")
            go.stdin.flush()
            if go.stdout.readline().strip() != "ok":
                sys.exit("the Go side stopped")
            want, got = (alerts(e) for e in engines)
            for a in want:
                seen[a["kind"]] = seen.get(a["kind"], 0) + 1
            if want != got or [json.dumps(a["evidence"]) for a in want] != [json.dumps(a["evidence"]) for a in got]:
                bad += 1
                print(f"seed {seed} step {step}: {len(want)} and {len(got)} alerts")
                for w, g in [(w, g) for w, g in zip(want, got) if w != g][:4] or [(want[len(got):][:2], got[len(want):][:2])]:
                    print("  py", w, "\n  go", g)
                break
            x.now += timedelta(minutes=x.r.choice([1, 5, 40, 200]))
    go.stdin.close()
    print(json.dumps(seen))
    missing = {"admin_burst", "privilege_outside_web", "root_auth_failed", "new_key_burst", "login_pressure", "login_lockouts", "invalid_api_keys", "kaisen_spend_spike", "kaisen_hour_spend",
               "kaisen_member_spend", "mass_account_changes", "image_denylist", "cpu_pinned", "proxy_traffic", "high_throughput", "outbound_host_scan", "outbound_port_scan", "outbound_brute_force",
               "outbound_blocked_ports"} - set(seen) if ROUNDS >= 40 else set()
    print(f"alerts: {ROUNDS} rounds, {bad} differ" + (f"; never seen: {sorted(missing)}" if missing else ""))
    sys.exit(1 if bad or missing else 0)


class SimpleAdmin:
    id = 6


if __name__ == "__main__":
    main()
