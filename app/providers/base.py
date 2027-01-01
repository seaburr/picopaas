"""Thin interfaces to external systems (k8s, MySQL admin, Spaces, image registries).

See CLAUDE.md: "External systems ... go behind small interfaces in app/providers/
with fake implementations for tests." Real implementations live in sibling
modules; only `registry.py` is real so far (see its module docstring) —
`kube.py`, `mysql.py`, and `spaces.py` are stubs that raise NotImplementedError.
Fakes for all four live in `fake.py` and are what tests should depend on.
"""
from __future__ import annotations

import re

from abc import ABC, abstractmethod
from dataclasses import dataclass, field
from datetime import datetime, timedelta
from typing import Any, AsyncIterator, Optional


@dataclass
class PodSection:
    """Logs of one pod (previous-container lines included when it restarted)."""
    pod: str
    lines: list[str]
    note: Optional[str] = None
    restarts: int = 0


@dataclass
class PodInfo:
    """Metadata of one pod, for the pod picker. `rollout` is the pod-template-hash (or None); `current` is set by
    `mark_current`."""
    name: str
    created_at: Optional[Any] = None  # datetime (tz-aware UTC) or None
    phase: Optional[str] = None
    ready: bool = False
    current: bool = False
    terminating: bool = False
    rollout: Optional[str] = None
    started_at: Optional[Any] = None  # when the current container started (falls back to the pod's start/creation time)


def mark_current(infos: list["PodInfo"]) -> list["PodInfo"]:
    """current = running+ready, not terminating, and part of the newest rollout (the pod-template-hash of the
    newest-created non-terminating pod). Without hashes: the running+ready pod(s) created most recently."""
    live = [i for i in infos if not i.terminating]
    stamp = lambda i: i.created_at.timestamp() if i.created_at is not None else 0.0  # noqa: E731
    newest = max(live, key=stamp, default=None)
    for i in infos:
        i.current = False
    if newest is not None and newest.rollout:
        for i in live:
            i.current = i.rollout == newest.rollout and i.phase == "Running" and i.ready
    else:
        good = [i for i in live if i.phase == "Running" and i.ready]
        if good:
            top = max(stamp(i) for i in good)
            for i in good:
                i.current = stamp(i) == top
    return infos


FINISHED_PHASES = ("Succeeded", "Failed")


def select_log_pods(infos: list["PodInfo"]) -> list["PodInfo"]:
    """What the pod picker / merged logs show: live (non-finished) pods only, current first, then Running, then
    newest. Finished (Succeeded/Failed, e.g. Evicted) pods are dropped unless nothing live exists, in which case
    only the newest finished one is kept so crash logs stay reachable. Call after mark_current."""
    stamp = lambda i: i.created_at.timestamp() if i.created_at is not None else 0.0  # noqa: E731
    live = [i for i in infos if i.phase not in FINISHED_PHASES]
    if not live:
        return sorted(infos, key=lambda i: (-stamp(i), i.name))[:1]
    return sorted(live, key=lambda i: (not i.current, i.phase != "Running", -stamp(i), i.name))


@dataclass
class PodLogs:
    """Logs of an app's pods. `sections` has one entry per pod read (all pods, or just the requested one);
    `pods` lists every available pod name (so a UI can offer a picker). `pod`/`lines` are the flat view:
    `pod` is the single pod's name (None with several), `lines` the grouped lines ("=== pod x ===" headers
    when more than one pod)."""
    pod: Optional[str]
    lines: list[str]
    note: Optional[str] = None
    pods: list[str] = field(default_factory=list)
    sections: list[PodSection] = field(default_factory=list)
    pod_info: list[PodInfo] = field(default_factory=list)

    @classmethod
    def from_sections(cls, sections: list[PodSection], pods: list[str], note: Optional[str] = None,
                      pod_info: Optional[list[PodInfo]] = None) -> "PodLogs":
        pod_info = pod_info or []
        if len(sections) == 1:
            s = sections[0]
            return cls(pod=s.pod, lines=list(s.lines), note=s.note or note, pods=pods, sections=sections,
                       pod_info=pod_info)
        lines: list[str] = []
        for s in sections:
            lines.append(f"=== pod {s.pod} ===")
            lines += s.lines if s.lines else [f"({s.note or 'no output'})"]
        return cls(pod=None, lines=lines, note=note, pods=pods, sections=sections, pod_info=pod_info)


_DNS1123_LABEL = re.compile(r"^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$")


def is_platform_namespace(ns: object) -> bool:
    """True for namespaces the admin log viewer may read: any well-formed namespace that is NOT a tenant (`app-*`) or
    system (`kube-*`) namespace, so new platform workloads (picopaas-*, traefik, cert-manager, ...) show up without a code
    change. Strict DNS-1123 label match: no path/label-selector injection is possible."""
    return (isinstance(ns, str) and bool(_DNS1123_LABEL.match(ns))
            and not ns.startswith("app-") and not ns.startswith("kube-") and ns != "default")


class KubeProvider(ABC):
    """Applies rendered manifests (app/k8s_manifests.py) to the cluster."""

    @abstractmethod
    def apply(self, manifests: list[dict[str, Any]]) -> None:
        """Create/update the given manifests (server-side apply semantics)."""
        raise NotImplementedError

    @abstractmethod
    def delete_namespace(self, namespace: str) -> None:
        """Delete an app's namespace (and everything in it)."""
        raise NotImplementedError

    @abstractmethod
    def delete_ingress(self, namespace: str, name: str) -> None:
        """Delete one Ingress (no error if absent). Used so suspended apps fall through to the catch-all."""
        raise NotImplementedError

    # --- cron jobs and one-off runs (app/jobs.py). Job summaries are plain dicts: name, kind ("cron" | "run"),
    # ref_id (AppJob.id / AppRun.id), created_at, started_at, finished_at (aware datetimes or None),
    # phase ("pending" | "running" | "succeeded" | "failed"), reason (short text for a failure, or None).
    @abstractmethod
    def list_cronjobs(self, namespace: str) -> list[dict[str, Any]]:
        """CronJobs in an app namespace: dicts with name, ref_id, suspend."""
        raise NotImplementedError

    @abstractmethod
    def delete_cronjob(self, namespace: str, name: str) -> None:
        """Delete one CronJob (no error if absent); its Jobs and pods go with it."""
        raise NotImplementedError

    @abstractmethod
    def list_jobs(self, namespace: str) -> list[dict[str, Any]]:
        """Platform Jobs (cron firings and one-off runs) in an app namespace, newest first; see the dict shape above."""
        raise NotImplementedError

    @abstractmethod
    def delete_job(self, namespace: str, name: str) -> None:
        """Delete one Job and its pods (no error if absent)."""
        raise NotImplementedError

    @abstractmethod
    def job_logs(self, namespace: str, job: str, tail: int) -> list[str]:
        """The last `tail` log lines of the Job's newest pod (empty while it has no log). LookupError when the Job is unknown."""
        raise NotImplementedError

    def delete_network_policy(self, namespace: str, name: str) -> None:
        """Delete one NetworkPolicy (no error if absent). Targeted prune only (allow-same-namespace on scale-down)."""
        return None

    def delete_secret(self, namespace: str, name: str) -> None:
        """Delete one Secret (no error if absent). Used to prune the per-app DB CA Secret when the server has no CA."""
        return None

    def volume_phase(self, namespace: str, name: str) -> Optional[str]:
        """Phase of the app's PersistentVolumeClaim ('Pending' | 'Bound' | 'Lost'), None if it doesn't exist. Read-only:
        the platform never deletes a PVC (it goes with the namespace)."""
        return None

    @abstractmethod
    def list_app_namespaces(self) -> set[str]:
        """Names of existing app namespaces (label picopaas.io/app-id), in one API call."""
        raise NotImplementedError

    @abstractmethod
    def get_status(self, namespace: str) -> str:
        """Return a coarse status string (e.g. 'running', 'pending', 'unknown')."""
        raise NotImplementedError

    @abstractmethod
    def get_used_limits(self, namespace: str) -> Optional[dict[str, int]]:
        """Summed container limits ({"cpu_limit_m", "mem_limit_mi", "ephemeral_limit_mi"}) of the existing (non-terminal) pods in the
        namespace, i.e. what already consumes the ResourceQuota; None when there are none. Sizes the quota for a rollout."""
        raise NotImplementedError

    @abstractmethod
    def pending_hint(self, namespace: str) -> str:
        """What a not-yet-ready app looks like, for the deploy-timeout message:
        'not_ready' (a pod is running but fails readiness), 'waiting' (pod exists, not running), 'none' (no pod)."""
        raise NotImplementedError

    def app_pod_events(self) -> dict[str, list[dict[str, Any]]]:
        """Restart/eviction occurrences of the pods in every APP namespace, in one call: {namespace: [event]},
        event = {"key": str (stable per occurrence: pod uid + restartCount/finishedAt), "at": naive-UTC datetime,
        "kind": "disk" | "evicted" | "oom" | "crashed", "exit_code": int | None}."""
        return {}

    def delete_finished_pods(self, older_than: timedelta) -> int:
        """Delete Succeeded/Failed (e.g. Evicted) pods that finished more than `older_than` ago, in APP namespaces
        only. Returns how many were deleted. Callers record restart events first (they are read from pod status)."""
        return 0

    @abstractmethod
    def pod_logs(self, namespace: str, tail: int, pod: Optional[str] = None) -> "PodLogs":
        """Logs of the app container of every pod (or only `pod`, which must be one of the app's pods; raises
        LookupError otherwise) in an APP namespace (never the platform namespace); `tail` applies per pod.
        Includes the previous container's last lines when a pod's container restarted."""
        raise NotImplementedError

    def pod_infos(self, namespace: str) -> list["PodInfo"]:
        """Metadata of the app's pods (same selection as `pod_logs(...).pod_info`) without reading any log lines.
        Cheap enough for a request path; implementations may reuse a short-lived pod listing."""
        return self.pod_logs(namespace, 1).pod_info

    def pod_events(self, namespace: str, pod: str) -> list[dict[str, Any]]:
        """Kubernetes Events about `pod` in an APP namespace, oldest first: [{"at": datetime|None (UTC), "type",
        "reason", "count": int, "message"}]. Raises LookupError if the pod isn't in that namespace."""
        raise NotImplementedError

    def pod_network_totals(self) -> dict[str, tuple[int, int]]:
        """Cumulative pod network bytes per APP namespace: {"app-12": (rx_bytes, tx_bytes)} summed over its pods (kubelet
        /stats/summary; counters reset when a pod restarts). Raises if any node could not be read, so a partial sum never
        looks like a traffic spike. Used only by the abuse signals (app/abuse_signals.py)."""
        raise NotImplementedError

    def platform_pods(self) -> list[dict[str, Any]]:
        """Pods in platform namespaces only (is_platform_namespace): [{namespace, name, phase, ready, restarts,
        containers: [str]}]. Never returns tenant pods."""
        raise NotImplementedError

    def platform_log(self, namespace: str, pod: str, container: str, tail: int, since_seconds: Optional[int] = None,
                     previous: bool = False) -> list[str]:
        """Log lines of one container of one pod in a PLATFORM namespace. ValueError if the namespace isn't a platform
        namespace; LookupError if the pod/container doesn't exist there."""
        raise NotImplementedError

    @abstractmethod
    def cluster_snapshot(self) -> dict[str, Any]:
        """Read-only health snapshot for the admin dashboard (plain dicts, no specs/env/secrets):
        {"nodes": [{name, ready, age_s, cpu_capacity_m, cpu_allocatable_m, cpu_requested_m, cpu_used_m|None,
                    mem_capacity_mi, mem_allocatable_mi, mem_requested_mi, mem_used_mi|None, pods, pods_capacity}],
         "pods":  [{name, namespace, node, phase, ready, restarts, cpu_used_m|None, mem_used_mi|None}],
         "metrics_available": bool, "errors": [str]}
        Non-terminated pods only. Must not raise for a metrics.k8s.io failure (set metrics_available False)."""
        raise NotImplementedError


def generate_password(length: int = 32) -> str:
    import secrets
    import string

    alphabet = string.ascii_letters + string.digits
    return "".join(secrets.choice(alphabet) for _ in range(length))


class DbAdminError(Exception):
    pass


# Historic name, kept so existing `except MySQLAdminError` sites also catch PostgreSQL provider failures.
MySQLAdminError = DbAdminError


class DbAdmin(ABC):
    """Manages one database + user per app (MySQL or PostgreSQL; `app/providers/factory.py` picks by DbServer.engine) (ARCHITECTURE.md §2 "DB").

    Implementations are constructed per `DbServer` (host/port/admin creds come
    from `__init__`, chosen via `app/db_placement.py::choose_server` —
    never passed per call), since a platform can run several MySQL servers
    once a single one fills up (ARCHITECTURE.md "Scaling")."""

    @abstractmethod
    def create_db_user(self, app_id: int) -> dict[str, Any]:
        """Create `app_<id>` db + user, return creds (host/port/database/user/password)."""
        raise NotImplementedError

    @abstractmethod
    def drop(self, app_id: int) -> None:
        """Drop the app's database and user."""
        raise NotImplementedError

    def set_user_connection_limit(self, app_id: int, limit: Optional[int] = None) -> None:
        """Re-apply the per-user connection cap (`limit`, else the engine's config default) to the app's existing
        db user (idempotent). Optional."""
        return None

    def server_health(self) -> dict[str, Any]:
        """Server-wide connection counts + total data size (admin Health page). Optional."""
        raise NotImplementedError

    @abstractmethod
    def db_size_bytes(self, app_id: int) -> int:
        """Sum of the app database's table sizes, for the DB quota check."""
        raise NotImplementedError

    @abstractmethod
    def set_read_only(
        self, app_id: int, read_only: bool, app_password: Optional[str] = None
    ) -> Optional[dict[str, Any]]:
        """Revoke/restore INSERT/UPDATE/CREATE once the app exceeds its DB quota. When revoking, also kills the
        app user's open sessions (first as the app user itself via `app_password`, then via admin) and returns
        {"listed", "killed", "failed", "list_error", "path"} (None when restoring)."""
        raise NotImplementedError

    @abstractmethod
    def set_password(self, app_id: int, password: str) -> dict[str, Any]:
        """ALTER the app's db user to `password`; return the full creds. Lets the caller
        persist the password BEFORE it takes effect (issue #2)."""
        raise NotImplementedError

    def rotate_password(self, app_id: int) -> dict[str, Any]:
        """Set a new random password for the app's db user; return the full new creds."""
        return self.set_password(app_id, generate_password())


MySQLAdmin = DbAdmin  # historic name


class ObjectStoreError(Exception):
    pass


class HostMetricsError(Exception):
    """Message is already scrubbed (safe to show to an admin)."""


class DbHostMetrics(ABC):
    """Managed-DB host cpu/mem/disk % (optional; cloud.db_host_metrics() returns None when unavailable)."""

    @abstractmethod
    def fetch(self, host: str) -> dict[str, "float | None"]:
        """{"cpu_pct", "mem_pct", "disk_pct"} (each may be None). Raises HostMetricsError (scrubbed)."""


def endpoint_port(endpoint: str) -> int:
    """TCP port of an endpoint URL: its explicit port, else 443 for https and 80 for http (443 when unparseable)."""
    from urllib.parse import urlsplit

    try:
        parts = urlsplit(endpoint if "://" in endpoint else f"https://{endpoint}")
        return parts.port or (80 if parts.scheme == "http" else 443)
    except ValueError:
        return 443


class BackupTarget(ABC):
    """Where backups go: the S3-style endpoint, the restic repository URL, and the network hole the Jobs need."""

    @abstractmethod
    def endpoint(self) -> str:
        """Bucket endpoint URL (no trailing slash); '' when not configured."""

    @abstractmethod
    def repository_url(self, path: str) -> str:
        """restic repository URL for `path` (relative to the bucket, e.g. 'apps/12/db' or 'platform/db'; BACKUP_PREFIX is added)."""

    @abstractmethod
    def ensure_egress(self, runner: Any) -> None:
        """Make sure the backup namespace's egress policy lets the Jobs reach the endpoint. May raise."""

    def egress_port(self) -> int:
        """TCP port the Jobs use to reach the endpoint (from its URL; 443 for https without a port)."""
        return endpoint_port(self.endpoint())

    def s3_addressing_style(self) -> str:
        """boto3 addressing style for the platform's own export presign/sweep client: 'virtual' or 'path'."""
        return "virtual"


class ObjectStore(ABC):
    """Manages one Spaces bucket + access key per app (ARCHITECTURE.md §2 "Storage")."""

    @abstractmethod
    def create_bucket_and_key(self, app_id: int) -> dict[str, Any]:
        """Create bucket `pp-<id>` + a scoped key, return creds (endpoint/region/
        bucket/access_key/secret_key)."""
        raise NotImplementedError

    @abstractmethod
    def delete(self, app_id: int) -> None:
        """Delete the app's bucket and key."""
        raise NotImplementedError

    @abstractmethod
    def bucket_size_bytes(self, app_id: int) -> int:
        """Sum of object sizes in the app's bucket, for the bucket quota check."""
        raise NotImplementedError

    @abstractmethod
    def usage(self, app_id: int) -> dict[str, Any]:
        """{"size_bytes", "objects", "top_prefixes": [{"prefix", "size_bytes", "objects"}]} by first path segment
        (at most 5, biggest first; root-level objects are grouped under "")."""
        raise NotImplementedError

    @abstractmethod
    def delete_objects(self, app_id: int, prefix: Optional[str] = None, max_objects: int = 5000) -> dict[str, Any]:
        """Delete objects with the PLATFORM's credentials (an over-quota app only holds a read-only key):
        every object, or those under `prefix`. Paginated and capped at `max_objects`; returns
        {"deleted": int, "truncated": bool} (truncated = more matching objects remain)."""
        raise NotImplementedError

    @abstractmethod
    def presign(self, app_id: int, method: str, key: str, expires_seconds: int,
                content_length: Optional[int] = None) -> dict[str, Any]:
        """Presigned URL (method GET or PUT) for ONE object in the app's own bucket, signed with the platform
        credentials (never returned). For PUT, `content_length` is signed into the URL so Spaces rejects any
        other body size. Returns {"url": str, "headers": {name: value the client must send}}."""
        raise NotImplementedError

    @abstractmethod
    def set_read_only(self, app_id: int, read_only: bool) -> Optional[dict[str, Any]]:
        """Make the app's key read-only (or restore readwrite). Spaces grants are
        immutable, so this may replace the key: returns the NEW creds when the key
        changed (caller must persist them), None when nothing changed. Idempotent."""
        raise NotImplementedError

    @abstractmethod
    def rotate_key(self, app_id: int, current: str = "") -> dict[str, Any]:
        """Create a new key with the same grant as `current`, the stored key (an app can have an older one with
        other rights for a while), and return its creds. The OLD key is NOT deleted: persist the new creds, then
        call `revoke_other_keys` (issue #2)."""
        raise NotImplementedError

    @abstractmethod
    def revoke_other_keys(self, app_id: int, keep_access_key: str, wait_seconds: int = 0) -> None:
        """Delete every key of the app except `keep_access_key` (idempotent). Does nothing while that key is
        younger than `wait_seconds`: pods may still be starting with it."""
        raise NotImplementedError

    @abstractmethod
    def delete_key(self, app_id: int, access_key: str) -> None:
        """Delete one key (used to discard a new key whose creds couldn't be persisted)."""
        raise NotImplementedError


@dataclass(frozen=True)
class ImageInfo:
    size_bytes: int
    user: str  # the image config's `User` ("" means the image default, i.e. root)
    digest: str = ""  # manifest digest (sha256:...) of what was inspected (the amd64 manifest of an index)


class RegistryError(Exception):
    """Raised for any registry failure: not found, not public, or a malformed manifest."""


class Registry(ABC):
    """Reads image metadata without pulling the image."""

    @abstractmethod
    def image_size_bytes(self, image_ref: str) -> int:
        """Return the summed compressed layer size (bytes) for `image_ref`.

        Raises RegistryError if the image doesn't exist, isn't public, or the
        registry response can't be parsed.
        """
        raise NotImplementedError

    @abstractmethod
    def inspect(self, image_ref: str) -> ImageInfo:
        """Return size plus the configured `User` (from the image config blob). Same errors as above."""
        raise NotImplementedError

    @abstractmethod
    def resolve_digest(self, image_ref: str) -> str:
        """Cheaply resolve `image_ref` to its manifest digest (amd64 manifest for an index), without
        fetching the image config. Same errors as above."""
        raise NotImplementedError


# ---------------------------------------------------------------- image processing (Kaisen uploads)

@dataclass
class ProcessedImage:
    """What the secret-less image unit hands back: freshly encoded bytes plus facts about them. The API re-checks the
    magic bytes and size before storing and never trusts `mime` on its own."""
    mime: str  # image/png | image/jpeg | image/webp | image/svg+xml
    data: bytes
    width: Optional[int] = None
    height: Optional[int] = None
    notes: list[str] = field(default_factory=list)  # plain-language facts shown to the user ("Metadata removed")


class ImageProcessError(Exception):
    """The image unit refused or could not process the input. `code` is a stable class (unsupported | corrupt | too_big |
    animated | unavailable | busy | timeout); `message` is plain language and safe to show to the user."""

    def __init__(self, code: str, message: str):
        super().__init__(message)
        self.code, self.message = code, message


class ImageProcessor(ABC):
    @abstractmethod
    def process(self, data: bytes, hint: str) -> ProcessedImage:
        """Decode and re-encode (raster) or sanitize (SVG) `data`. `hint` is "raster" or "svg" and only chooses the
        code path; the unit verifies the content itself. Raises ImageProcessError."""


class NotifyError(Exception):
    """A notification could not be delivered. `message` is short, fixed and safe to store and show (never the URL)."""

    def __init__(self, message: str, *, retryable: bool = True):
        super().__init__(message)
        self.message, self.retryable = message, retryable


class Notifier(ABC):
    @abstractmethod
    def post(self, url: str, body: bytes, headers: dict[str, str]) -> int:
        """POST `body` to `url` once and return the HTTP status. Must refuse non-public destinations at connect time,
        follow no redirects, and use a short timeout. Raises NotifyError."""


class FlowSourceError(Exception):
    """Recent network flows could not be read (relay down, timeout, bad reply). `message` is short and safe to log."""


@dataclass(frozen=True)
class FlowRecord:
    """One egress flow from a tenant pod. `dst` is held in memory for counting only and is never stored."""

    namespace: str
    dst: str
    dst_port: int
    verdict: str  # "forwarded" | "dropped"
    at: datetime  # naive UTC
    new_connection: bool = True  # TCP SYN (not SYN-ACK); dropped flows may be any protocol


class FlowSource(ABC):
    @abstractmethod
    def stream(self) -> AsyncIterator[Optional[FlowRecord]]:
        """Follow egress flows live (an async generator). Yields None once when the stream is established and for any
        message that carries nothing to count, and a FlowRecord for each egress flow from a tenant namespace to the
        internet (world identity): new TCP connections (SYN, not replies) and flows dropped by policy. Runs until
        cancelled; raises FlowSourceError when the stream cannot be opened or breaks (or ends)."""

