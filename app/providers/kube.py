"""Real `KubeProvider` using the official `kubernetes` client.

Config: in-cluster service account first, falling back to the local kubeconfig.
`apply` is server-side apply (fieldManager "picopaas", conflicts forced) through
the dynamic client so any kind (incl. CRDs) works with no per-kind code.
"""
from __future__ import annotations

import logging
import time
from collections import OrderedDict
from datetime import datetime, timedelta, timezone
from typing import Any, Optional

from app import config as app_config
from app.providers.base import FINISHED_PHASES, KubeProvider, is_platform_namespace, PodInfo, PodLogs, PodSection, mark_current, select_log_pods

log = logging.getLogger(__name__)

FIELD_MANAGER = "picopaas"
# Container waiting reasons that mean the app will not come up without a change -> short codes the reconciler
# turns into human messages (app/reconciler.py STATUS_MESSAGES).
ERROR_CODES = {
    "ImagePullBackOff": "image_pull",
    "ErrImagePull": "image_pull",
    "CrashLoopBackOff": "crash_loop",
    "CreateContainerConfigError": "config",
}
APP_CONTAINER = "app"
MAX_LOG_LINE = 2000
PREVIOUS_TAIL = 50
MAX_LOG_PODS = 10  # pods read per request (admin replica ceiling is lower; this bounds API calls)


def _load_config() -> None:
    from kubernetes import config

    try:
        config.load_incluster_config()
    except config.ConfigException:
        config.load_kube_config()


def _default_dynamic_client() -> Any:
    from kubernetes import client, dynamic

    _load_config()
    return dynamic.DynamicClient(client.ApiClient())


def parse_cpu_m(q: Any) -> int:
    """Kubernetes CPU quantity ("250m", "1", "1000000n") -> millicores (int)."""
    from kubernetes.utils import parse_quantity

    return int(round(parse_quantity(str(q)) * 1000))


def parse_mem_mi(q: Any) -> int:
    """Kubernetes memory quantity ("512Mi", "1Gi", "123456Ki") -> whole MiB (int, floored)."""
    from kubernetes.utils import parse_quantity

    return int(parse_quantity(str(q)) // (1024 * 1024))


def _sum_requests(pod: dict[str, Any]) -> tuple[int, int]:
    cpu = mem = 0
    for c in (pod.get("spec") or {}).get("containers") or []:
        res = c.get("resources") or {}
        req = res.get("requests") or res.get("limits") or {}  # k8s defaults requests to limits
        if req.get("cpu"):
            cpu += parse_cpu_m(req["cpu"])
        if req.get("memory"):
            mem += parse_mem_mi(req["memory"])
    return cpu, mem


def _parse_ts(value: Any) -> datetime | None:
    if not value:
        return None
    try:
        dt = value if isinstance(value, datetime) else datetime.fromisoformat(str(value).replace("Z", "+00:00"))
    except ValueError:
        return None
    return dt.astimezone(timezone.utc).replace(tzinfo=None) if dt.tzinfo else dt


def pod_events(pod: dict[str, Any]) -> list[dict[str, Any]]:
    """What a pod tells us about restarts: an eviction, an OOM-killed or a crashed (non-zero exit) container.
    Keys are stable across sweeps (pod uid + restartCount/finishedAt), so a consumer can dedupe on them."""
    meta = pod.get("metadata") or {}
    st = pod.get("status") or {}
    uid = meta.get("uid") or meta.get("name") or "?"
    events: list[dict[str, Any]] = []
    if st.get("reason") == "Evicted":
        at = None
        for cond in st.get("conditions") or []:
            if cond.get("type") == "DisruptionTarget":
                at = _parse_ts(cond.get("lastTransitionTime"))
        at = at or _parse_ts(st.get("startTime")) or _parse_ts(meta.get("creationTimestamp")) or datetime.utcnow()
        kind = "disk" if "ephemeral" in (st.get("message") or "").lower() else "evicted"
        return [{"key": f"{uid}:evicted", "at": at, "kind": kind, "exit_code": None}]
    for cs in st.get("containerStatuses") or []:
        term = (cs.get("lastState") or {}).get("terminated") or {}
        if not term:
            continue
        code = term.get("exitCode")
        finished = term.get("finishedAt")
        at = _parse_ts(finished) or datetime.utcnow()
        key = f"{uid}:{cs.get('restartCount') or 0}:{finished or ''}"
        if term.get("reason") == "OOMKilled":
            events.append({"key": f"{key}:oom", "at": at, "kind": "oom", "exit_code": code})
        elif code not in (None, 0):
            events.append({"key": f"{key}:crashed", "at": at, "kind": "crashed", "exit_code": code})
    return events


def _as_dict(obj: Any) -> dict[str, Any]:
    return obj if isinstance(obj, dict) else obj.to_dict()


def _aware_ts(v: Any) -> datetime | None:
    if v is None or v == "":
        return None
    if isinstance(v, str):
        try:
            v = datetime.fromisoformat(v.replace("Z", "+00:00"))
        except ValueError:
            return None
    if v.tzinfo is None:
        v = v.replace(tzinfo=timezone.utc)
    return v.astimezone(timezone.utc)


JOB_LABEL = "picopaas.io/job"


def _app_namespace(namespace: str) -> None:
    if not namespace.startswith("app-"):  # callers derive the name from the app id, never from user input
        raise ValueError("not an app namespace")


def _ref_id(obj: dict[str, Any]) -> int | None:
    try:
        return int(((obj.get("metadata") or {}).get("labels") or {}).get("picopaas.io/job-id"))
    except (TypeError, ValueError):
        return None


def _terminated_state(pod: dict[str, Any]) -> tuple[Optional[int], Optional[str]]:
    """(exit code, reason) of the app container's terminated state in a Job pod, or (None, None)."""
    for cs in (pod.get("status") or {}).get("containerStatuses") or []:
        if cs.get("name") != APP_CONTAINER:
            continue
        term = (cs.get("state") or {}).get("terminated") or (cs.get("lastState") or {}).get("terminated")
        if term:
            code = term.get("exitCode")
            return (code if isinstance(code, int) else None), term.get("reason")
    return None, None


def _job_summary(job: dict[str, Any]) -> dict[str, Any]:
    meta, st = job.get("metadata") or {}, job.get("status") or {}
    conds = {c.get("type"): c for c in st.get("conditions") or [] if str(c.get("status")) == "True"}
    if "Complete" in conds or (st.get("succeeded") or 0) > 0:
        phase, reason = "succeeded", None
    elif "Failed" in conds:
        phase, reason = "failed", conds["Failed"].get("reason") or "Failed"
    elif (st.get("active") or 0) > 0:
        phase, reason = "running", None
    else:
        phase, reason = "pending", None
    return {
        "name": meta.get("name"), "kind": (meta.get("labels") or {}).get(JOB_LABEL), "ref_id": _ref_id(job),
        "created_at": _aware_ts(meta.get("creationTimestamp")), "started_at": _aware_ts(st.get("startTime")),
        "finished_at": _aware_ts(st.get("completionTime") or (conds.get("Failed") or {}).get("lastTransitionTime")),
        "phase": phase, "reason": reason,
    }


def _is_backup_pod(pod: dict[str, Any]) -> bool:
    """A platform backup Job pod that runs in the app's namespace (volume backups). It is not the app: it must not drive the
    app's status, appear in its pod picker / logs / events, or be addressable by pod name through the tenant-facing log API."""
    labels = (pod.get("metadata") or {}).get("labels") or {}
    return "picopaas.io/backup" in labels or "picopaas.io/job" in labels  # cron / one-off run pods are not the app either


def _app_pods(items: list[dict[str, Any]]) -> list[dict[str, Any]]:
    return [p for p in items if not _is_backup_pod(p)]


def _current_revision_pods(items: list[dict[str, Any]]) -> list[dict[str, Any]]:
    """Pods that can say something about the app's current state: not terminating, and (when pods carry a
    pod-template-hash) only the newest rollout's pods, i.e. those of the newest-created live pod. A crashed pod of an
    older revision (or one being replaced) must not keep the app in 'error' once a newer rollout is healthy; a failing
    newest revision still shows because its own pods are the newest."""
    live = [p for p in items if not (p.get("metadata") or {}).get("deletionTimestamp")]
    if not live:
        return items
    def stamp(p: dict[str, Any]) -> str:
        meta = p.get("metadata") or {}
        return str(meta.get("creationTimestamp") or meta.get("creation_timestamp") or "")
    h = lambda p: ((p.get("metadata") or {}).get("labels") or {}).get("pod-template-hash")  # noqa: E731
    newest = max(live, key=stamp)
    if not h(newest):
        return live
    return [p for p in live if h(p) == h(newest)]


def _pod_info(pod: dict[str, Any]) -> PodInfo:
    meta = pod.get("metadata") or {}
    st = pod.get("status") or {}
    conds = {c.get("type"): c.get("status") for c in st.get("conditions") or []}
    cs = (st.get("containerStatuses") or st.get("container_statuses") or [{}])[0] or {}
    running = (cs.get("state") or {}).get("running") or {}
    created = _aware_ts(meta.get("creationTimestamp") or meta.get("creation_timestamp"))
    started = _aware_ts(running.get("startedAt") or running.get("started_at")) \
        or (_aware_ts(st.get("startTime") or st.get("start_time")) if st.get("phase") == "Running" else None) or created
    return PodInfo(
        name=meta.get("name"), created_at=created, started_at=started,
        phase=st.get("phase"), ready=conds.get("Ready") == "True",
        terminating=bool(meta.get("deletionTimestamp") or meta.get("deletion_timestamp")),
        rollout=(meta.get("labels") or {}).get("pod-template-hash"),
    )


class KubeClientProvider(KubeProvider):
    def __init__(self, dynamic_client: Any | None = None, core_api: Any | None = None) -> None:
        self._dyn = dynamic_client
        self._core = core_api

    @property
    def core(self) -> Any:
        if self._core is None:
            from kubernetes import client

            _load_config()
            self._core = client.CoreV1Api()
        return self._core

    @property
    def dyn(self) -> Any:
        if self._dyn is None:
            self._dyn = _default_dynamic_client()
        return self._dyn

    def apply(self, manifests: list[dict[str, Any]]) -> None:
        # Namespaces first so namespaced objects can land (callers also flatten in apply order).
        ordered = sorted(manifests, key=lambda m: m.get("kind") != "Namespace")
        for m in ordered:
            resource = self.dyn.resources.get(api_version=m["apiVersion"], kind=m["kind"])
            meta = m["metadata"]
            self.dyn.server_side_apply(
                resource,
                body=m,
                name=meta["name"],
                namespace=meta.get("namespace"),
                force_conflicts=True,
                field_manager=FIELD_MANAGER,
            )

    def delete_namespace(self, namespace: str) -> None:
        from kubernetes.dynamic.exceptions import NotFoundError

        resource = self.dyn.resources.get(api_version="v1", kind="Namespace")
        try:
            resource.delete(name=namespace)
        except NotFoundError:
            pass

    def delete_ingress(self, namespace: str, name: str) -> None:
        from kubernetes.dynamic.exceptions import NotFoundError

        resource = self.dyn.resources.get(api_version="networking.k8s.io/v1", kind="Ingress")
        try:
            resource.delete(name=name, namespace=namespace)
        except NotFoundError:
            pass

    def delete_network_policy(self, namespace: str, name: str) -> None:
        from kubernetes.dynamic.exceptions import NotFoundError

        resource = self.dyn.resources.get(api_version="networking.k8s.io/v1", kind="NetworkPolicy")
        try:
            resource.delete(name=name, namespace=namespace)
        except NotFoundError:
            pass

    def delete_secret(self, namespace: str, name: str) -> None:
        from kubernetes.dynamic.exceptions import NotFoundError

        resource = self.dyn.resources.get(api_version="v1", kind="Secret")
        try:
            resource.delete(name=name, namespace=namespace)
        except NotFoundError:
            pass

    # --- cron jobs and one-off runs (labels picopaas.io/job=cron|run, picopaas.io/job-id) -------------------------
    def list_cronjobs(self, namespace: str) -> list[dict[str, Any]]:
        _app_namespace(namespace)
        res = self.dyn.resources.get(api_version="batch/v1", kind="CronJob")
        items = _as_dict(res.get(namespace=namespace, label_selector=JOB_LABEL)).get("items", [])
        return [{"name": i["metadata"]["name"], "ref_id": _ref_id(i), "suspend": bool((i.get("spec") or {}).get("suspend"))}
                for i in items]

    def delete_cronjob(self, namespace: str, name: str) -> None:
        self._delete_batch(namespace, "CronJob", name)

    def delete_job(self, namespace: str, name: str) -> None:
        self._delete_batch(namespace, "Job", name)

    def _delete_batch(self, namespace: str, kind: str, name: str) -> None:
        from kubernetes.dynamic.exceptions import NotFoundError

        _app_namespace(namespace)
        resource = self.dyn.resources.get(api_version="batch/v1", kind=kind)
        try:
            resource.delete(name=name, namespace=namespace, body={"propagationPolicy": "Background"})
        except NotFoundError:
            pass

    def list_jobs(self, namespace: str) -> list[dict[str, Any]]:
        _app_namespace(namespace)
        res = self.dyn.resources.get(api_version="batch/v1", kind="Job")
        items = _as_dict(res.get(namespace=namespace, label_selector=JOB_LABEL)).get("items", [])
        out = [_job_summary(i) for i in items]
        if any(j["phase"] == "failed" for j in out):  # one pod list, only when something failed (pods get/list is granted)
            pods = _as_dict(self.dyn.resources.get(api_version="v1", kind="Pod").get(
                namespace=namespace, label_selector=JOB_LABEL)).get("items", [])
            by_job: dict[str, tuple[Optional[int], Optional[str]]] = {}
            for p in pods:
                code, why = _terminated_state(p)
                if code is not None:
                    by_job[((p.get("metadata") or {}).get("labels") or {}).get("job-name", "")] = (code, why)
            for j in out:
                if j["phase"] == "failed" and j["name"] in by_job:
                    code, why = by_job[j["name"]]
                    j["exit_code"] = code
                    j["reason"] = why if why == "OOMKilled" else f"exit code {code}"
        return sorted(out, key=lambda j: j["created_at"] or datetime.min.replace(tzinfo=timezone.utc), reverse=True)

    def job_logs(self, namespace: str, job: str, tail: int) -> list[str]:
        _app_namespace(namespace)
        pods = _as_dict(self.dyn.resources.get(api_version="v1", kind="Pod").get(
            namespace=namespace, label_selector=f"job-name={job}")).get("items", [])
        if not pods:
            jobs = _as_dict(self.dyn.resources.get(api_version="batch/v1", kind="Job").get(
                namespace=namespace, label_selector=JOB_LABEL)).get("items", [])
            if not any(j["metadata"]["name"] == job for j in jobs):
                raise LookupError(job)
            return []
        pods.sort(key=lambda p: (p.get("metadata") or {}).get("creationTimestamp") or "")
        name = pods[-1]["metadata"]["name"]
        try:
            text = self.core.read_namespaced_pod_log(name=name, namespace=namespace, container=APP_CONTAINER, tail_lines=tail)
        except Exception as exc:  # noqa: BLE001 - container not started yet
            log.info("job log read failed (%s): %s", name, type(exc).__name__)
            return []
        return [ln[:MAX_LOG_LINE] for ln in (text or "").splitlines()]

    def volume_phase(self, namespace: str, name: str) -> str | None:
        from kubernetes.dynamic.exceptions import NotFoundError

        resource = self.dyn.resources.get(api_version="v1", kind="PersistentVolumeClaim")
        try:
            pvc = _as_dict(resource.get(name=name, namespace=namespace))
        except NotFoundError:
            return None
        return (pvc.get("status") or {}).get("phase")

    def list_app_namespaces(self) -> set[str]:
        resource = self.dyn.resources.get(api_version="v1", kind="Namespace")
        res = _as_dict(resource.get(label_selector="picopaas.io/app-id"))
        return {i["metadata"]["name"] for i in res.get("items", [])}

    def get_status(self, namespace: str) -> str:
        """'running' | 'deploying' | 'error: <code>' (codes: image_pull, crash_loop, oom, config, root_image,
        quota, replica_failure; the reconciler maps them to human text)."""
        pods = self.dyn.resources.get(api_version="v1", kind="Pod").get(namespace=namespace)
        items = _app_pods(_as_dict(pods).get("items", []))
        # Evicted pods linger as Failed; once a replacement is serving they are history, not an error.
        serving = any(
            (p.get("status") or {}).get("phase") == "Running"
            and any(c.get("ready") for c in (p.get("status") or {}).get("containerStatuses") or [])
            for p in items
        )
        for pod in _current_revision_pods(items):
            code = self._pod_error(pod)
            if code == "disk" and serving:
                continue
            if code:
                return f"error: {code}"

        deployments = self.dyn.resources.get(api_version="apps/v1", kind="Deployment").get(namespace=namespace)
        items = _as_dict(deployments).get("items", [])
        if not items:
            return "deploying"
        dep = items[0]
        st = dep.get("status") or {}
        # The Deployment controller copies a ReplicaSet's FailedCreate (e.g. "exceeded quota") here. With an old
        # pod still ready this would otherwise look like a rollout that is merely slow.
        for cond in st.get("conditions") or []:
            if cond.get("type") == "ReplicaFailure" and str(cond.get("status")) == "True":
                return "error: quota" if "exceeded quota" in (cond.get("message") or "") else "error: replica_failure"
        ready = st.get("readyReplicas") or 0
        want = (dep.get("spec") or {}).get("replicas", 1)
        # A rollout in flight (or stuck) is "deploying", never "running":
        # the ready old pod would otherwise mask the new spec not being live.
        meta = dep.get("metadata") or {}
        if (st.get("observedGeneration") or 0) < meta.get("generation", 0):
            return "deploying"
        if (st.get("updatedReplicas") or 0) < want:
            return "deploying"
        # old pods still counted: the new pod is not the only one serving yet
        if (st.get("replicas") or 0) > (st.get("updatedReplicas") or 0):
            return "deploying"
        return "running" if ready >= 1 else "deploying"

    def get_used_limits(self, namespace: str) -> dict[str, int] | None:
        """Sum of container limits of the pods that count against the ResourceQuota (non-terminal pods): exactly
        what the quota admission compares against. None when there are none."""
        pods = _as_dict(self.dyn.resources.get(api_version="v1", kind="Pod").get(namespace=namespace)).get("items", [])
        cpu = mem = eph = npods = 0
        found = False
        for pod in pods:
            if (pod.get("status") or {}).get("phase") in ("Succeeded", "Failed"):
                continue
            npods += 1  # Terminating pods still count against the `pods` quota until they are gone
            found = True
            for c in (pod.get("spec") or {}).get("containers") or []:
                lim = (c.get("resources") or {}).get("limits") or {}
                if lim.get("cpu"):
                    cpu += parse_cpu_m(lim["cpu"])
                    found = True
                if lim.get("memory"):
                    mem += parse_mem_mi(lim["memory"])
                    found = True
                if lim.get("ephemeral-storage"):
                    eph += parse_mem_mi(lim["ephemeral-storage"])
                    found = True
        return {"cpu_limit_m": cpu, "mem_limit_mi": mem, "ephemeral_limit_mi": eph, "pods": npods} if found else None

    def app_pod_events(self) -> dict[str, list[dict[str, Any]]]:
        """One cluster-wide pod list per call; only app namespaces are looked at."""
        pods = _as_dict(self.dyn.resources.get(api_version="v1", kind="Pod").get()).get("items", [])
        out: dict[str, list[dict[str, Any]]] = {}
        for pod in pods:
            ns = (pod.get("metadata") or {}).get("namespace") or ""
            if ns.startswith("app-") and not _is_backup_pod(pod):
                out.setdefault(ns, []).extend(pod_events(pod))
        return out

    def pending_hint(self, namespace: str) -> str:
        pods = _app_pods(_as_dict(self.dyn.resources.get(api_version="v1", kind="Pod").get(namespace=namespace)).get("items", []))
        hint = "none"
        for pod in pods:
            st = pod.get("status") or {}
            if st.get("phase") == "Running":
                return "not_ready"
            hint = "waiting"
        return hint

    @staticmethod
    def _created(pod: dict[str, Any]) -> str:
        meta = pod.get("metadata") or {}
        return str(meta.get("creationTimestamp") or meta.get("creation_timestamp") or "")

    def _listed_pods(self, namespace: str) -> list[dict[str, Any]]:
        """The app pods of a namespace, reused for app_config.LOGS_POD_LIST_TTL_S (bounded LRU, per process). Only the
        listing/selection is cached; the log lines are read fresh every time."""
        now = time.monotonic()
        cache = self.__dict__.setdefault("_pod_list_cache", OrderedDict())
        hit = cache.get(namespace)
        if hit and now - hit[0] < app_config.LOGS_POD_LIST_TTL_S:
            cache.move_to_end(namespace)
            return hit[1]
        pods = _app_pods(_as_dict(self.dyn.resources.get(api_version="v1", kind="Pod").get(namespace=namespace)).get("items", []))
        cache[namespace] = (now, pods)
        cache.move_to_end(namespace)
        while len(cache) > app_config.LOGS_POD_LIST_MAX_ENTRIES:
            cache.popitem(last=False)
        return pods

    def pod_infos(self, namespace: str) -> list[PodInfo]:
        """Pod metadata from the cached pod listing; reads no log lines (used for uptime on GET /apps/{id})."""
        if not namespace.startswith("app-"):
            raise ValueError("not an app namespace")
        pods = self._listed_pods(namespace)
        pods = [p for p in pods if not (p.get("metadata") or {}).get("deletionTimestamp")] or pods
        return select_log_pods(mark_current([_pod_info(p) for p in pods]))[:MAX_LOG_PODS]

    def pod_logs(self, namespace: str, tail: int, pod: str | None = None) -> PodLogs:
        # Only ever app namespaces (app-<id>); callers derive the name from the app id, never from user input.
        if not namespace.startswith("app-"):
            raise ValueError("not an app namespace")
        try:
            return self._pod_logs(namespace, tail, pod)
        except LookupError:  # maybe a pod newer than the cached listing: list again once, then give up
            if namespace not in self.__dict__.get("_pod_list_cache", {}):
                raise
            self.__dict__["_pod_list_cache"].pop(namespace, None)
            return self._pod_logs(namespace, tail, pod)

    def _pod_logs(self, namespace: str, tail: int, pod: str | None) -> PodLogs:
        pods = self._listed_pods(namespace)
        pods = [p for p in pods if not (p.get("metadata") or {}).get("deletionTimestamp")] or pods
        if not pods:
            return PodLogs(pod=None, lines=[], note="No running pod yet.")
        by_name = {p["metadata"]["name"]: p for p in pods}
        # Live pods only (current first); a finished/Evicted pod shows up only when nothing live exists.
        info = select_log_pods(mark_current([_pod_info(p) for p in pods]))[:MAX_LOG_PODS]
        names = [i.name for i in info]
        pods = [by_name[n] for n in names]
        if pod is not None:
            if pod not in names:  # only names we just listed are ever passed to the log API
                raise LookupError(pod)
            pods = [p for p in pods if p["metadata"]["name"] == pod]
        return PodLogs.from_sections([self._pod_section(namespace, p, tail) for p in pods], names, pod_info=info)

    def delete_finished_pods(self, older_than: timedelta) -> int:
        """Delete Succeeded/Failed pods (Evicted pods are Failed and the kubelet only GCs them past
        terminated-pod-gc-threshold, default 12500) finished more than `older_than` ago. App namespaces only."""
        pods = _as_dict(self.dyn.resources.get(api_version="v1", kind="Pod").get()).get("items", [])
        cutoff = datetime.now(timezone.utc) - older_than
        res = self.dyn.resources.get(api_version="v1", kind="Pod")
        n = 0
        for pod in pods:
            meta, st = pod.get("metadata") or {}, pod.get("status") or {}
            ns = meta.get("namespace") or ""
            if not ns.startswith("app-") or st.get("phase") not in FINISHED_PHASES or not meta.get("name"):
                continue
            ends = [_aware_ts((((c.get("state") or {}).get("terminated")) or {}).get("finishedAt"))
                    for c in st.get("containerStatuses") or []]
            ended = max((e for e in ends if e), default=None) or _aware_ts(st.get("startTime")) \
                or _aware_ts(meta.get("creationTimestamp"))
            if ended is None or ended > cutoff:
                continue
            try:
                res.delete(name=meta["name"], namespace=ns)
                n += 1
            except Exception as exc:  # noqa: BLE001 - already gone / forbidden: try again next sweep
                log.warning("delete finished pod %s/%s failed: %s", ns, meta["name"], type(exc).__name__)
        return n

    def pod_events(self, namespace: str, pod: str) -> list[dict[str, Any]]:
        if not namespace.startswith("app-"):
            raise ValueError("not an app namespace")
        pods = _app_pods(_as_dict(self.dyn.resources.get(api_version="v1", kind="Pod").get(namespace=namespace)).get("items", []))
        if pod not in [(p.get("metadata") or {}).get("name") for p in pods]:
            raise LookupError(pod)
        evs = self.core.list_namespaced_event(namespace=namespace, field_selector=f"involvedObject.name={pod}").items
        out = []
        for e in evs:
            d = _as_dict(e)
            io = d.get("involved_object") or d.get("involvedObject") or {}
            if io.get("name") != pod:
                continue
            at = (d.get("last_timestamp") or d.get("lastTimestamp") or d.get("event_time") or d.get("eventTime")
                  or (d.get("metadata") or {}).get("creation_timestamp"))
            out.append({"at": _aware_ts(at), "type": d.get("type") or "", "reason": d.get("reason") or "",
                        "count": int(d.get("count") or 1), "message": d.get("message") or ""})
        out.sort(key=lambda x: x["at"].timestamp() if x["at"] else 0.0)
        return out

    def _pod_section(self, namespace: str, pod: dict[str, Any], tail: int) -> PodSection:
        name = pod["metadata"]["name"]
        cstat = ((pod.get("status") or {}).get("containerStatuses") or [{}])[0]
        restarts = int(cstat.get("restartCount") or 0)

        def read(previous: bool, n: int) -> list[str] | None:
            try:
                text = self.core.read_namespaced_pod_log(
                    name=name, namespace=namespace, container=APP_CONTAINER, tail_lines=n, previous=previous
                )
            except Exception as exc:  # noqa: BLE001 - container still creating / no previous container
                log.info("pod log read failed (%s, previous=%s): %s", name, previous, type(exc).__name__)
                return None
            return [ln[:MAX_LOG_LINE] for ln in (text or "").splitlines()]

        current = read(False, tail)
        lines: list[str] = []
        if restarts > 0:
            prev = read(True, min(tail, PREVIOUS_TAIL))
            if prev:
                lines += [f"--- previous container (before restart #{restarts}), last {len(prev)} lines ---", *prev,
                          "--- current container ---"]
        note = None
        if current is None:
            note = "The container hasn't started yet, so there are no logs."
        else:
            lines += current
            if not current and len(lines) == 0:
                note = "The container hasn't printed anything yet."
        return PodSection(pod=name, lines=lines, note=note, restarts=restarts)

    def platform_pods(self) -> list[dict[str, Any]]:
        out = []
        for pod in _as_dict(self.dyn.resources.get(api_version="v1", kind="Pod").get()).get("items", []):
            meta, st = pod.get("metadata") or {}, pod.get("status") or {}
            if not is_platform_namespace(meta.get("namespace")) or not meta.get("name"):
                continue
            cs = st.get("containerStatuses") or []
            out.append({"namespace": meta["namespace"], "name": meta["name"], "phase": st.get("phase") or "Unknown",
                        "ready": bool(cs) and all(c.get("ready") for c in cs),
                        "restarts": sum(int(c.get("restartCount") or 0) for c in cs),
                        "containers": [c["name"] for c in (pod.get("spec") or {}).get("containers") or [] if c.get("name")]})
        return sorted(out, key=lambda p: (p["namespace"], p["name"]))

    def platform_log(self, namespace: str, pod: str, container: str, tail: int, since_seconds: int | None = None,
                     previous: bool = False) -> list[str]:
        if not is_platform_namespace(namespace):
            raise ValueError("not a platform namespace")
        match = [p for p in self.platform_pods() if p["namespace"] == namespace and p["name"] == pod
                 and container in p["containers"]]  # only names we just listed reach the log API
        if not match:
            raise LookupError(pod)
        kw: dict[str, Any] = {"tail_lines": tail, "previous": previous, "limit_bytes": 8 * 1024 * 1024}
        if since_seconds:
            kw["since_seconds"] = since_seconds
        text = self.core.read_namespaced_pod_log(name=pod, namespace=namespace, container=container, **kw)
        return [ln[:MAX_LOG_LINE] for ln in (text or "").splitlines()]

    def pod_network_totals(self) -> dict[str, tuple[int, int]]:
        """Per-app-namespace rx/tx from each node's kubelet /stats/summary (https://<node InternalIP>:10250, the platform
        ServiceAccount token; the kubelet authorizes it as `get nodes/stats`, NOT nodes/proxy). Any unreadable node raises."""
        import httpx
        from kubernetes import client

        _load_config()
        token_path = "/var/run/secrets/kubernetes.io/serviceaccount/token"
        ca_path = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"
        with open(token_path, encoding="utf-8") as fh:
            token = fh.read().strip()
        verify: Any = ca_path if app_config.ABUSE_KUBELET_TLS_VERIFY else False
        ips = []
        for n in client.CoreV1Api().list_node().items:
            addrs = {a.type: a.address for a in (n.status.addresses or [])}
            ips.append(addrs.get("InternalIP") or addrs.get("ExternalIP"))
        totals: dict[str, list[int]] = {}
        with httpx.Client(verify=verify, timeout=app_config.ABUSE_KUBELET_TIMEOUT_S,
                          headers={"Authorization": f"Bearer {token}"}) as http:
            for ip in ips:
                if not ip:
                    raise RuntimeError("node without an address")
                r = http.get(f"https://{ip}:{app_config.ABUSE_KUBELET_PORT}/stats/summary")
                r.raise_for_status()
                for pod in r.json().get("pods") or []:
                    ns = (pod.get("podRef") or {}).get("namespace") or ""
                    if not ns.startswith("app-"):
                        continue
                    net = pod.get("network") or {}
                    ifaces = net.get("interfaces") or [net]
                    t = totals.setdefault(ns, [0, 0])
                    t[0] += sum(int(i.get("rxBytes") or 0) for i in ifaces)
                    t[1] += sum(int(i.get("txBytes") or 0) for i in ifaces)
        return {ns: (v[0], v[1]) for ns, v in totals.items()}

    def cluster_snapshot(self) -> dict[str, Any]:
        """Nodes + non-terminated pods (+ metrics.k8s.io usage when available). Read-only, resources only."""
        import datetime as dt

        from kubernetes import client

        _load_config()
        core = client.CoreV1Api()
        errors: list[str] = []
        node_items = [_as_dict(n) for n in core.list_node().items]
        pod_items = [
            p for p in (_as_dict(x) for x in core.list_pod_for_all_namespaces().items)
            if (p.get("status") or {}).get("phase") not in ("Succeeded", "Failed")
        ]

        node_use: dict[str, dict[str, Any]] = {}
        pod_use: dict[tuple[str, str], dict[str, Any]] = {}
        metrics_ok = True
        try:
            co = client.CustomObjectsApi()
            for item in co.list_cluster_custom_object("metrics.k8s.io", "v1beta1", "nodes").get("items", []):
                node_use[item["metadata"]["name"]] = item.get("usage") or {}
            for item in co.list_cluster_custom_object("metrics.k8s.io", "v1beta1", "pods").get("items", []):
                cpu = mem = 0
                for c in item.get("containers") or []:
                    u = c.get("usage") or {}
                    cpu += parse_cpu_m(u.get("cpu") or "0")
                    mem += parse_mem_mi(u.get("memory") or "0")
                pod_use[(item["metadata"]["namespace"], item["metadata"]["name"])] = {"cpu": cpu, "mem": mem}
        except Exception as exc:  # noqa: BLE001 - metrics API missing/forbidden must not break the dashboard
            metrics_ok = False
            node_use, pod_use = {}, {}
            errors.append(f"metrics.k8s.io unavailable ({type(exc).__name__})")

        now = dt.datetime.now(dt.timezone.utc)
        reqs: dict[str, list[int]] = {}
        counts: dict[str, int] = {}
        pods_out = []
        for p in pod_items:
            meta, st = p.get("metadata") or {}, p.get("status") or {}
            node = (p.get("spec") or {}).get("node_name") or (p.get("spec") or {}).get("nodeName") or ""
            cpu_r, mem_r = _sum_requests(p)
            r = reqs.setdefault(node, [0, 0])
            r[0] += cpu_r
            r[1] += mem_r
            counts[node] = counts.get(node, 0) + 1
            cstat = st.get("container_statuses") or st.get("containerStatuses") or []
            use = pod_use.get((meta.get("namespace"), meta.get("name")))
            pods_out.append({
                "name": meta.get("name"), "namespace": meta.get("namespace"), "node": node,
                "phase": st.get("phase"),
                "ready": bool(cstat) and all(c.get("ready") for c in cstat),
                "restarts": sum(int(c.get("restart_count", c.get("restartCount", 0)) or 0) for c in cstat),
                "cpu_used_m": use["cpu"] if use else None, "mem_used_mi": use["mem"] if use else None,
            })

        nodes_out = []
        for n in node_items:
            meta, st = n.get("metadata") or {}, n.get("status") or {}
            name = meta.get("name")
            cap, alloc = st.get("capacity") or {}, st.get("allocatable") or {}
            created = meta.get("creation_timestamp") or meta.get("creationTimestamp")
            if isinstance(created, str):
                created = dt.datetime.fromisoformat(created.replace("Z", "+00:00"))
            use = node_use.get(name)
            nodes_out.append({
                "name": name,
                "ready": any(c.get("type") == "Ready" and c.get("status") == "True" for c in st.get("conditions") or []),
                "age_s": int((now - created).total_seconds()) if created else 0,
                "cpu_capacity_m": parse_cpu_m(cap.get("cpu", "0")),
                "cpu_allocatable_m": parse_cpu_m(alloc.get("cpu", "0")),
                "cpu_requested_m": reqs.get(name, [0, 0])[0],
                "cpu_used_m": parse_cpu_m(use["cpu"]) if use and use.get("cpu") else None,
                "mem_capacity_mi": parse_mem_mi(cap.get("memory", "0")),
                "mem_allocatable_mi": parse_mem_mi(alloc.get("memory", "0")),
                "mem_requested_mi": reqs.get(name, [0, 0])[1],
                "mem_used_mi": parse_mem_mi(use["memory"]) if use and use.get("memory") else None,
                "pods": counts.get(name, 0),
                "pods_capacity": int(alloc.get("pods") or cap.get("pods") or 0),
                "disk_capacity_mi": parse_mem_mi(cap["ephemeral-storage"]) if cap.get("ephemeral-storage") else None,
                "disk_allocatable_mi": parse_mem_mi(alloc["ephemeral-storage"]) if alloc.get("ephemeral-storage") else None,
                "conditions": {
                    t: any(c.get("type") == t and c.get("status") == "True" for c in st.get("conditions") or [])
                    for t in ("DiskPressure", "MemoryPressure", "PIDPressure")
                },
            })
        return {"nodes": nodes_out, "pods": pods_out, "metrics_available": metrics_ok, "errors": errors}

    @staticmethod
    def _pod_error(pod: dict[str, Any]) -> str | None:
        pst = pod.get("status") or {}
        if pst.get("reason") == "Evicted" and "ephemeral" in (pst.get("message") or "").lower():
            return "disk"
        statuses = pst.get("containerStatuses") or []
        for cs in statuses:
            state = cs.get("state") or {}
            waiting = state.get("waiting") or {}
            reason = waiting.get("reason")
            last = (cs.get("lastState") or {}).get("terminated") or {}
            if (state.get("terminated") or {}).get("reason") == "OOMKilled" or (
                reason == "CrashLoopBackOff" and last.get("reason") == "OOMKilled"
            ):
                return "oom"
            if reason in ERROR_CODES:
                msg = waiting.get("message") or ""
                if reason == "CreateContainerConfigError" and "runAsNonRoot" in msg:
                    return "root_image"
                return ERROR_CODES[reason]
        return None


# Alias used by app/scheduler.py.
KubeClient = KubeClientProvider
