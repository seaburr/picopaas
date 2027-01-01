"""In-memory fake providers for tests. Never used outside tests/dev."""
from __future__ import annotations

import secrets
from typing import Any, Optional

from app.providers.backup import BackupJobSpec, BackupRunner, BackupRunnerError, JobStatus
from app.providers.base import (
    FlowRecord,
    FlowSource,
    FlowSourceError,
    ImageInfo,
    ImageProcessError,
    ImageProcessor,
    Notifier,
    ProcessedImage,
    PodInfo,
    PodLogs,
    mark_current,
    select_log_pods,
    PodSection,
    KubeProvider,
    MySQLAdmin,
    MySQLAdminError,
    ObjectStore,
    ObjectStoreError,
    Registry,
    RegistryError,
)


class FakeKubeProvider(KubeProvider):
    def __init__(self) -> None:
        self.applied: dict[str, list[dict[str, Any]]] = {}
        self.deleted: set[str] = set()
        self.statuses: dict[str, str] = {}
        self.snapshot: dict[str, Any] = {"nodes": [], "pods": [], "metrics_available": True, "errors": []}
        self.snapshot_calls = 0
        self.network_totals: dict[str, tuple[int, int]] = {}  # ns -> (rx, tx) returned by pod_network_totals()
        self.network_error: Optional[Exception] = None
        self.network_calls = 0
        # (ns, pod) -> {"containers": [..], "lines": {container: [lines]}} for platform_pods()/platform_log()
        self.platform_pod_data: dict[tuple[str, str], dict[str, Any]] = {}
        self.platform_log_calls: list[tuple] = []
        self.list_ns_calls = 0
        # Tests: force what get_status reports after the next apply (ns -> "error: quota", "deploying", ...).
        self.forced_status: dict[str, str] = {}
        self.hints: dict[str, str] = {}  # ns -> pending_hint
        self.logs: dict[str, PodLogs] = {}  # ns -> canned logs
        self.pod_lines: dict[str, dict[str, list[str]]] = {}  # ns -> {pod name: log lines} (multi-pod)
        self.log_calls: list[tuple[str, int]] = []
        self.pod_info_calls = 0
        self.used_limits: dict[str, Optional[dict[str, int]]] = {}
        self.restart_events: dict[str, list[dict[str, Any]]] = {}  # ns -> events (shape: KubeProvider.app_pod_events)
        self.pod_event_calls = 0
        self.cleanup_calls: list[Any] = []  # delete_finished_pods(older_than) calls
        self.cleanup_result = 0
        # ns -> {pod: PodInfo}: canned pod metadata for pod_logs(); pods without an entry get Running/ready/now.
        self.pod_meta: dict[str, dict[str, PodInfo]] = {}
        # ns -> {pod: [event dicts]} for pod_events() (shape: KubeProvider.pod_events)
        self.k8s_events: dict[str, dict[str, list[dict[str, Any]]]] = {}
        # ns -> forced PVC phase (default: 'Bound' once a PVC was applied there)
        self.pvc_phases: dict[str, str] = {}
        self.volume_phase_calls: list[tuple[str, str]] = []
        self.job_state: dict[tuple[str, str], dict[str, Any]] = {}
        self.job_lines: dict[tuple[str, str], list[str]] = {}
        self.cron_firings: dict[tuple[str, str], dict[str, Any]] = {}
        self.cronjobs_deleted: list[tuple[str, str]] = []
        self.jobs_deleted: list[tuple[str, str]] = []

    # --- cron jobs and one-off runs: CronJob / Job manifests land in `applied` through apply(); tests steer the
    # observed state through `job_state[(ns, job name)]` ({"phase", "reason", "started_at", "finished_at"}) and
    # `job_lines[(ns, job name)]` (log lines).
    def _latest(self, namespace: str, kind: str) -> list[dict[str, Any]]:
        """The last applied manifest of each object of `kind` (apply() appends every re-apply)."""
        return list({m["metadata"]["name"]: m for m in self.applied.get(namespace, []) if m.get("kind") == kind}.values())

    def list_cronjobs(self, namespace: str) -> list[dict[str, Any]]:
        out = []
        for m in self._latest(namespace, "CronJob"):
            if True:
                lab = m["metadata"].get("labels") or {}
                out.append({"name": m["metadata"]["name"], "ref_id": int(lab["picopaas.io/job-id"]),
                            "suspend": bool(m["spec"].get("suspend"))})
        return out

    def delete_cronjob(self, namespace: str, name: str) -> None:
        self.cronjobs_deleted.append((namespace, name))
        self.applied[namespace] = [m for m in self.applied.get(namespace, [])
                                   if not (m.get("kind") == "CronJob" and m["metadata"]["name"] == name)]

    def list_jobs(self, namespace: str) -> list[dict[str, Any]]:
        import datetime as dt
        base = dt.datetime(2026, 1, 1, tzinfo=dt.timezone.utc)
        out = []
        for i, m in enumerate(self._latest(namespace, "Job")):
            if True:
                st = self.job_state.get((namespace, m["metadata"]["name"]), {})
                lab = m["metadata"].get("labels") or {}
                out.append({"name": m["metadata"]["name"], "kind": lab.get("picopaas.io/job"),
                            "ref_id": int(lab["picopaas.io/job-id"]), "created_at": base + dt.timedelta(minutes=i),
                            "started_at": st.get("started_at"), "finished_at": st.get("finished_at"),
                            "phase": st.get("phase", "running"), "reason": st.get("reason"),
                            "exit_code": st.get("exit_code")})
        for (ns, name), st in self.cron_firings.items():  # CronJob firings the test injected
            if ns == namespace:
                out.append({"name": name, "kind": "cron", "ref_id": st["ref_id"], "created_at": st["created_at"],
                            "started_at": st.get("started_at"), "finished_at": st.get("finished_at"),
                            "phase": st.get("phase", "succeeded"), "reason": st.get("reason"),
                            "exit_code": st.get("exit_code")})
        return sorted(out, key=lambda j: j["created_at"], reverse=True)

    def delete_job(self, namespace: str, name: str) -> None:
        self.jobs_deleted.append((namespace, name))
        self.applied[namespace] = [m for m in self.applied.get(namespace, [])
                                   if not (m.get("kind") == "Job" and m["metadata"]["name"] == name)]
        self.cron_firings.pop((namespace, name), None)

    def job_logs(self, namespace: str, job: str, tail: int) -> list[str]:
        known = any(m.get("kind") == "Job" and m["metadata"]["name"] == job for m in self.applied.get(namespace, []))
        if not known and (namespace, job) not in self.cron_firings:
            raise LookupError(job)
        return list(self.job_lines.get((namespace, job), []))[-tail:]

    def volume_phase(self, namespace: str, name: str) -> Optional[str]:
        self.volume_phase_calls.append((namespace, name))
        if not any(m.get("kind") == "PersistentVolumeClaim" and m["metadata"]["name"] == name
                   for m in self.applied.get(namespace, [])):
            return None
        return self.pvc_phases.get(namespace, "Bound")

    def pod_events(self, namespace: str, pod: str) -> list[dict[str, Any]]:
        known = set(self.pod_lines.get(namespace, {})) | set(self.pod_meta.get(namespace, {}))
        canned = self.logs.get(namespace)
        if canned is not None and canned.pod:
            known.add(canned.pod)
        if pod not in known:
            raise LookupError(pod)
        evs = list(self.k8s_events.get(namespace, {}).get(pod, []))
        return sorted(evs, key=lambda e: e["at"].timestamp() if e.get("at") else 0.0)

    def _infos(self, namespace: str, names: list[str]) -> list[PodInfo]:
        import datetime as dt
        base = dt.datetime(2026, 1, 1, tzinfo=dt.timezone.utc)
        meta = self.pod_meta.get(namespace, {})
        infos = [meta.get(n) or PodInfo(name=n, created_at=base + dt.timedelta(minutes=i), phase="Running", ready=True)
                 for i, n in enumerate(names)]
        return select_log_pods(mark_current(infos))

    def platform_pods(self) -> list[dict[str, Any]]:
        from app.providers.base import is_platform_namespace
        return [{"namespace": ns, "name": n, "phase": "Running", "ready": True, "restarts": 0,
                 "containers": list(d["containers"])}
                for (ns, n), d in sorted(self.platform_pod_data.items()) if is_platform_namespace(ns)]

    def platform_log(self, namespace: str, pod: str, container: str, tail: int, since_seconds: Any = None,
                     previous: bool = False) -> list[str]:
        from app.providers.base import is_platform_namespace
        self.platform_log_calls.append((namespace, pod, container, tail, since_seconds, previous))
        if not is_platform_namespace(namespace):
            raise ValueError("not a platform namespace")
        data = self.platform_pod_data.get((namespace, pod))
        if data is None or container not in data["containers"]:
            raise LookupError(pod)
        return list(data.get("lines", {}).get(container, []))[-tail:]

    def pod_network_totals(self) -> dict[str, tuple[int, int]]:
        self.network_calls += 1
        if self.network_error is not None:
            raise self.network_error
        return dict(self.network_totals)

    def cluster_snapshot(self) -> dict[str, Any]:
        self.snapshot_calls += 1
        return self.snapshot

    @staticmethod
    def _namespace_of(manifest: dict[str, Any]) -> Optional[str]:
        metadata = manifest.get("metadata", {})
        ns = metadata.get("namespace")
        if ns:
            return ns
        if manifest.get("kind") == "Namespace":
            return metadata.get("name")
        return None

    def apply(self, manifests: list[dict[str, Any]]) -> None:
        for manifest in manifests:
            ns = self._namespace_of(manifest)
            if ns is None:
                continue
            self.applied.setdefault(ns, []).append(manifest)
            self.statuses[ns] = self.forced_status.get(ns, "running")

    def delete_namespace(self, namespace: str) -> None:
        self.deleted.add(namespace)
        self.applied.pop(namespace, None)
        self.statuses[namespace] = "deleted"

    def delete_ingress(self, namespace: str, name: str) -> None:
        self.applied[namespace] = [
            m for m in self.applied.get(namespace, [])
            if not (m.get("kind") == "Ingress" and m["metadata"]["name"] == name)
        ]

    def delete_network_policy(self, namespace: str, name: str) -> None:
        self.applied[namespace] = [
            m for m in self.applied.get(namespace, [])
            if not (m.get("kind") == "NetworkPolicy" and m["metadata"]["name"] == name)
        ]

    def delete_secret(self, namespace: str, name: str) -> None:
        self.applied[namespace] = [
            m for m in self.applied.get(namespace, [])
            if not (m.get("kind") == "Secret" and m["metadata"]["name"] == name)
        ]

    def list_app_namespaces(self) -> set[str]:
        self.list_ns_calls += 1
        return {ns for ns in self.applied if ns.startswith("app-")}

    def get_status(self, namespace: str) -> str:
        return self.statuses.get(namespace, "unknown")

    def get_used_limits(self, namespace: str) -> Optional[dict[str, int]]:
        """Limits consumed by existing pods. Tests set `used_limits[ns]` to simulate pods; otherwise none."""
        return self.used_limits.get(namespace)

    def app_pod_events(self) -> dict[str, list[dict[str, Any]]]:
        self.pod_event_calls += 1
        return {ns: list(evs) for ns, evs in self.restart_events.items()}

    def delete_finished_pods(self, older_than: Any) -> int:
        self.cleanup_calls.append(older_than)
        return self.cleanup_result

    def pending_hint(self, namespace: str) -> str:
        return self.hints.get(namespace, "none")

    def pod_infos(self, namespace: str) -> list[PodInfo]:
        """Pod metadata only (no log read), like the real provider's cached pod listing."""
        self.pod_info_calls += 1
        return self._pod_logs(namespace, 1, None).pod_info

    def pod_logs(self, namespace: str, tail: int, pod: str | None = None) -> PodLogs:
        self.log_calls.append((namespace, tail))
        return self._pod_logs(namespace, tail, pod)

    def _pod_logs(self, namespace: str, tail: int, pod: str | None) -> PodLogs:
        multi = self.pod_lines.get(namespace)
        if multi:  # multi-pod fixture: {pod name: lines}; tail applies per pod, like the real provider
            info = self._infos(namespace, sorted(multi))  # live pods only, current first (like the real provider)
            names = [i.name for i in info]
            if pod is not None and pod not in names:
                raise LookupError(pod)
            chosen = [pod] if pod is not None else names
            return PodLogs.from_sections([PodSection(pod=n, lines=multi[n][-tail:]) for n in chosen], names,
                                         pod_info=info)
        out = self.logs.get(namespace, PodLogs(pod=None, lines=[], note="No running pod yet."))
        if out.pod and not out.sections:  # canned single-pod logs
            out.pods = [out.pod]
            out.sections = [PodSection(pod=out.pod, lines=out.lines, note=out.note)]
        if out.pod and not out.pod_info:
            out.pod_info = self._infos(namespace, [out.pod])
        return out


class FakeMySQLAdmin(MySQLAdmin):
    def __init__(self, server: Any = None) -> None:
        # `server` (a DbServer, in real use) is accepted but unused — kept
        # for API parity with the real MySQLAdminClient, which is
        # constructed per-server (see app/providers/base.py::MySQLAdmin).
        self.server = server
        self.creds: dict[int, dict[str, Any]] = {}
        self.sizes: dict[int, int] = {}
        self.read_only: dict[int, bool] = {}
        self.calls: list[tuple[int, bool]] = []  # set_read_only calls, in order
        self.kill_result: dict[str, Any] = {"listed": 1, "killed": 1, "failed": 0, "list_error": False}
        self.passwords_seen: list[Optional[str]] = []  # app_password passed to each set_read_only call
        self.app_user_kill_ok = False  # True: the app-user kill path succeeds when a password is supplied
        self.conn_limits: dict[int, int] = {}
        self.fail_set_password = False  # `creds[app_id]["password"]` is the one valid password

    def set_user_connection_limit(self, app_id: int, limit: Optional[int] = None) -> None:
        from app import config
        if getattr(self, "limit_error", None):
            raise MySQLAdminError(self.limit_error)
        self.conn_limits[app_id] = limit or config.MAX_DB_USER_CONNECTIONS

    def server_health(self) -> dict[str, Any]:
        if getattr(self, "health_error", None):
            raise MySQLAdminError(self.health_error)
        return getattr(self, "health", None) or {
            "threads_connected": 4, "threads_running": 1, "max_used_connections": 9,
            "max_connections": 25, "data_size_bytes": 12 * 1024 * 1024, "uptime_seconds": 3600,
        }

    def create_db_user(self, app_id: int) -> dict[str, Any]:
        creds = {
            "host": "mysql.picopaas-data.svc.cluster.local",
            "port": 3306,
            "name": f"app_{app_id}",
            "user": f"app_{app_id}",
            "password": secrets.token_urlsafe(24),
        }
        creds["url"] = (
            f"mysql://{creds['user']}:{creds['password']}@{creds['host']}:{creds['port']}/{creds['name']}"
        )
        self.creds[app_id] = creds
        self.sizes[app_id] = 0
        self.read_only[app_id] = False
        return creds

    def drop(self, app_id: int) -> None:
        self.creds.pop(app_id, None)
        self.sizes.pop(app_id, None)
        self.read_only.pop(app_id, None)

    def db_size_bytes(self, app_id: int) -> int:
        return self.sizes.get(app_id, 0)

    def set_read_only(
        self, app_id: int, read_only: bool, app_password: Optional[str] = None
    ) -> Optional[dict[str, Any]]:
        self.read_only[app_id] = read_only
        self.calls.append((app_id, read_only))
        self.passwords_seen.append(app_password)
        if not read_only:
            return None
        if app_password and self.app_user_kill_ok:
            return {"listed": 1, "killed": 1, "failed": 0, "list_error": False, "path": "app-user"}
        return dict(self.kill_result)

    def set_password(self, app_id: int, password: str) -> dict[str, Any]:
        if self.fail_set_password:
            raise MySQLAdminError("injected set_password failure")
        creds = self.creds.get(app_id)
        if creds is None:
            creds = self.create_db_user(app_id)
        creds = dict(creds, password=password)
        creds["url"] = (
            f"mysql://{creds['user']}:{creds['password']}@{creds['host']}:{creds['port']}/{creds['name']}"
        )
        self.creds[app_id] = creds
        return creds


class FakePostgresAdmin(FakeMySQLAdmin):
    """In-memory PostgreSQL admin: same bookkeeping as the MySQL fake, `postgres://` creds, and the two-stage
    set_read_only (`hard` = REVOKE CONNECT). `hard_calls` records (app_id, read_only, hard)."""

    def __init__(self, server: Any = None) -> None:
        super().__init__(server)
        self.hard: dict[int, bool] = {}
        self.hard_calls: list[tuple[int, bool, bool]] = []

    def create_db_user(self, app_id: int) -> dict[str, Any]:
        from app.env_refs import db_url
        creds = {
            "host": "pg.example.internal", "port": 25060, "name": f"app_{app_id}", "user": f"app_{app_id}",
            "password": secrets.token_urlsafe(24),
        }
        creds["url"] = db_url("pg", creds["user"], creds["password"], creds["host"], creds["port"], creds["name"], tls=True)
        self.creds[app_id] = creds
        self.sizes[app_id] = 0
        self.read_only[app_id] = False
        self.hard[app_id] = False
        return creds

    def set_read_only(self, app_id: int, read_only: bool, app_password: Optional[str] = None, hard: bool = False):
        self.read_only[app_id] = read_only
        self.hard[app_id] = bool(read_only and hard)
        self.calls.append((app_id, read_only))
        self.hard_calls.append((app_id, read_only, hard))
        if not read_only:
            return None
        return {"listed": 1, "killed": 1, "failed": 0, "list_error": False, "path": "pg"}

    def set_password(self, app_id: int, password: str) -> dict[str, Any]:
        from app.env_refs import db_url
        creds = dict(self.creds[app_id], password=password)
        creds["url"] = db_url("pg", creds["user"], password, creds["host"], creds["port"], creds["name"], tls=True)
        self.creds[app_id] = creds
        return creds


class FakeObjectStore(ObjectStore):
    def __init__(self) -> None:
        self.creds: dict[int, dict[str, Any]] = {}
        self.sizes: dict[int, int] = {}
        self.read_only: dict[int, bool] = {}
        self.objects: dict[int, dict[str, int]] = {}  # key -> size, via put_object
        self.valid_keys: dict[int, set[str]] = {}  # access keys currently accepted by "Spaces"
        self.fail: set[str] = set()  # inject failures: "create", "revoke", "delete_key", "presign"
        self.key_age = 0  # seconds since the newest key was made
        self.presigned: list[dict[str, Any]] = []

    def create_bucket_and_key(self, app_id: int) -> dict[str, Any]:
        creds = {
            "endpoint": "https://atl1.digitaloceanspaces.com",
            "region": "atl1",
            "bucket": f"pp-{app_id}",
            "access_key": secrets.token_hex(10),
            "secret_key": secrets.token_urlsafe(32),
        }
        self.creds[app_id] = creds
        self.valid_keys[app_id] = {creds["access_key"]}
        self.sizes[app_id] = 0
        self.read_only[app_id] = False
        return creds

    def delete(self, app_id: int) -> None:
        self.valid_keys.pop(app_id, None)
        self.creds.pop(app_id, None)
        self.sizes.pop(app_id, None)
        self.read_only.pop(app_id, None)
        self.objects.pop(app_id, None)

    def bucket_size_bytes(self, app_id: int) -> int:
        return self.sizes.get(app_id, 0)

    def put_object(self, app_id: int, key: str, size: int) -> None:
        """Test helper: add an object and keep `sizes` (what the quota poll reads) in step."""
        self.objects.setdefault(app_id, {})[key] = size
        self.sizes[app_id] = sum(self.objects[app_id].values())

    def usage(self, app_id: int) -> dict[str, Any]:
        from app.providers.spaces import summarize_objects

        objs = [{"Key": k, "Size": v} for k, v in self.objects.get(app_id, {}).items()]
        out = summarize_objects(objs)
        if not objs:  # sizes set directly by a test, no listing
            out["size_bytes"] = self.sizes.get(app_id, 0)
        return out

    def delete_objects(self, app_id: int, prefix: Optional[str] = None, max_objects: int = 5000) -> dict[str, Any]:
        objs = self.objects.setdefault(app_id, {})
        if not objs and self.sizes.get(app_id, 0) and not prefix:  # sizes set directly: "all" empties it
            self.sizes[app_id] = 0
            return {"deleted": 0, "truncated": False}
        keys = [k for k in sorted(objs) if not prefix or k.startswith(prefix)]
        doomed = keys[:max_objects]
        for k in doomed:
            del objs[k]
        self.sizes[app_id] = sum(objs.values())
        return {"deleted": len(doomed), "truncated": len(keys) > len(doomed)}

    def presign(self, app_id: int, method: str, key: str, expires_seconds: int,
                content_length: Optional[int] = None) -> dict[str, Any]:
        if "presign" in self.fail:
            raise ObjectStoreError("injected presign failure")
        if method == "PUT" and content_length is None:
            raise ObjectStoreError("content_length is required for PUT")
        bucket = self.creds[app_id]["bucket"] if app_id in self.creds else f"pp-{app_id}"
        headers = {"Content-Length": str(content_length)} if method == "PUT" else {}
        self.presigned.append({"app_id": app_id, "method": method, "key": key, "expires": expires_seconds,
                               "content_length": content_length})
        return {"url": f"https://{bucket}.atl1.digitaloceanspaces.com/{key}?X-Amz-Signature=fakesig",
                "headers": headers}

    def set_read_only(self, app_id: int, read_only: bool) -> Optional[dict[str, Any]]:
        """Like the real store: no-op (None) if unchanged, else swaps the key and returns new creds."""
        if self.read_only.get(app_id, False) == read_only:
            return None
        self.read_only[app_id] = read_only
        return self.rotate_key(app_id)

    def rotate_key(self, app_id: int, current: str = "") -> dict[str, Any]:
        """Creates the new key; the old one stays valid until `revoke_other_keys`."""
        if "create" in self.fail:
            raise ObjectStoreError("injected create failure")
        creds = self.creds.get(app_id)
        if creds is None:
            creds = self.create_bucket_and_key(app_id)
        creds = dict(creds, access_key=secrets.token_hex(10), secret_key=secrets.token_urlsafe(32))
        self.valid_keys.setdefault(app_id, set()).add(creds["access_key"])
        self.creds[app_id] = creds
        return creds

    def revoke_other_keys(self, app_id: int, keep_access_key: str, wait_seconds: int = 0) -> None:
        if "revoke" in self.fail:
            raise ObjectStoreError("injected revoke failure")
        if self.key_age < wait_seconds:
            return
        self.valid_keys[app_id] = {keep_access_key} & self.valid_keys.get(app_id, set())

    def delete_key(self, app_id: int, access_key: str) -> None:
        if "delete_key" in self.fail:
            raise ObjectStoreError("injected delete_key failure")
        self.valid_keys.get(app_id, set()).discard(access_key)


class FakeRegistry(Registry):
    """Configurable fake: exact sizes per ref, a fallback default, and a
    `missing` set to simulate "not found or not public"."""

    def __init__(
        self,
        sizes: Optional[dict[str, int]] = None,
        default_size_bytes: Optional[int] = None,
        missing: Optional[set[str]] = None,
        users: Optional[dict[str, str]] = None,
        default_user: str = "10001",
        digests: Optional[dict[str, str]] = None,
    ) -> None:
        self.digests = dict(digests or {})
        self.resolve_calls = 0
        self.inspect_calls = 0
        self.failing: set[str] = set()  # refs whose lookups raise RegistryError (registry outage)
        self.users = dict(users or {})
        self.default_user = default_user
        self.sizes = dict(sizes or {})
        self.default_size_bytes = default_size_bytes
        self.missing = set(missing or set())

    def image_size_bytes(self, image_ref: str) -> int:
        if image_ref in self.missing:
            raise RegistryError(f"image not found or not public: {image_ref!r}")
        if image_ref in self.sizes:
            return self.sizes[image_ref]
        if self.default_size_bytes is not None:
            return self.default_size_bytes
        raise RegistryError(f"no fake size configured for {image_ref!r}")

    def _digest(self, image_ref: str) -> str:
        import hashlib

        if image_ref in self.failing:
            raise RegistryError("injected registry failure")
        if image_ref in self.digests:
            return self.digests[image_ref]
        if "@" in image_ref:
            return image_ref.split("@", 1)[1]
        return "sha256:" + hashlib.sha256(image_ref.encode()).hexdigest()

    def resolve_digest(self, image_ref: str) -> str:
        self.resolve_calls += 1
        if image_ref in self.missing:
            raise RegistryError(f"image not found or not public: {image_ref!r}")
        return self._digest(image_ref)

    def inspect(self, image_ref: str) -> ImageInfo:
        self.inspect_calls += 1
        return ImageInfo(
            self.image_size_bytes(image_ref), self.users.get(image_ref, self.default_user), self._digest(image_ref)
        )


class FakeDbServerChecker:
    """Records calls; `error` (a message) makes the next checks fail with DbServerCheckError."""

    def __init__(self, error: Optional[str] = None) -> None:
        self.error = error
        self.calls: list[dict] = []

    def check(self, *, engine, host, port, user, password, ca_cert, flavor="do-managed") -> None:
        from app.providers.dbcheck import DbServerCheckError

        self.calls.append(dict(engine=engine, host=host, port=port, user=user, password=password, ca_cert=ca_cert, flavor=flavor))
        if self.error:
            raise DbServerCheckError(f"Couldn't connect to {host}:{port} as {user}: {self.error}")


class FakeBackupRunner(BackupRunner):
    """Records Jobs/Secrets in memory; tests decide how each Job ends (`outcomes[name]`, default: still running)."""

    def __init__(self) -> None:
        self.jobs: dict[str, BackupJobSpec] = {}  # live Jobs (name -> spec)
        self.secrets: dict[str, dict[str, str]] = {}  # live per-run Secrets
        self.started: list[BackupJobSpec] = []  # every Job ever started, in order
        self.outcomes: dict[str, JobStatus] = {}
        self.fail_start = False
        self.cleaned: list[str] = []
        self.egress_endpoints: list[str] = []
        self.presigned: list[tuple[str, int, str]] = []  # (key, expires_seconds, filename)
        self.export_sweeps: list[int] = []  # older_than_seconds of each sweep_exports call
        self.fail_presign = False
        self.swept_keys: list[str] = []  # keys the next sweep_exports call reports as deleted
        self.deleted_exports: list[str] = []  # keys passed to delete_exports
        self.fail_delete_exports = False
        self.swept_namespaces: list[list[str]] = []  # namespaces handed to each sweep_namespaces call
        self.job_age: dict[str, int] = {}  # seconds since a Job/Secret was created (default: old enough to sweep)
        self.orphan_pods: dict[str, int] = {}  # pods labelled as backup pods with no live Job: name -> age seconds
        self.orphan_sweeps: list[tuple[list[str], int, int]] = []  # (namespaces, min_age, limit) per sweep_orphans call
        self.stale_uploads: list[int] = []  # ages (seconds) of incomplete multipart uploads
        self.aborted_uploads = 0
        self.fail_abort = False
        self.repo_ids: set[int] = set()
        self.fail_repo_list = False

    def presign_export(self, key: str, expires_seconds: int, filename: str) -> str:
        if self.fail_presign:
            raise BackupRunnerError("could not sign the download (FakeError)")
        self.presigned.append((key, expires_seconds, filename))
        return f"https://backups.example.invalid/{key}?X-Amz-Expires={expires_seconds}&sig=not-a-signature"

    def delete_exports(self, keys: list[str]) -> None:
        if self.fail_delete_exports:
            raise BackupRunnerError("could not delete exports (FakeError)")
        self.deleted_exports += list(keys)

    def sweep_exports(self, older_than_seconds: int) -> list[str]:
        self.export_sweeps.append(older_than_seconds)
        keys, self.swept_keys = self.swept_keys, []
        return keys

    def start(self, spec: BackupJobSpec) -> None:
        if self.fail_start:
            raise BackupRunnerError("could not create the backup job (FakeError)")
        self.jobs[spec.name] = spec
        self.secrets[spec.name] = dict(spec.env)
        self.started.append(spec)

    def ensure_spaces_egress(self, endpoint: str) -> None:
        self.egress_endpoints.append(endpoint)

    def finish(self, name: str, result: Optional[dict[str, Any]] = None) -> None:
        self.outcomes[name] = JobStatus("succeeded", result=result or {"snapshot_id": "ab12cd34", "bytes_added": 1000,
                                                                       "repo_bytes": 5000})

    def fail(self, name: str, error: str = "database dump failed") -> None:
        self.outcomes[name] = JobStatus("failed", error=error)

    def status(self, job_name: str, namespace: Optional[str] = None) -> JobStatus:
        if job_name not in self.jobs:
            return JobStatus("missing")
        return self.outcomes.get(job_name, JobStatus("running"))

    def cleanup(self, job_name: str, namespace: Optional[str] = None) -> None:
        self.jobs.pop(job_name, None)
        self.secrets.pop(job_name, None)
        self.cleaned.append(job_name)

    def sweep(self, active: set[str]) -> int:
        stale = [n for n in self.secrets if n not in active]
        for n in stale:
            del self.secrets[n]
        return len(stale)

    def sweep_namespaces(self, namespaces: list[str], active: set[str]) -> int:
        self.swept_namespaces.append(list(namespaces))
        return 0

    def sweep_orphans(self, namespaces: list[str], active: set[str], min_age_seconds: int, limit: int) -> dict[str, int]:
        self.orphan_sweeps.append((list(namespaces), min_age_seconds, limit))
        out = {"jobs": 0, "pods": 0, "secrets": 0}
        old = lambda n: self.job_age.get(n, 10**9) >= min_age_seconds  # noqa: E731
        for kind, names in (("jobs", list(self.jobs)), ("secrets", list(self.secrets)), ("pods", list(self.orphan_pods))):
            for n in names:
                if sum(out.values()) >= limit:
                    return out
                if n in active or not (old(n) if kind != "pods" else self.orphan_pods[n] >= min_age_seconds):
                    continue
                {"jobs": self.jobs, "secrets": self.secrets, "pods": self.orphan_pods}[kind].pop(n, None)
                out[kind] += 1
        return out

    def abort_stale_uploads(self, older_than_seconds: int, limit: int) -> int:
        if self.fail_abort:
            raise BackupRunnerError("could not abort incomplete uploads (FakeError)")
        old = sorted(a for a in self.stale_uploads if a >= older_than_seconds)[:limit]
        for a in old:
            self.stale_uploads.remove(a)
        self.aborted_uploads += len(old)
        return len(old)

    def repo_app_ids(self) -> set[int]:
        if self.fail_repo_list:
            raise BackupRunnerError("could not list repositories (FakeError)")
        return set(self.repo_ids)


class FakeImageProcessor(ImageProcessor):
    """Runs the real image unit in-process (Pillow + the SVG sanitizer), so tests exercise the actual re-encode. Records
    each call; `fail_with` makes the next calls raise that ImageProcessError (outage, timeout, busy)."""

    def __init__(self) -> None:
        self.calls: list[tuple[int, str]] = []  # (byte count, hint)
        self.fail_with: Optional[ImageProcessError] = None

    def process(self, data: bytes, hint: str) -> ProcessedImage:
        self.calls.append((len(data), hint))
        if self.fail_with is not None:
            raise self.fail_with
        from app.imgproc import core
        return core.process(data, hint)


class FakeNotifier(Notifier):
    """Records every post; `statuses` is consumed one per call (default 200), an int status or a NotifyError to raise."""

    def __init__(self) -> None:
        self.calls: list[tuple[str, bytes, dict[str, str]]] = []
        self.statuses: list[Any] = []

    def post(self, url: str, body: bytes, headers: dict[str, str]) -> int:
        self.calls.append((url, body, dict(headers)))
        nxt = self.statuses.pop(0) if self.statuses else 200
        if isinstance(nxt, Exception):
            raise nxt
        return nxt


class FakeFlowSource(FlowSource):
    """Streams `flows`. Each connect: raises the next entry of `errors` if any (a FlowSourceError), else yields the
    established marker (None), then `flows`, then stays open (`hold`, default) or ends (the stream closes = error).
    `feed()` adds flows to a live stream. `connects` counts connection attempts."""

    def __init__(self, flows: Optional[list[FlowRecord]] = None, hold: bool = True) -> None:
        self.flows: list[FlowRecord] = list(flows or [])
        self.errors: list[FlowSourceError] = []
        self.hold = hold
        self.connects = 0

    def feed(self, *flows: FlowRecord) -> None:
        self.flows.extend(flows)

    async def stream(self):
        import asyncio

        self.connects += 1
        if self.errors:
            raise self.errors.pop(0)
        yield None
        sent = 0
        while True:
            while sent < len(self.flows):
                sent += 1
                yield self.flows[sent - 1]
            if not self.hold:
                raise FlowSourceError("stream closed")
            await asyncio.sleep(0.005)
