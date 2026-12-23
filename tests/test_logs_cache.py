"""GET /apps/{id}/logs never hangs on Kubernetes (hard timeout, stale/partial flags, bounded fallback cache) and
the wiring route never touches Kubernetes at all."""
import threading
import time

import pytest

from app import config, log_fetch
from app.dependencies import get_kube
from app.main import app as fastapi_app
from app.providers.base import PodLogs
from app.providers.fake import FakeKubeProvider
from tests.conftest import register_and_login

APP = {"name": "demo", "image": "ghcr.io/example/demo:1.0", "port": 8080, "env": []}


class SlowKube(FakeKubeProvider):
    """pod_logs waits on `gate` (when set) and can fail on demand; every call is counted."""

    def __init__(self):
        super().__init__()
        self.gate: threading.Event | None = None
        self.fail = False
        self.calls = 0

    def pod_logs(self, namespace, tail, pod=None):
        self.calls += 1
        if self.fail:
            raise RuntimeError("boom")
        if self.gate is not None:
            self.gate.wait(5)
        return super().pod_logs(namespace, tail, pod)


@pytest.fixture()
def kube():
    k = SlowKube()
    fastapi_app.dependency_overrides[get_kube] = lambda: k
    yield k


@pytest.fixture()
def owner(make_client, kube):
    c = make_client()
    register_and_login(c, "owner@example.com")
    return c


@pytest.fixture()
def stranger(make_client, owner):
    c = make_client()
    register_and_login(c, "stranger@example.com")
    return c


@pytest.fixture()
def fast_timeout(monkeypatch):
    monkeypatch.setattr(config, "LOGS_READ_TIMEOUT_S", 0.2)


def _app(owner, kube):
    aid = owner.post("/apps", json=APP).json()["id"]
    kube.logs[f"app-{aid}"] = PodLogs(pod="web-a", lines=["hello"], pods=["web-a"])
    return aid


def test_fresh_read_is_not_stale(owner, kube):
    aid = _app(owner, kube)
    body = owner.get(f"/apps/{aid}/logs").json()
    assert body["lines"] == ["hello"] and body["stale"] is False and body["partial"] is False and body["as_of"]
    kube.logs[f"app-{aid}"] = PodLogs(pod="web-a", lines=["hello", "again"], pods=["web-a"])
    assert owner.get(f"/apps/{aid}/logs").json()["lines"] == ["hello", "again"]  # always read fresh
    assert kube.calls == 2


def test_timeout_serves_last_good_read_as_stale(owner, kube, fast_timeout):
    aid = _app(owner, kube)
    assert owner.get(f"/apps/{aid}/logs").status_code == 200
    kube.gate = threading.Event()
    t0 = time.monotonic()
    body = owner.get(f"/apps/{aid}/logs").json()
    kube.gate.set()
    assert time.monotonic() - t0 < 2
    assert body["stale"] is True and body["lines"] == ["hello"] and body["as_of"] and body["note"]


def test_timeout_with_nothing_cached_is_partial(owner, kube, fast_timeout):
    aid = _app(owner, kube)
    kube.gate = threading.Event()
    body = owner.get(f"/apps/{aid}/logs").json()
    kube.gate.set()
    assert body["partial"] is True and body["lines"] == [] and body["stale"] is False


def test_slow_read_finishing_later_refreshes_the_fallback(owner, kube, fast_timeout):
    aid = _app(owner, kube)
    kube.gate = threading.Event()
    assert owner.get(f"/apps/{aid}/logs").json()["partial"] is True
    kube.gate.set()
    for _ in range(50):
        if log_fetch.stats()[0]:
            break
        time.sleep(0.05)
    kube.fail = True
    body = owner.get(f"/apps/{aid}/logs").json()
    assert body["stale"] is True and body["lines"] == ["hello"]


def test_kube_error_falls_back_without_leaking_the_error(owner, kube):
    aid = _app(owner, kube)
    owner.get(f"/apps/{aid}/logs")
    kube.fail = True
    body = owner.get(f"/apps/{aid}/logs").json()
    assert body["stale"] is True and "boom" not in str(body)


def test_other_tenant_gets_404_even_when_cache_is_warm(owner, stranger, kube):
    aid = _app(owner, kube)
    assert owner.get(f"/apps/{aid}/logs").status_code == 200
    kube.fail = True
    calls = kube.calls
    assert stranger.get(f"/apps/{aid}/logs").status_code == 404
    assert kube.calls == calls
    assert make_anonymous(stranger).get(f"/apps/{aid}/logs").status_code == 401


def make_anonymous(c):
    c.cookies.clear()
    return c


def test_unknown_pod_still_404(owner, kube):
    aid = _app(owner, kube)
    kube.pod_lines[f"app-{aid}"] = {"web-a": ["a"]}
    assert owner.get(f"/apps/{aid}/logs?pod=nope").status_code == 404


def test_fallback_cache_is_bounded(monkeypatch):
    monkeypatch.setattr(config, "LOGS_FALLBACK_MAX_ENTRIES", 3)
    for i in range(10):
        log_fetch._store((f"app-{i}", 200, None), PodLogs(pod="p", lines=["x"]))
    assert log_fetch.stats()[0] == 3
    assert log_fetch._fallback(("app-9", 200, None)) is not None and log_fetch._fallback(("app-0", 200, None)) is None
    monkeypatch.setattr(config, "LOGS_FALLBACK_MAX_ENTRIES", 100)
    monkeypatch.setattr(config, "LOGS_FALLBACK_MAX_BYTES", 1000)
    log_fetch.clear()
    log_fetch._store(("app-1", 1, None), PodLogs(pod="p", lines=["y" * 2000]))  # one entry over the byte cap: not kept
    for i in range(5):
        log_fetch._store((f"app-{i}", 2, None), PodLogs(pod="p", lines=["z" * 300]))
    n, size = log_fetch.stats()
    assert size <= 1000 and n < 5


def test_fallback_expires(monkeypatch):
    log_fetch._store(("app-1", 200, None), PodLogs(pod="p", lines=["x"]))
    monkeypatch.setattr(config, "LOGS_FALLBACK_MAX_AGE_S", -1)
    assert log_fetch._fallback(("app-1", 200, None)) is None and log_fetch.stats() == (0, 0)


def test_wiring_makes_no_kubernetes_call(owner, kube, monkeypatch):
    aid = _app(owner, kube)

    def forbidden(self, name):
        raise AssertionError(f"wiring touched kube.{name}")
    for name in ("pod_logs", "get_used_limits", "pending_hint", "pod_events", "app_pod_events"):
        monkeypatch.setattr(SlowKube, name, lambda *a, _n=name, **k: forbidden(None, _n))
    assert owner.get(f"/apps/{aid}/wiring").status_code == 200


def _real_pod(name):
    return {"metadata": {"name": name, "namespace": "app-7", "creationTimestamp": "2026-01-01T00:00:00Z", "labels": {"app": "app-7"}},
            "status": {"phase": "Running", "containerStatuses": [{"name": "app", "ready": True, "restartCount": 0}]}}


def test_real_provider_reuses_pod_listing_and_relists_for_unknown_pod(monkeypatch):
    from tests import test_kube_provider as tk
    from app.providers import kube as kube_mod
    from app.providers.kube import KubeClientProvider

    monkeypatch.setattr(kube_mod, "_app_pods", lambda items: items)
    dyn = tk._dyn(pods=[_real_pod("web-a")])
    p = KubeClientProvider(dyn)
    p._core = type("C", (), {"read_namespaced_pod_log": staticmethod(lambda **k: "line")})()
    pod_get = dyn.resources.get("v1", "Pod").get
    p.pod_logs("app-7", 10)
    p.pod_logs("app-7", 10)
    assert pod_get.call_count == 1  # second read reused the listing
    with pytest.raises(LookupError):
        p.pod_logs("app-7", 10, "web-new")
    assert pod_get.call_count == 2  # unknown pod: listed again once before giving up
    monkeypatch.setattr(config, "LOGS_POD_LIST_TTL_S", 0)
    p.pod_logs("app-7", 10)
    assert pod_get.call_count == 3


def test_full_queue_serves_fallback_immediately(owner, kube, monkeypatch):
    aid = _app(owner, kube)
    assert owner.get(f"/apps/{aid}/logs").status_code == 200
    monkeypatch.setattr(log_fetch, "_inflight", threading.BoundedSemaphore(1))
    kube.gate = threading.Event()
    log_fetch._inflight.acquire()  # simulate one slow read already in flight
    calls = kube.calls
    t0 = time.monotonic()
    body = owner.get(f"/apps/{aid}/logs").json()
    kube.gate.set()
    assert time.monotonic() - t0 < 1
    assert kube.calls == calls and body["stale"] is True and body["lines"] == ["hello"]


def test_inflight_slot_released_after_read(owner, kube, monkeypatch):
    sem = threading.BoundedSemaphore(1)
    monkeypatch.setattr(log_fetch, "_inflight", sem)
    aid = _app(owner, kube)
    for _ in range(3):
        assert owner.get(f"/apps/{aid}/logs").json()["stale"] is False
