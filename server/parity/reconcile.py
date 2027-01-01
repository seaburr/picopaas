"""Python's reconciler, limit checks and image watcher against Go's: the same random apps in two databases, the same made-up
cluster, and the same servers for databases, buckets and images, some of which fail. After every step the rows, everything
sent to the cluster and every call to the other servers must be the same. Who gets the last free database isn't compared:
Python takes the apps in any order, Go the oldest first.

    reconcile.py <python db url> <go db url> <go test binary of internal/reconciler> [rounds]

Volumes, volume backups and the rest of the configuration come from the environment of run.sh.
"""
import copy
import json
import logging
import os
import random
import re
import subprocess
import sys
from datetime import datetime, timedelta, timezone
from pathlib import Path
from types import SimpleNamespace

sys.path[:0] = [str(Path(__file__).parents[2]), str(Path(__file__).parents[1] / "tools")]
os.environ["DATABASE_URL"] = sys.argv[1]
PY_URL, GO_URL, BINARY = sys.argv[1:4]
ROUNDS = int(sys.argv[4]) if len(sys.argv) > 4 else 60

import gen_golden  # noqa: E402
from kubernetes.dynamic.exceptions import NotFoundError  # noqa: E402
from sqlalchemy import create_engine, func, insert, select, text  # noqa: E402
from sqlalchemy.orm import sessionmaker  # noqa: E402

from app import crypto, image_check, models, notifications, platform_settings, quota, reconciler  # noqa: E402
from app.db import Base  # noqa: E402
from app.kaisen import logs as kaisen_logs, watchdog  # noqa: E402
from app.providers.base import ImageInfo, MySQLAdminError, NotifyError, ObjectStoreError, RegistryError  # noqa: E402
from app.providers.kube import KubeClientProvider  # noqa: E402
from app.scheduler import _settings  # noqa: E402

logging.disable(logging.CRITICAL)
# these two aren't in Go yet
kaisen_logs.snapshot_preview_logs = watchdog.sweep_session = lambda *a: None
ADDRESSES = ["10.20.0.9", "10.20.0.7", "8.8.8.8", "10.20.0.7"]
reconciler.socket = SimpleNamespace(getaddrinfo=lambda *a: [(0, 0, 0, "", (ip, 443)) for ip in ADDRESSES], AF_INET=0, SOCK_STREAM=0)
API = {"Namespace": "/api/v1/namespaces", "RoleBinding": "/apis/rbac.authorization.k8s.io/v1", "NetworkPolicy": "/apis/networking.k8s.io/v1", "Ingress": "/apis/networking.k8s.io/v1",
       "Deployment": "/apis/apps/v1", "CronJob": "/apis/batch/v1", "Job": "/apis/batch/v1"}
CA = "-----BEGIN CERTIFICATE-----\nbm90IGEg\ncmVhbCBvbmU=\n-----END CERTIFICATE-----\n"
TABLES = [t for t in Base.metadata.sorted_tables if t.name in {
    "users", "projects", "apps", "db_servers", "app_databases", "app_storage", "app_env_vars", "app_events", "app_image_history", "app_jobs", "app_runs",
    "notification_channels", "notification_outbox", "audit_log", "platform_settings"}]


class Refused(Exception):
    status, reason, body = 500, "refused", ""


class Cluster:
    """The Kubernetes API as Python's client sees it. Go talks to the same thing over HTTP (kubetest)."""

    def __init__(self, objects, fail):
        self.objects, self.fail, self.calls = objects, fail, []
        self.resources = SimpleNamespace(get=lambda api_version, kind: Resource(self, kind))

    def ask(self, method, path):
        if method != "GET":
            self.calls.append(f"{method} {path}")
        for m, start in self.fail:
            if m == method and path.startswith(start):
                raise Refused

    def server_side_apply(self, resource, body, name, namespace=None, **_):
        path = resource.path(name, namespace)
        self.ask("PATCH", path)
        old = self.objects.get(path, {})
        self.objects[path] = copy.deepcopy(body) | ({"status": old["status"]} if "status" in old else {})


class Resource:
    def __init__(self, cluster, kind):
        self.cluster, self.kind, self.plural = cluster, kind, {"NetworkPolicy": "networkpolicies", "Ingress": "ingresses"}.get(kind, kind.lower() + "s")

    def path(self, name=None, namespace=None):
        at = API["Namespace"] if self.kind == "Namespace" else f"{API.get(self.kind, '/api/v1')}/namespaces/{namespace}/{self.plural}" if namespace else f"{API.get(self.kind, '/api/v1')}/{self.plural}"
        return f"{at}/{name}" if name else at

    def get(self, name=None, namespace=None, label_selector=None):
        path = self.path(name, namespace)
        self.cluster.ask("GET", path)
        if name:
            if path not in self.cluster.objects:
                raise NotFoundError(SimpleNamespace(status=404, reason="", body="", headers={}))
            return self.cluster.objects[path]
        key, eq, value = (label_selector or "").partition("=")
        out = []
        for p, o in sorted(self.cluster.objects.items()):
            have = o["metadata"].get("labels") or {}
            if p.split("/")[-2] == self.plural and (not namespace or p.startswith(path + "/")) and (not key or key in have and (not eq or have[key] == value)):
                out.append(o)
        return {"items": out}

    def delete(self, name, namespace=None, body=None):
        path = self.path(name, namespace)
        self.cluster.ask("DELETE", path)
        gone = [p for p in self.cluster.objects if p == path or p.startswith(path + "/") or self.kind == "Namespace" and f"/namespaces/{name}/" in p]
        for p in gone:
            del self.cluster.objects[p]
        if not gone:
            raise NotFoundError(SimpleNamespace(status=404, reason="", body="", headers={}))


class Others:
    """The database servers, the object store and the registry: their answers are in the step, and they note each call."""

    def __init__(self, step):
        self.step, self.calls = step, []

    def ask(self, error, call, app, *args):
        self.calls.append([call, app, *args])
        if [call, app] in self.step["broken"]:
            raise error("refused")

    def admin(self, server):
        def call(name, app, *args):
            self.ask(MySQLAdminError, name, app, server.host, crypto.decrypt(server.admin_password_encrypted), *args)

        def create(app):
            call("create", app)
            return {"name": f"app_{app}", "user": f"app_{app}", "password": f"password{app}"}

        def freeze(app, on, password=None, hard=False):
            if not on:
                return call("unfreeze", app)
            call("freeze", app, password or "", hard)
            e = self.step["ended"].get(str(app), {"path": "app-user"})
            return {"listed": e.get("listed", 0), "killed": e.get("killed", 0), "failed": e.get("failed", 0), "list_error": e.get("list_failed", False), "path": e["path"]}

        def size(app):
            call("size", app)
            return self.step["sizes"].get(str(app), 0)

        return SimpleNamespace(create_db_user=create, set_read_only=freeze, db_size_bytes=size, drop=lambda app: call("drop", app),
                               set_user_connection_limit=lambda app, n: call("connections", app, n))

    def store(self):
        def creds(app):
            n = sum(1 for c in self.calls if c[0] in ("bucket", "read-only") and c[1] == app)
            return {"endpoint": "https://atl1.example.com", "region": "atl1", "bucket": f"pp-{app}-x", "access_key": f"key{app}-{self.step['number']}{n}", "secret_key": f"not-the-password{app}-{self.step['number']}{n}"}

        def call(name, app, *args):
            self.ask(ObjectStoreError, name, app, *args)

        def make(app):
            call("bucket", app)
            return creds(app)

        def read_only(app, on):
            call("read-only", app, on)
            return creds(app) if self.step["new_keys"] else None

        def size(app):
            call("bucket size", app)
            return self.step["sizes"].get(str(app), 0)

        return SimpleNamespace(create_bucket_and_key=make, set_read_only=read_only, bucket_size_bytes=size, delete=lambda app: call("delete bucket", app),
                               revoke_other_keys=lambda app, keep, wait=0: call("revoke", app, keep, wait), delete_key=lambda app, key: call("delete key", 0, key))

    def registry(self):
        def look(what, ref):
            self.calls.append([what, 0, ref])
            i = self.step["images"].get(ref)
            if i is None:
                raise RegistryError("refused")
            return i

        return SimpleNamespace(resolve_digest=lambda ref: look("digest", ref)["digest"],
                               inspect=lambda ref: ImageInfo(size_bytes=(i := look("image", ref))["size"], user=i["user"], digest=i["digest"]))


    def notifier(self):
        def post(url, body, headers):
            self.calls.append(["post", 0, url, body.decode(), "X-PicoPaaS-Signature" in headers])
            answer = self.step["answers"].get(url, 200)
            if isinstance(answer, str):
                raise NotifyError({"timeout": "timed out", "unreachable": "destination not allowed or unreachable"}[answer])
            return answer

        return SimpleNamespace(post=post)


def digest(n):
    return "sha256:" + f"{n:064x}"


class Round:
    """Random apps, and what surrounds them."""

    def __init__(self, seed):
        self.r = random.Random(seed)
        self.some = gen_golden.some(self.r)
        self.now = datetime.utcnow().replace(microsecond=0)

    def ago(self, *minutes):
        return self.now - timedelta(minutes=self.r.choice(minutes))

    def fill(self, s):
        r, maybe, enc = self.r, self.some.maybe, crypto.encrypt
        user = models.User(email="o@example.com", password_hash="x")
        s.add(user)
        for i in range(r.randrange(1, 4)):
            pg = r.random() < 0.4
            s.add(models.DbServer(name=f"s{i}", host=f"db{i}.example.com", port=r.choice((3306, 5432, 25060)), admin_user="root", admin_password_encrypted=enc(f"admin{i}"),
                                  max_databases=r.choice((0, 30, 30)) * (i + 1),  # so that one always has the most room, whatever app comes first
                                  status=r.choice(("active", "active", "draining")), engine="pg" if pg else "mysql", ca_cert=maybe(CA), flavor="do-managed"))
        for key, value in (("default_mem_limit_mi", "256"), ("default_db_quota_mb", "20")):
            if r.random() < 0.3:
                s.add(models.PlatformSetting(key=key, value=value))
        s.flush()
        servers = [x.id for x in s.query(models.DbServer)]
        self.ids, self.channels = [], []
        for i in range(1, r.randrange(4, 11)):
            status = r.choice(("pending", "pending", "deploying", "deploying", "running", "running", "running", "error", "error", "suspended", "sleeping"))
            image = r.choice((f"example/app{i}:v{i}", f"example/app{i}", f"ghcr.example.com:5000/x/app{i}:latest", f"example/app{i}@{digest(i)}"))
            pinned = image.partition("@")[2]
            now_on = pinned or maybe(digest(r.randrange(4)), 0.8)
            wants = [r.random() < 0.6, r.random() < 0.6]
            volume = r.choice((None, None, None, 1, 2))
            a = models.App(
                owner_id=user.id, name=f"app {i}", hostname=f"h{i}", image=image, image_digest=now_on, port=r.choice((8080, 3000)), run_as_uid=maybe(10001), auto_update=r.random() < 0.8,
                want_db=wants[0], db_engine=r.choice(("mysql", "mysql", "pg")), want_storage=wants[1], allow_sensitive_paths=r.random() < 0.2, health_check_enabled=r.random() < 0.4,
                health_check_path="/up", health_check_timeout_seconds=maybe(20), status=status, sleeping=status == "sleeping" or status == "pending" and r.random() < 0.2,
                status_detail={"suspended": r.choice((None, "scaled to zero")), "deploying": r.choice((None, "New image failed to start; rolled back to the previous version.")), "error": "it failed"}.get(status),
                status_reason=r.choice(("crash_loop", "timeout", "unknown", "db_failed", "quota")) if status == "error" else None,
                deploying_since=r.choice((None, self.ago(3), self.ago(11))) if status == "deploying" else None, restart_nonce=maybe("abc"), rendered_hash=maybe("0" * 64),
                error_count=r.choice((1, 2, 3, 9)) if status == "error" else 0, last_attempt_at=r.choice((None, self.ago(3, 7, 30, 90))) if status == "error" else None,
                error_retryable=r.random() < 0.8 if status == "error" else True, custom_domain=(dom := maybe(f"www{i}.example.com")), custom_domain_status=r.choice(("active", "pending")) if dom else None,
                platform_subdomain=maybe(f"nice{i}", 0.2), cpu_limit_m=maybe(500, 0.2), mem_limit_mi=maybe(512, 0.2), db_max_connections=maybe(7, 0.3), db_quota_mb=maybe(r.choice((1, 30)), 0.3),
                storage_quota_mb=maybe(200, 0.2), owner_mem_limit_mi=maybe(128, 0.2), owner_storage_quota_mb=maybe(40, 0.2), replicas=r.choice((1, 1, 1, 2, 3)), volume_size_gi=volume,
                volume_mount_path=maybe("/files") if volume else None, volume_phase=maybe(r.choice(("Bound", "Pending"))) if volume else None, rejected_digest=maybe(digest(r.randrange(4)), 0.3),
                image_update_error=maybe("an old problem", 0.2), image_update_error_dismissed=r.random() < 0.3, created_at=self.ago(9999), deleted_at=self.ago(5) if r.random() < 0.15 else None)
            s.add(a)
            s.flush()
            self.ids.append(a.id)
            refs = ["plain", "", " padded ", "${{ app.url }}", "  ${{app.host}}\n", "at ${{ app.host }}/x ${{ app.url }}"]
            if wants[0]:
                refs += ["${{ db.url }}", "${{ db.ca_cert_body }}|${{ db.ca_file }}|${{ db.tls }}", "h=${{ db.host }}:${{ db.port }} ${{ db.name }} ${{ db.user }} ${{ db.password }}", "${{ db.ca_cert }}"]
            if wants[1]:
                refs += ["${{ storage.endpoint }}", "${{ storage.region }} ${{ storage.bucket }} ${{ storage.access_key }} ${{ storage.secret_key }}"]
            if r.random() < 0.1:
                refs += ["${{ db.nothing }}"]
            for n, v in enumerate(r.sample(refs, r.randrange(min(5, len(refs))))):
                s.add(models.AppEnvVar(app_id=a.id, key=f"V{n}", value_encrypted="unreadable" if r.random() < 0.02 else enc(v), is_secret=False))
            if r.random() < (0.7 if wants[0] else 0.1):
                s.add(models.AppDatabase(app_id=a.id, db_server_id=r.choice(servers), db_name=f"app_{a.id}", db_user=f"app_{a.id}", password_encrypted=enc("p@ss/w:rd"), over_quota=r.random() < 0.3,
                                         db_conn_limit_applied=maybe(r.choice((5, 7, 10)))))
            if r.random() < (0.7 if wants[1] else 0.1):
                s.add(models.AppStorage(app_id=a.id, bucket=f"pp-{a.id}-abc", endpoint=r.choice(("https://atl1.example.com", "atl1.example.com", "http://store:3900")), region="atl1", access_key="old",
                                        secret_key_encrypted=enc("not-the-password"), over_quota=r.random() < 0.3))
            for n in range(r.choice((0, 0, 1, 2, 5))):
                s.add(models.AppImageHistory(app_id=a.id, digest=digest(r.choice((n, 9 - n))), image_ref=image.split("@")[0], run_as_uid=maybe(10001), created_at=self.ago(100 + 10 * n)))
            for n in range(r.choice((0, 0, 0, 3, 20))):
                s.add(models.AppEvent(app_id=a.id, at=datetime(2025, 12, 1) + timedelta(hours=7 * n), kind="crashed", message="m", dedupe_key=f"old{n}"))
            for n in range(r.choice((0, 0, 1, 2, 3))):
                s.add(models.AppJob(app_id=a.id, name=f"j{n}", schedule=r.choice(("@daily", "0 5 * * *", "59 23 1 * *", "0 0 * * 1", "15 3 * * *", "*/7 * * * *")), command=r.choice((["x"], ["sh", "-c", "echo 'é' $A"])),
                                    enabled=r.random() < 0.7, pending_delete=r.random() < 0.2, applied_hash=maybe("0" * 64, 0.3)))
            for n in range(r.choice((0, 0, 1, 2))):
                over = r.random() < 0.3
                s.add(models.AppRun(app_id=a.id, command=["x"], active_slot=None if n or over else maybe(1, 0.8), deadline_seconds=r.choice((60, 600, 3600)), created_at=self.ago(0, 1, 3, 30, 90),
                                    exit_code=maybe(1) if over else None, result_reason=r.choice((None, "exit code 1", "OOMKilled")) if over else None, stop_reason=maybe("stopped: app sleeping") if over else None))
            for n in range(r.randrange(3)):
                kind = r.choice(("slack", "discord", "webhook", "webhook"))
                host = {"slack": "hooks.slack.com", "discord": "discord.com", "webhook": r.choice(("a.example.net", "b.example.net", "inside.example.net", "nowhere.example.net"))}[kind]
                url = f"https://{host}{'/services' if kind == 'slack' else '/api/webhooks' if kind == 'discord' else ''}/{a.id}/{n}"
                self.channels.append(url)
                s.add(c := models.NotificationChannel(app_id=a.id, kind=kind, name=f"c{n}", url_encrypted="unreadable" if r.random() < 0.05 else enc(url), url_host=host, enabled=r.random() < 0.8,
                                                      secret_encrypted=enc("whsec") if kind == "webhook" else None, last_status=maybe("retrying"), last_error=maybe("HTTP 500"),
                                                      events=r.sample(["deploy_succeeded", "deploy_failed", "rollback", "crash", "oom", "quota_exceeded"], 4)))
                s.flush()
                for m in range(r.choice((0, 0, 1, 3))):
                    s.add(models.NotificationOutbox(channel_id=c.id, app_id=a.id, event=r.choice(("crash", "oom", "test")), message=f"It's <{m}> & é", status=r.choice(("pending", "pending", "pending", "sent", "failed")),
                                                    attempts=r.randrange(4), next_attempt_at=self.now + timedelta(minutes=r.choice((-30, -1, 45))), created_at=self.ago(5, 60 * 24 * 6, 60 * 24 * 8), last_error=maybe("HTTP 500")))
        s.commit()

    def cluster(self):
        """New pods and deployments for some of the apps, as if time had passed."""
        r, out = self.r, {}
        for a in self.ids:
            ns = f"app-{a}"
            if r.random() < 0.2:
                continue
            out[f"/api/v1/namespaces/{ns}"] = {"metadata": {"name": ns, "labels": {"picopaas.io/app-id": str(a)}}}
            well = r.random() < 0.5
            for n in range(r.randrange(1 if well else 0, 4)):
                p = self.some.pod(ns, f"p{n}", f"{a}-{n}-{r.randrange(3)}")
                if well:
                    p["metadata"].pop("deletionTimestamp", None)
                    p["status"] = {"phase": "Running", "containerStatuses": [{"name": "app", "ready": True, "restartCount": 0, "state": {"running": {}}}]}
                out[f"/api/v1/namespaces/{ns}/pods/p{n}"] = p
            if well or r.random() < 0.7:
                d = self.some.deployment(ns)
                if well:
                    n = d["spec"].get("replicas", 1)
                    d["status"] = {"observedGeneration": 2, "replicas": n, "updatedReplicas": n, "readyReplicas": n, "availableReplicas": n}
                out[f"/apis/apps/v1/namespaces/{ns}/deployments/{ns}"] = d
            if r.random() < 0.5:
                out[f"/api/v1/namespaces/{ns}/persistentvolumeclaims/{ns}-data"] = {"metadata": {"name": f"{ns}-data"}, "status": {"phase": r.choice(("Bound", "Pending"))}}
            for n in range(r.choice((0, 0, 1, 3))):  # firings, and the runs of the database
                kind, ref = r.choice((("cron", r.randrange(1, 20)), ("run", r.randrange(1, 12))))
                name = f"pp-cron-{ref}-{n}" if kind == "cron" else f"pp-run-{ref}"
                o = self.some.job(name)
                o["metadata"] |= {"namespace": ns, "labels": {"picopaas.io/job": kind, "picopaas.io/job-id": str(ref)}}
                out[f"/apis/batch/v1/namespaces/{ns}/jobs/{name}"] = o
            if r.random() < 0.3:
                name = f"pp-cron-{r.randrange(1, 20)}"
                out[f"/apis/batch/v1/namespaces/{ns}/cronjobs/{name}"] = {"apiVersion": "batch/v1", "kind": "CronJob", "metadata": {"name": name, "namespace": ns, "labels": {"picopaas.io/job": "cron", "picopaas.io/job-id": name[8:]}}, "spec": {}}
            for path, name in (("/apis/networking.k8s.io/v1", f"ingresses/{ns}"), ("/apis/networking.k8s.io/v1", f"ingresses/{ns}-custom"), ("/apis/networking.k8s.io/v1", "networkpolicies/allow-same-namespace"),
                               ("/api/v1", f"secrets/{ns}-dbca")):
                if r.random() < 0.5:
                    out[f"{path}/namespaces/{ns}/{name}"] = {"metadata": {"name": name.split("/")[1], "namespace": ns}}
        return out

    def step(self, kind, images):
        r = self.r
        fail = [[m, p.format(r.choice(self.ids))] for m, p, odds in (
            ("PATCH", "/apis/apps/v1/namespaces/app-{}/", 0.15), ("GET", "/api/v1/namespaces/app-{}/pods", 0.1), ("GET", "/apis/apps/v1/namespaces/app-{}/", 0.1),
            ("DELETE", "/api/v1/namespaces/app-{}", 0.2), ("DELETE", "/apis/networking.k8s.io/v1/namespaces/app-{}/", 0.1), ("GET", "/api/v1/namespaces/app-{}/persistentvolumeclaims", 0.1),
            ("GET", "/apis/batch/v1/namespaces/app-{}/cronjobs", 0.1), ("GET", "/apis/batch/v1/namespaces/app-{}/jobs", 0.1), ("PATCH", "/apis/batch/v1/namespaces/app-{}/", 0.1),
            ("DELETE", "/apis/batch/v1/namespaces/app-{}/", 0.1), ("GET", "/api/v1/namespaces?", 0.0), ("GET", "/api/v1/pods", 0.1)) if r.random() < odds]
        return {"do": kind, "fail": fail, "addresses": ADDRESSES, "new_keys": r.random() < 0.6, "images": images,
                "names": {"a.example.net": ["8.8.8.8"], "b.example.net": ["8.8.4.4", "2001:4860:4860::8888"], "inside.example.net": ["8.8.8.8", "10.0.0.1"]},
                "answers": {c: r.choice((200, 204, 302, 404, 408, 429, 500, "timeout", "unreachable")) for c in self.channels},
                "broken": [[c, r.choice(self.ids)] for c in ("create", "size", "freeze", "unfreeze", "drop", "connections", "bucket", "read-only", "bucket size", "delete bucket", "revoke") if r.random() < 0.15],
                "sizes": {str(a): r.choice((0, 5, 35, 45, 90, 150, 250)) * 1024 * 1024 + r.randrange(3) for a in self.ids},
                "ended": {str(a): r.choice(({"path": "app-user"}, {"path": "admin"}, {"path": "admin", "listed": 1, "killed": 1}, {"path": "pg", "listed": 2, "killed": 1, "failed": 1},
                                            {"path": "pg", "list_failed": True}, {"path": "pg"})) for a in self.ids}}


SECRET = re.compile("_encrypted$")


def when(v):
    ahead = round((v - datetime.utcnow()).total_seconds() / 60)
    # a date years ahead is one the test made, and how many minutes that is can change between two looks at the clock
    return "now" if abs(ahead) < 1 else f"in {ahead} minutes" if 0 < ahead < 500_000 else str(v)


def rows(engine, now):
    """Every table without what can't be equal: ids of new rows, ciphertext, random values, and the exact time of now."""
    out = {}
    with engine.connect() as c:
        for t in TABLES:
            got = []
            for row in c.execute(select(t)).mappings():
                row = dict(row)
                if t.name not in ("apps", "users", "db_servers"):
                    row.pop("id", None)
                for k, v in row.items():
                    if SECRET.search(k) and v and v != "unreadable":
                        row[k] = crypto.decrypt(v)
                    elif isinstance(v, datetime):
                        row[k] = when(v)
                    elif k == "dedupe_key" and v.startswith("rollback:") or k == "detail" and t.name == "audit_log":
                        row[k] = re.sub(r":20\d\d-.*", "", v)
                    elif k == "restart_nonce" and v and v != "abc":
                        row[k] = f"{len(v)} characters"
                got.append(json.dumps(row, sort_keys=True, default=str))
            if t.name == "app_events":  # Go never keeps more than 20 for an app, Python drops them at the next restart
                by_app = {}
                for g in sorted(map(json.loads, got), key=lambda e: datetime.max.isoformat() if e["at"] == "now" else e["at"], reverse=True):
                    by_app.setdefault(g["app_id"], []).append(json.dumps(g))
                got = [g for gs in by_app.values() for g in gs[:20]]
            out[t.name] = sorted(got)
    return out


def ordered(calls):
    """Calls by app: the two servers may take the apps in another order."""
    out = {}
    for c in calls:
        key = (re.search(r"/namespaces/(app-\d+)", c) or [None, ""])[1] if isinstance(c, str) else str(c[1])
        out.setdefault(key, []).append(re.sub(r"20\d\d-\d\d-\d\d[T ][0-9:.]+(Z|\+00:00)?", "now", json.dumps(c)) if c[0] == "post" else c)
    return {k: sorted(v) if k == "0" else v for k, v in out.items()}


def plain(o):
    return json.loads(json.dumps(o))


def masked(objects):
    return {p: re.sub(r'"[0-9a-f]{16}"', '"nonce"', json.dumps(o, sort_keys=True)) for p, o in objects.items()}


def difference(want, got):
    for what in want:
        a, b = want[what], got[what]
        if a == b:
            continue
        for k in sorted(set(a) | set(b)):
            if a.get(k) != b.get(k):
                x, y = a.get(k), b.get(k)
                if isinstance(x, list) and isinstance(y, list):
                    at = next((i for i, (m, n) in enumerate(zip(x, y)) if m != n), min(len(x), len(y)))
                    where = f"{len(x)} and {len(y)} in all, the first difference is number {at}", x[at:at + 3], y[at:at + 3]
                    x, y = [i for i in x if i not in y], [i for i in y if i not in x]
                    if not x and not y:  # the same ones in another order, or one of them twice
                        k, x, y = f"{k} ({where[0]})", *where[1:]
                    if x and len(x) == len(y) and str(x[0]).startswith("{"):  # only what differs in the first row
                        m, n = json.loads(x[0]), json.loads(y[0])
                        x, y = ({"app": o.get("app_id", o.get("id"))} | {c: o[c] for c in o if m.get(c) != n.get(c)} for o in (m, n))
                return f"{what} {k}:\n  python {str(x)[:1500]}\n  go     {str(y)[:1500]}"
    return None


def main():
    engines = [create_engine(u) for u in (PY_URL, GO_URL)]
    Session = sessionmaker(bind=engines[0], autoflush=False)
    go = subprocess.Popen([BINARY, "-test.run", "^TestParity$", "-test.timeout", "20m"], env={**os.environ, "DATABASE_URL": GO_URL, "PARITY": "1"}, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                          stderr=None if os.environ.get("VERBOSE") else subprocess.DEVNULL, text=True)
    steps, seen, bad = 0, {}, 0
    for seed in range(int(os.environ.get("SEED", 0)), int(os.environ.get("SEED", 0)) + ROUNDS):
        for e in engines:
            with e.begin() as c:
                for t in reversed(TABLES):
                    c.execute(t.delete())
        n = Round(seed)
        with Session() as s:
            n.fill(s)
        with engines[0].connect() as a, engines[1].begin() as b:
            for t in TABLES:
                if data := [dict(x) for x in a.execute(select(t)).mappings()]:
                    b.execute(insert(t), data)
            if engines[1].dialect.name == "postgresql":  # ids were given, so the counters stand still
                for t in TABLES:
                    if "id" in t.c:
                        b.execute(select(func.setval(func.pg_get_serial_sequence(t.name, "id"), select(func.coalesce(func.max(t.c.id), 0) + 1).scalar_subquery())))
        platform_settings.invalidate() if hasattr(platform_settings, "invalidate") else None
        reconciler._storage_ip_cache.clear()
        images = {}
        with Session() as s:
            for a in s.query(models.App):
                if n.r.random() < 0.85:
                    images[a.image] = {"digest": digest(n.r.randrange(4)), "user": n.r.choice(("10001", "10001", "app", "root")), "size": n.r.choice((10, 100, 600)) * 1024 * 1024 + 1}
        objects = n.cluster()
        for number, kind in enumerate(("pass", "pass", "notices", "databases", "buckets", "images", "pass", "pass", "buckets", "notices")):
            step = n.step(kind, images) | {"number": number}
            if kind == "notices":  # one that was queued a moment ago is due for both: MySQL rounds times, to a second that may still have to come
                now = datetime.now(timezone.utc).replace(tzinfo=None)
                for e in engines:
                    with e.begin() as c:
                        t = models.NotificationOutbox.__table__
                        c.execute(t.update().where(t.c.next_attempt_at.between(now - timedelta(seconds=5), now + timedelta(seconds=5))).values(next_attempt_at=now - timedelta(minutes=1)))
            go.stdin.write(json.dumps({**step, "objects": objects}) + "\n")
            go.stdin.flush()
            cluster, others = Cluster(plain(objects), step["fail"]), Others(step)
            with Session() as s:
                s.rollback = s.commit  # else Python forgets a connection limit that it set, and only sets it again
                if kind == "pass":
                    reconciler.reconcile_all(s, kube=KubeClientProvider(cluster, None), mysql_admin_factory=others.admin, object_store=others.store(), settings=_settings())
                    s.commit()
                elif kind == "notices":
                    notifications.deliver_due(s, others.notifier(), resolve=lambda host: step["names"].get(host, []))
                    notifications.purge_old(s)
                elif kind == "images":
                    image_check.watch_all(s, others.registry())
                else:
                    quota.poll_quotas(s, mysql_admin_factory=others.admin, object_store=others.store(), databases=kind == "databases", storage=kind == "buckets")
            answer = go.stdout.readline()
            if not answer.startswith("{"):
                sys.exit(f"round {seed}, step {number} ({kind}): Go stopped: {answer}{go.stdout.read()}")
            answer = json.loads(answer)
            steps += 1
            want = {"rows": rows(engines[0], n.now), "cluster calls": ordered(cluster.calls), "calls": ordered(plain(others.calls)), "objects": masked(cluster.objects)}
            got = {"rows": rows(engines[1], n.now), "cluster calls": ordered(answer["cluster"] or []), "calls": ordered(answer["calls"] or []), "objects": masked(answer["objects"])}
            for row in want["rows"]["apps"]:
                k = (json.loads(row)["status"], json.loads(row)["status_reason"])
                seen[k] = seen.get(k, 0) + 1
            if d := difference(want, got):
                print(f"round {seed}, step {number} ({kind}): {d}")
                bad += 1
                break
            with engines[0].connect() as a, engines[1].begin() as b:  # the same restarts have different random values
                for id, value in a.execute(text("SELECT id, restart_nonce FROM apps WHERE restart_nonce IS NOT NULL")).all():
                    b.execute(text("UPDATE apps SET restart_nonce = :n WHERE id = :i"), {"n": value, "i": id})
            objects = cluster.objects
            if n.r.random() < 0.7:  # the cluster moves on
                fresh = n.cluster()
                objects = {p: o for p, o in objects.items() if n.r.random() < 0.95} | {p: o for p, o in fresh.items() if n.r.random() < 0.6}
        if bad >= int(os.environ.get("MAX_BAD", 5)):
            break
    go.stdin.close()
    print(f"{steps} steps of {seed + 1} rounds, {bad} rounds differ; states seen: " + ", ".join(f"{a}{'/' + b if b else ''} {c}" for (a, b), c in sorted(seen.items(), key=str)))
    sys.exit(bad > 0)


main()
