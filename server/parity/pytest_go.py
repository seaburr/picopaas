"""Run the existing pytest suites against the Go server, for the routes it has.

    server/parity/pytest.sh tests/test_auth.py ...

tests/conftest.py takes its fixtures from here when PICOPAAS_GO=1, which that script sets after
building server/.build/api.

Each test gets its own Go process on the test's own SQLite file; the test keeps its database session, so its setup and
its checks on the rows work unchanged. A `config` value that a test patches is handed to the Go server as the environment
variable of that name (the server restarts, the data stays).

The services around the platform stay the test's own fakes: the Go server calls them over HTTP in this process.

A test is skipped, with the reason, when it can't say anything about the Go server: it calls a route that isn't ported,
patches Python code, or never sends a request. A binary built with -cover writes its coverage to GOCOVERDIR.
"""
import base64
import json
import os
import re
import signal
import subprocess
import tempfile
import threading
import time
from datetime import timezone
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from types import SimpleNamespace

import fastapi.testclient
import httpx
import pytest
from sqlalchemy import create_engine
from sqlalchemy.orm import sessionmaker

from app import config, platform_settings

ROOT = Path(__file__).resolve().parents[2]
SOURCE = (ROOT / "server/internal/httpapi/server.go").read_text()
PORTED = re.findall(r'^\t\{"([A-Z]+)", "([^"]+)", \w+, \w+,', SOURCE, re.M)
KNOWN = [(r["method"], r["path"]) for r in json.loads((ROOT / "server/testdata/routes.json").read_text())]
CONFIG_GO = "".join((ROOT / f"server/internal/config/{f}.go").read_text() for f in ("config", "work", "cluster"))
BINARY = ROOT / "server/.build/api"
_state = None
_tick = None  # what a test gave to worker.tick, while Go does that
BASE = {k: v for k, v in vars(config).items() if k.isupper()}  # before any test patches it


def _match(routes, method, path):
    path = path.split("?")[0]
    def pattern(p):
        return re.sub(r"\{[^}:]*\}", "[^/]+", re.sub(r"\{\w+:path\}", ".*", p))
    return any(m == method and re.fullmatch(pattern(p), path) for m, p in routes)


THREADS = "abandons Python's own thread; TestWorker covers it"
PAGES, GZIP = "the public pages aren't ported yet", "compression isn't ported yet"
COMMIT = "patches SQLAlchemy; TestRotationThatCannotBeStored covers it"
CACHE = "reaches into Python's host cache; TestHosts in pipeline_test.go covers it"
NOT_HERE = {
    "test_auto_redeploy_unchanged_keeps_live_bundle_url": "compares an archive that Go compressed with Python's; TestDeployAgain covers it",
    "test_listing_never_selects_the_blob_column": "reads SQLAlchemy's queries; TestUploadListsLeaveDataAlone covers it",
    "test_late_tool_result_from_an_abandoned_attempt_is_discarded": THREADS,
    "test_threaded_waiter_abandons_a_hung_tool_and_requeues": THREADS,
    "test_threaded_waiter_abandons_when_interrupted_elsewhere": THREADS,
    "test_cached_15s": "sets Python's clock; TestLook covers it",
    "test_background_mode_never_blocks_and_warms": "sets Python's module state; TestLook covers it",
    "test_patch_invalidates_health_cache": "reaches into Python's cache; TestDatabaseServers and TestServerHealth cover it",
    "test_diag_log_read_exceptions_map_to_status[exc0-403]": "Go checks the namespace before it asks the cluster; TestPlatformLogs covers it",
    "test_db_rotation_commit_failure_leaves_mysql_untouched": COMMIT,
    "test_storage_rotation_commit_failure_discards_new_key": COMMIT,
    "test_storage_rotation_commit_and_discard_both_fail_old_key_still_valid": COMMIT,
    "test_a_garbage_content_length_is_a_400": "httpx refuses to send that, and a real server refuses it before the app sees it",
    "test_presign_rate_limit_window_slides": "sets Python's clock; TestLinkLimit covers it",
    "test_suspension_during_an_image_check_stays": "Go refuses the change with a 403 then; TestImageRaces covers it",
    "test_hostname_reservation_race_is_409": "patches SQLAlchemy; TestHostnameTaken covers it",
    "test_released_reserved_label_is_404_not_503": CACHE,
    "test_suspended_lookup_is_cached_then_expires": CACHE,
    "test_suspended_cache_is_bounded": CACHE,
    "test_unhandled_error_hides_sql_paths_and_exception_text": "adds a crashing route to the Python app; TestDatabaseFailures covers it",
    "test_host_header_port_and_case_are_normalised": PAGES,
    "test_apex_non_get_redirects_and_landing_missing_falls_through": PAGES,
    "test_apex_serves_landing_and_privacy": PAGES,
    "test_off_is_todays_behaviour": PAGES,
    "test_landing_json_ld_parses_after_templating": PAGES,
    "test_on_landing_and_privacy_are_indexable_with_canonical": PAGES,
    "test_global_invalid_counter_still_counts": "Go keeps these counts in memory for up to 5 seconds; the ratelimit package's own test covers them",
    "test_hashed_asset_immutable_and_gzip": GZIP,
    "test_index_html_no_cache_vary_merged_and_gzip": GZIP,
    "test_spa_html_is_no_cache_and_vary": GZIP,
    "test_brotli_preferred_when_accepted_and_cached": GZIP,
    "test_brotli_falls_back_to_gzip_and_respects_q0": GZIP,
}


class Go:
    """One test's server."""

    def __init__(self, dbfile, session):
        self.db, self.session = dbfile, session
        self.proc, self.env, self.requests, self.stale = None, None, 0, False
        self.static = str(ROOT / "static")
        self.config, self.base = config, BASE

    def wanted_env(self):
        out = {k: v for k, v in os.environ.items() if k not in ("FERNET_KEY", "SECRET_KEY")}  # a test may have changed them
        for k, was in self.base.items():
            v = getattr(self.config, k, was)
            if v is was or v == was:
                continue
            if f'"{k}"' not in CONFIG_GO:
                pytest.skip(f"go: config.{k} isn't an environment variable of the Go server")
            out[k] = ("1" if v else "0") if isinstance(v, bool) else ",".join(v) if isinstance(v, (tuple, list)) else str(v)
        return out

    def ensure(self):
        env = self.wanted_env()
        if self.proc and env == self.env and not self.stale:
            return
        self.stop()
        full = {"RATE_LIMIT_ENABLED": "1" if self.base["RATE_LIMIT_ENABLED"] else "0", **env, "ENVIRONMENT": "dev",
                "DATABASE_URL": f"sqlite:///{self.db}", "FAKE_SERVICES": FAKES,
                "FAKE_PLATFORM_DB": "mysql" if self.config.DATABASE_URL.startswith("mysql") else ""}
        # The server picks the port and says which. If we picked one, a server of another worker could take it first.
        log = Path(f"{self.db}.log")
        with log.open("w") as f:
            self.proc = subprocess.Popen([str(BINARY), "-addr", "127.0.0.1:0", "-static", self.static], env=full, stdout=subprocess.DEVNULL, stderr=f)
        self.env, self.stale = env, False
        for _ in range(2000):
            if m := re.search(r"listening.* addr=127\.0\.0\.1:(\d+)", log.read_text()):
                self.port = int(m[1])
                return
            if self.proc.poll() is not None:
                break
            time.sleep(0.01)
        raise RuntimeError("the Go server did not start: " + log.read_text())

    def stop(self):
        if self.proc:
            self.proc.send_signal(signal.SIGTERM)
            self.proc.wait(timeout=20)
            self.proc = None


def _utc(t):
    return t and (t if t.tzinfo else t.replace(tzinfo=timezone.utc)).isoformat()


def _pod(i):
    return {"Name": i.name, "Created": _utc(i.created_at), "Started": _utc(i.started_at), "Phase": i.phase, "Ready": i.ready, "Current": i.current}


def _creds(c):
    return c and {"Endpoint": c.get("endpoint"), "Region": c.get("region"), "Bucket": c.get("bucket"), "KeyID": c["access_key"], "Secret": c["secret_key"]}


def _registry():
    from app.providers.fake import FakeRegistry
    return FakeRegistry(default_size_bytes=10 << 20)


def _outside(app, service, method, args):
    """A call to GitHub or the model. An error with words for people comes back as those, any other as a service that fails."""
    from app.kaisen.github import GitHubError
    from app.kaisen.llm import ModelError, ModelTimeout
    from app.routers import kaisen
    of = kaisen.get_github_factory if service == "github" else kaisen.get_model_factory
    given = _tick and (_tick.gh_fn if service == "github" else _tick.model_fn)
    try:
        fake = (given or app.dependency_overrides[of]())(args.pop(0))  # without a stand-in nothing is asked
        if method == "push":
            c = args[0]
            files = [(f["Path"], base64.b64decode(f["Data"] or "")) for f in c["Files"]]
            r = fake.push(c["Repo"], [(p, d if p.startswith("uploads/") else d.decode()) for p, d in files], c["Slug"], c["Branch"] or None, c["Message"], c["OpenPR"])
            return {"URL": r.url, "PR": r.pr_url or "", "Seeded": r.seeded}
        if method == "create":
            r = fake.create(**json.loads(args[0]))
            u = r.usage
            return {"Content": json.dumps(r.content), "Stop": r.stop_reason, "Usage": {
                "In": u.get("input_tokens", 0), "Out": u.get("output_tokens", 0), "CacheWrite": u.get("cache_creation_input_tokens", 0),
                "CacheRead": u.get("cache_read_input_tokens", 0), "Searches": u.get("web_search_requests", 0)}}
        return {"Said": getattr(fake, method)(*args)}
    except GitHubError as e:
        return {"Refused": str(e), "Code": e.code, "Status": e.status or 0}
    except ModelError as e:
        return {"Refused": str(e)}
    except ModelTimeout:
        return {"Silent": True}


def _worker(service, method, args):
    """A call of Go's worker to what the test gave to worker.tick."""
    rt = _tick.runtime
    if service == "worker":
        return _tick.sleep(*args) if method == "sleep" else {"Wait": _tick.wait_s}
    if service == "index":
        r = _tick.package_index.latest_versions([{"ecosystem": args[0], "name": args[1]}])[0]
        return {"Status": r["status"], "Latest": r.get("latest") or "", "Published": r.get("published") or "", "Fits": bool(r.get("compatible")), "Newest": r.get("latest_compatible") or ""}
    if method == "status":
        status, host = rt.status(*args)
        return {"Status": status, "Host": host}
    if method == "probe":
        code, to = rt.probe_ex(*args) if hasattr(rt, "probe_ex") else (rt.probe(*args), "")
        return {"Code": code or 0, "Location": to}
    if method == "request":
        verb, url, body, headers, most = args
        r = rt.request(verb, url, None if body is None else base64.b64decode(body), headers, most)
        return r and {"Status": r[0], "Header": {k: v if isinstance(v, list) else [v] for k, v in r[1].items()}, "Body": base64.b64encode(r[2]).decode()}
    return rt.logs(*args) or ""


def _tick_go(S, lease, *, model_fn=None, gh_fn=None, registry_factory=None, runtime=None, wait_s=0, clock=None, sleep=lambda n: None, threaded=False, poll_s=None, package_index=None):
    """worker.tick, done by Go."""
    global _tick
    from app.kaisen import worker
    if type(lease) is not worker.Lease or threaded:
        pytest.skip("go: a lease or a thread of the test's own")
    _tick = SimpleNamespace(model_fn=model_fn, gh_fn=gh_fn, registry_factory=registry_factory, runtime=runtime, wait_s=wait_s, sleep=sleep, package_index=package_index)
    try:
        return _work("step")
    finally:
        _tick = None


def _work(job):
    _state.session.commit()
    _state.ensure()
    _state.requests += 1
    r = httpx.post(f"http://127.0.0.1:{_state.port}/_worker/{job}", timeout=120)
    assert r.status_code == 200, r.text
    _state.session.expire_all()
    return r.text == "true"


def _ask(service, method, args):
    """One call of the Go server (internal/servicetest/remote.go), answered by what the test put in place of the service."""
    from app import dependencies
    from app.main import app
    from app.providers.base import ImageProcessError
    from app.routers import apps, backups, kaisen_uploads
    known = {"images": kaisen_uploads.get_image_processor, "runner": backups.get_backup_runner, "notifier": dependencies.get_notifier, "resolver": dependencies.get_notify_resolver, "kube": dependencies.get_kube, "checker": dependencies.get_db_server_checker, "registry": dependencies.get_registry, "store": apps.get_object_store}
    of = known.get(service, apps.get_mysql_admin_factory)
    if service in ("worker", "runtime", "index"):
        return _worker(service, method, args)
    fake = app.dependency_overrides.get(of, _registry if service == "registry" else of)()
    if service == "registry" and _tick and _tick.registry_factory:
        fake = _tick.registry_factory()
    if service in ("mysql", "pg"):
        fake = fake(SimpleNamespace(engine=service, id=0))
        if method == "freeze":
            app_id, password, locked = args
            r = fake.set_read_only(app_id, True, password or None, **({"hard": locked} if service == "pg" else {}))
            return {"Listed": r["listed"], "Killed": r["killed"], "Failed": r["failed"], "ListFailed": r["list_error"], "Path": r.get("path", "")}
    if service in ("github", "model"):
        return _outside(app, service, method, args)
    if service == "images":
        try:
            r = fake.process(base64.b64decode(args[0]), args[1])
        except ImageProcessError as e:
            return {"Code": e.code, "Text": e.message}
        return {"MIME": r.mime, "Data": base64.b64encode(r.data).decode(), "Width": r.width, "Height": r.height, "Notes": r.notes}
    if method == "resolve":
        return fake(args[0])
    if service == "checker":
        return fake.check(**args[0])
    if method == "post":
        return fake.post(args[0], args[1].encode(), args[2])
    if method == "delete_key":
        return fake.delete_key(next((a for a, keys in fake.valid_keys.items() if args[0] in keys), 0), args[0])
    r = getattr(fake, method)(*args)
    if method == "server_health":
        return {"Connected": r["threads_connected"], "Running": r["threads_running"], "MostConnected": r["max_used_connections"], "MaxConnections": r["max_connections"],
                "DataBytes": r["data_size_bytes"], "UptimeSeconds": r.get("uptime_seconds")}
    if method == "list_jobs":
        return [{"Name": j["name"], "Kind": j["kind"], "Ref": j["ref_id"], "Created": _utc(j["created_at"]), "Started": _utc(j["started_at"]), "Finished": _utc(j["finished_at"]),
                 "Phase": j["phase"], "Reason": j["reason"], "ExitCode": j["exit_code"]} for j in r]
    if method == "list_cronjobs":
        return [{"Name": j["name"], "Ref": j["ref_id"], "Suspend": j["suspend"]} for j in r]
    if method == "get_used_limits":
        return r and {"CPUM": r.get("cpu_m", 0), "MemMi": r.get("mem_mi", 0), "EphemeralMi": r.get("ephemeral_mi", 0), "Pods": r.get("pods", 0)}
    if method == "pod_infos":
        return [_pod(i) for i in r]
    if method == "platform_pods":
        return [{k.capitalize(): v for k, v in p.items()} for p in r]
    if method == "pod_logs":
        return {"Pod": r.pod, "Lines": r.lines, "Note": r.note, "Pods": [_pod(i) for i in r.pod_info],
                "Sections": [{"Pod": x.pod, "Lines": x.lines, "Note": x.note, "Restarts": x.restarts} for x in r.sections]}
    if method == "pod_events":
        return [{**e, "at": _utc(e.get("at"))} for e in r]
    if method == "inspect":
        return {"Size": r.size_bytes, "User": r.user, "Digest": r.digest}
    if method == "usage":
        return {"Size": r["size_bytes"], "Objects": r["objects"], "Top": [{"Name": p["prefix"], "Size": p["size_bytes"], "Objects": p["objects"]} for p in r["top_prefixes"]]}
    if service == "store" and method in ("rotate_key", "set_read_only"):
        return _creds(r)
    return r if method in ("job_logs", "platform_log", "resolve_digest", "db_size_bytes", "bucket_size_bytes", "delete_objects", "presign", "presign_export", "cluster_snapshot") else None


class Fakes(BaseHTTPRequestHandler):
    def do_POST(self):
        q = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        try:
            out = {"result": _ask(q["service"], q["method"], q["args"])}
        except Exception as e:  # noqa: BLE001 - whatever a fake raises is a service that fails
            out = {"unknown": True} if q["service"] == "kube" and isinstance(e, LookupError) else {"error": f"{type(e).__name__}: {e}"}
        _state.session.commit()  # a fake may change rows, as another process would; left open, that locks SQLite
        body = json.dumps(out).encode()
        self.send_response(200)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *a):
        pass


_server = ThreadingHTTPServer(("127.0.0.1", 0), Fakes)
threading.Thread(target=_server.serve_forever, daemon=True).start()
FAKES = f"http://127.0.0.1:{_server.server_port}"


class Transport(httpx.BaseTransport):
    def __init__(self, go):
        self.go, self.inner = go, httpx.HTTPTransport()

    def handle_request(self, request):
        method, path = request.method, request.url.raw_path.decode()
        probe = "GET" if method == "HEAD" else method
        if not _match(PORTED, probe, path) and _match(KNOWN, probe, path):
            pytest.skip(f"go: {method} {re.sub('[0-9]+', 'N', path.split('?')[0])} isn't ported yet")
        self.go.session.commit()  # the app used to share this session, so it saw uncommitted rows
        self.go.ensure()
        self.go.requests += 1
        host = request.headers.get("host")
        url = request.url.copy_with(scheme="http", host="127.0.0.1", port=self.go.port)
        sent = [(k, v.strip()) for k, v in request.headers.raw]  # servers ignore the padding; httpx refuses to send it
        out = httpx.Request(method, url, headers=sent, content=request.read())
        out.headers["host"] = host
        resp = self.inner.handle_request(out)
        body = b"".join(resp.iter_raw())
        self.go.session.expire_all()
        platform_settings._cache.clear()  # the request may have changed settings, and here that's another process
        headers = [(k, v) for k, v in resp.headers.multi_items() if k != "transfer-encoding"]
        return httpx.Response(resp.status_code, headers=headers, content=body, request=request)


RealTestClient = fastapi.testclient.TestClient


class GoClient(httpx.Client):
    def __init__(self, app, base_url="http://testserver", **kw):
        self.app = app
        super().__init__(transport=Transport(_state), base_url=base_url, headers=kw.get("headers"), cookies=kw.get("cookies"),
                         follow_redirects=kw.get("follow_redirects", True))


def own_client(app, base_url="http://testserver", **kw):
    """For tests that build a TestClient themselves; one for another app, such as Kaisen's foundation, stays as it is."""
    from app.main import app as platform
    if app is not platform or _state is None:
        return RealTestClient(app, base_url=base_url, **kw)
    return GoClient(app, base_url, **kw)


fastapi.testclient.TestClient = own_client


@pytest.fixture()
def db_session():
    global _state
    from app.db import Base
    with tempfile.TemporaryDirectory() as d:
        engine = create_engine(f"sqlite:///{d}/t.db", connect_args={"check_same_thread": False, "timeout": 10})
        Base.metadata.create_all(engine)
        session = sessionmaker(autocommit=False, autoflush=False, bind=engine)()
        _state = Go(f"{d}/t.db", session)
        try:
            yield session
        finally:
            _state.stop()
            _state = None
            session.close()
            engine.dispose()


@pytest.fixture()
def make_client(db_session):
    from app.db import get_db
    from app.dependencies import get_db_server_checker
    from app.main import app
    from app.providers.fake import FakeDbServerChecker
    clients = []

    def _db():
        yield db_session

    app.dependency_overrides[get_db_server_checker] = lambda: FakeDbServerChecker()
    app.dependency_overrides[get_db] = _db  # some helpers in conftest reach the session through this

    def make():
        c = GoClient(app)
        clients.append(c)
        return c

    yield make
    for c in clients:
        c.close()
    app.dependency_overrides.clear()


@pytest.fixture()
def client(make_client):
    return make_client()


@pytest.fixture()
def monkeypatch(monkeypatch):
    """Only `config` values and dictionaries of the test itself can be patched in another process."""
    real = monkeypatch.setattr

    def setattr_(target, name, *a, **kw):
        owner = target if isinstance(target, str) else f"{getattr(target, '__name__', '')} {getattr(target, '__module__', '')} {type(target).__module__}"
        if getattr(target, "__name__", "") == "app.main" and name in ("_STATIC_DIR", "_INDEX_HTML") and _state:
            path = Path(a[0])
            _state.static, _state.stale = str(path.parent if name == "_INDEX_HTML" else path), True
            return None
        if name == "routes":  # the test mounts its folder on the Python app; the Go server got it above
            return None
        if target is not config and re.search(r"(^| )app\.(?!providers\.fake)", owner):
            pytest.skip(f"go: patches Python code ({getattr(target, '__name__', target)}.{name if a else ''})")
        return real(target, name, *a, **kw)

    monkeypatch.setattr = setattr_
    yield monkeypatch
    monkeypatch.setattr = real


@pytest.fixture(autouse=True)
def _go_settings_cache(request):
    """Tests that write settings rows drop Python's cache; do the same for the Go server's."""
    if why := NOT_HERE.get(request.node.name) or NOT_HERE.get(request.node.name.split("[")[0]):
        pytest.skip(f"go: {why}")
    real = platform_settings.invalidate

    def invalidate():
        real()
        if _state:
            _state.stale = True

    platform_settings.invalidate = invalidate
    from app.kaisen import worker
    worker.tick = _tick_go
    yield
    platform_settings.invalidate = real


@pytest.hookimpl(hookwrapper=True)
def pytest_runtest_call(item):
    global _state
    out = yield
    if out.excinfo is None and (_state is None or "db_session" not in item.fixturenames or not _state.requests):
        out.force_exception(pytest.skip.Exception("go: sends no request", _use_item_location=True))

