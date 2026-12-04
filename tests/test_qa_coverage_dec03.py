"""QA coverage pass 2026-12-03: small behaviour gaps in custom domains, Kaisen write-time checks and the model client."""
import json
import types

import httpx
import pytest

from app import config
from app import custom_domains as cd
from app.kaisen import checks, llm
from tests.test_custom_domains_more import _ARdata, fake_dns  # noqa: F401 (fixture)


# --- custom_domains ---------------------------------------------------------------------------------------

def test_normalize_rejects_the_platform_cname_target_when_it_is_outside_the_app_domain(monkeypatch):
    # By default the target is lb.<APP_DOMAIN> (caught by the app-domain rule); a deployment may point it elsewhere.
    monkeypatch.setattr(config, "CUSTOM_DOMAIN_CNAME_TARGET", "edge.platform-lb.example.net")
    with pytest.raises(cd.CustomDomainError, match="platform's own hostname"):
        cd.normalize_host("https://Edge.Platform-LB.example.net/")


def test_dns_aaaa_returns_addresses_empty_on_missing_and_raises_on_servfail(fake_dns):  # noqa: F811
    import dns.exception
    import dns.resolver

    fake_dns.table[("h.example.com", "AAAA")] = [_ARdata("2001:db8::7")]
    assert cd.DnsLookup().aaaa("h.example.com") == {"2001:db8::7"}
    assert cd.DnsLookup().aaaa("nothing.example.com") == set()  # NXDOMAIN
    fake_dns.table[("na.example.com", "AAAA")] = dns.resolver.NoAnswer()
    assert cd.DnsLookup().aaaa("na.example.com") == set()
    fake_dns.table[("slow.example.com", "AAAA")] = dns.exception.Timeout()
    with pytest.raises(cd.CustomDomainError, match="Couldn't read DNS for slow.example.com"):
        cd.DnsLookup().aaaa("slow.example.com")


# --- kaisen/checks ----------------------------------------------------------------------------------------

def test_kaisen_json_start_must_be_a_string():
    out = checks.check("kaisen.json", json.dumps({"runtime": "python", "start": ["python", "app.py"]}))
    assert 'kaisen.json "start" must be a command string' in out
    # a non-string start is reported once, not also as "python requires start"
    assert "requires a \"start\" command" not in out


def test_deeply_nested_json_is_a_warning_not_a_crash(monkeypatch):
    def boom(_s):
        raise RecursionError

    monkeypatch.setattr(checks.json, "loads", boom)
    assert "nested too deeply" in checks.check("data.json", "[[[")
    assert "nested too deeply" in checks.check("public/app.webmanifest", "[[[")


def test_webmanifest_fixture_rejects_invalid_json_with_line_info():
    out = checks.check("app.webmanifest", '{"a": ')
    assert out.startswith("\nWARNING: invalid JSON at line 1")


@pytest.mark.parametrize("pattern", ["(?>a+)+", "(?>a+)"])
def test_regex_guard_walks_atomic_groups(pattern):
    # An atomic group is walked like any other group; a repeat of an unbounded repeat inside it is still refused.
    out = checks.regex_problem(pattern)
    if pattern == "(?>a+)+":
        assert out and "repeat inside a repeat" in out
    else:
        assert out is None


# --- kaisen/llm -------------------------------------------------------------------------------------------

def test_fake_model_client_retrieve_model_mirrors_key_validity():
    assert llm.FakeModelClient().retrieve_model("claude-x") == "claude-x"
    with pytest.raises(llm.ModelError, match="401"):
        llm.FakeModelClient(model_ok=False).retrieve_model("claude-x")


def test_anthropic_stream_timeout_is_not_retried():
    import anthropic

    sleeps = []

    def stream(**kw):
        raise anthropic.APITimeoutError(request=httpx.Request("POST", "https://x"))

    c = llm.AnthropicClient(client=types.SimpleNamespace(messages=types.SimpleNamespace(stream=stream)),
                            sleep=sleeps.append)
    with pytest.raises(llm.ModelTimeout, match="went silent"):
        c.create(model="m", messages=[], effort="low")
    assert sleeps == []


def test_anthropic_client_tolerates_an_uninspectable_stream_callable(monkeypatch):
    def bad_signature(_f):
        raise ValueError("no signature")

    monkeypatch.setattr(llm.inspect, "signature", bad_signature)
    c = llm.AnthropicClient(client=types.SimpleNamespace(messages=types.SimpleNamespace(stream=lambda **k: None)))
    assert c._native_effort is False


@pytest.mark.parametrize("status,message,expect", [
    (400, "Your credit balance is too low", "out of credit"),
    (400, "billing problem", "out of credit"),
    (401, "", "(Anthropic 401)"),
    (418, "teapot", "(Anthropic 418: teapot)"),
])
def test_api_error_text(status, message, expect):
    out = llm.api_error_text(status, message)
    assert expect in out
    if status == 418:
        assert "refused the request" in out


# --- volumes ----------------------------------------------------------------------------------------------

def test_mount_path_length_cap():
    from app import volumes

    with pytest.raises(ValueError, match="255 characters or fewer"):
        volumes.validate_mount_path("/" + "a" * volumes.MOUNT_PATH_MAX)
    assert volumes.validate_mount_path("/" + "a" * (volumes.MOUNT_PATH_MAX - 1)).startswith("/aaa")


def test_volume_request_below_minimum_is_422_and_total_counts_only_live_volumes(monkeypatch, db_session):
    from fastapi import HTTPException

    from app import models, volumes

    monkeypatch.setattr(config, "VOLUMES_ENABLED", True)
    with pytest.raises(HTTPException) as e:
        volumes.apply_request(db_session, types.SimpleNamespace(volume_size_gi=None, volume_mount_path=None, replicas=1),
                              config.OVERRIDE_VOLUME_MIN_GI - 1, "/data")
    assert e.value.status_code == 422 and "at least" in e.value.detail

    assert volumes.total_in_use(db_session) == 0
    u = models.User(email="v@example.com", password_hash="x", status="active")
    db_session.add(u)
    db_session.flush()
    from datetime import datetime, timezone
    for name, size, deleted in (("a", 1, None), ("b", None, None), ("c", 1, datetime.now(timezone.utc))):
        db_session.add(models.App(name=name, hostname=f"{name}.apps.test", image="x:1", port=80, owner_id=u.id, volume_size_gi=size, deleted_at=deleted))
    db_session.commit()
    assert volumes.total_in_use(db_session) == 1  # volume-less and deleted apps are not counted


# --- object-store presign ---------------------------------------------------------------------------------
from tests.test_storage_presign import PUT, _url, admin, aid, ctx, owner  # noqa: E402,F401  (fixtures)


def test_presign_put_refused_when_bucket_is_exactly_at_cap(owner, aid, ctx):
    ctx.store.put_object(aid, "x", config.STORAGE_QUOTA_BYTES)
    r = owner.post(_url(aid), json=PUT)
    assert r.status_code == 409 and "size cap" in r.json()["detail"]
    assert owner.post(_url(aid), json={"method": "GET", "key": "x"}).status_code == 200  # reads stay possible


def test_presign_provider_failure_is_a_generic_502(owner, aid, ctx):
    ctx.store.fail.add("presign")
    r = owner.post(_url(aid), json=PUT)
    assert r.status_code == 502 and "Try again" in r.json()["detail"]
    assert "Traceback" not in r.text


def test_presign_rate_limit_window_slides(owner, aid, monkeypatch):
    from app.routers import usage

    t = [1000.0]
    monkeypatch.setattr(usage.time, "monotonic", lambda: t[0])
    body = {"method": "GET", "key": "k"}
    for _ in range(usage.PRESIGN_PER_MINUTE):
        assert owner.post(_url(aid), json=body).status_code == 200
    assert owner.post(_url(aid), json=body).status_code == 429
    t[0] += 61
    assert owner.post(_url(aid), json=body).status_code == 200  # old hits aged out


def test_presign_reserved_key_prefix_is_refused(owner, aid, monkeypatch):
    from app.routers import usage

    monkeypatch.setattr(usage, "RESERVED_KEY_PREFIXES", ("_platform/",))
    r = owner.post(_url(aid), json={"method": "GET", "key": "_platform/marker"})
    assert r.status_code == 422 and "reserved" in r.text
    assert owner.post(_url(aid), json={"method": "GET", "key": "mine/marker"}).status_code == 200


# --- kaisen worker plumbing ---------------------------------------------------------------------------------
from app.kaisen import watchdog, worker  # noqa: E402
from app.kaisen.models import KaisenRun  # noqa: E402
from tests.kaisen_helpers import Keep  # noqa: E402
from tests.test_kaisen_worker import env, start  # noqa: E402,F401  (env is a fixture)


def test_a_queued_run_of_a_deleted_build_is_stopped_not_executed(env):
    from datetime import datetime, timezone

    from app.kaisen.models import KaisenBuild
    from tests.kaisen_helpers import db

    start(env)
    s = db()
    s.get(KaisenBuild, env.bid).deleted_at = datetime.now(timezone.utc)
    s.commit()
    model = llm.FakeModelClient([])
    from tests.test_kaisen_worker import go
    assert go(model) is True
    assert model.calls == []  # no model spend for a build nobody can see any more
    assert db().query(KaisenRun).filter_by(build_id=env.bid).one().status == "stopped"


def test_worker_survives_failing_sweep_and_recovery(db_session, monkeypatch, tmp_path):
    monkeypatch.setattr(config, "KAISEN_HEARTBEAT_FILE", str(tmp_path / "hb"))

    def boom(_S):
        raise RuntimeError("db down")

    monkeypatch.setattr(watchdog, "sweep", boom)
    w = worker.Worker(S=Keep(db_session))
    assert w.recover() == []
    w.sweep_if_due()  # logs, does not raise
    assert w._last_sweep > 0  # and is throttled afterwards rather than retried every tick


# --- quota: a key swap that cannot be persisted must not leave a live orphan key ----------------------------
from app import models, quota  # noqa: E402
from app.providers.fake import FakeObjectStore  # noqa: E402
from tests.test_usage_errors import APP, _provision  # noqa: E402


def _quota_row(owner, db_session):
    aid = owner.post("/apps", json=APP).json()["id"]
    _provision(db_session, aid)
    return db_session.query(models.AppStorage).filter_by(app_id=aid).one()


def test_failed_commit_after_a_key_swap_discards_the_new_key_and_keeps_the_old(make_client, db_session, monkeypatch):
    admin = make_client()
    from tests.conftest import register_and_login
    register_and_login(admin, "admin@example.com")
    row = _quota_row(admin, db_session)
    store = FakeObjectStore()
    store.create_bucket_and_key(row.app_id)
    old_key = row.access_key
    monkeypatch.setattr(db_session, "commit", lambda: (_ for _ in ()).throw(RuntimeError("db gone")))
    with pytest.raises(RuntimeError):
        quota.apply_storage_state(db_session, row, store, config.STORAGE_QUOTA_BYTES + 1)
    new_key = store.creds[row.app_id]["access_key"]
    assert new_key != old_key and new_key not in store.valid_keys[row.app_id]  # the unpersisted key is revoked
    monkeypatch.undo()
    db_session.expire_all()
    assert db_session.query(models.AppStorage).filter_by(app_id=row.app_id).one().access_key == old_key


def test_failed_commit_and_failed_cleanup_still_raises_the_original_error(make_client, db_session, monkeypatch):
    admin = make_client()
    from tests.conftest import register_and_login
    register_and_login(admin, "admin@example.com")
    row = _quota_row(admin, db_session)
    store = FakeObjectStore()
    store.create_bucket_and_key(row.app_id)
    store.fail.add("delete_key")
    monkeypatch.setattr(db_session, "commit", lambda: (_ for _ in ()).throw(RuntimeError("db gone")))
    with pytest.raises(RuntimeError, match="db gone"):
        quota.apply_storage_state(db_session, row, store, config.STORAGE_QUOTA_BYTES + 1)


# --- moving apps between projects, uptime, registration race ----------------------------------------------
from tests.test_projects_api import _APP, _mk, _user, team  # noqa: E402,F401  (team is a fixture)


def test_move_refuses_a_name_clash_and_an_app_without_a_project(team, db_session):
    _, a, _, _, p = team
    mine = a.post("/apps", json=_APP).json()["id"]
    a.post("/apps", json={**_APP, "project_id": p["id"]})  # same name already lives in the target project
    r = a.post(f"/apps/{mine}/move", json={"project_id": p["id"]})
    assert r.status_code == 409 and "already has an app with this name" in r.json()["detail"]
    assert a.get(f"/apps/{mine}").json()["project_id"] != p["id"]  # nothing moved

    db_session.get(models.App, mine).project_id = None
    db_session.commit()
    r = a.post(f"/apps/{mine}/move", json={"project_id": p["id"]})
    assert r.status_code == 409 and "isn't in a project yet" in r.json()["detail"]


def test_app_detail_survives_a_cluster_read_error(make_client):
    from app.dependencies import get_kube
    from app.main import app as fastapi_app
    from app.providers.fake import FakeKubeProvider

    class Down(FakeKubeProvider):
        def pod_logs(self, *a, **k):
            raise RuntimeError("apiserver unreachable")

    c = make_client()
    from tests.conftest import register_and_login
    register_and_login(c, "up@example.com")
    aid = c.post("/apps", json=_APP).json()["id"]
    fastapi_app.dependency_overrides[get_kube] = lambda: Down()
    try:
        r = c.get(f"/apps/{aid}")
    finally:
        fastapi_app.dependency_overrides.pop(get_kube, None)
    assert r.status_code == 200 and r.json()["uptime_seconds"] is None


def test_first_user_race_loser_becomes_a_pending_user_and_a_double_loss_is_a_duplicate(db_session, monkeypatch):
    from sqlalchemy.exc import IntegrityError

    from app.routers import auth

    real = auth._try_insert
    calls = []

    def flaky(db, email, password, first, terms_accepted=False):
        calls.append(first)
        if first:
            raise IntegrityError("x", {}, Exception("platform_init taken"))
        return real(db, email, password, first, terms_accepted)

    monkeypatch.setattr(auth, "_try_insert", flaky)
    u = auth.create_user(db_session, "late@example.com", "not-the-password-1", first_hint=True)
    assert calls == [True, False] and u.role == "user" and u.status == "pending"  # never a second admin

    def always(db, *a, **k):
        raise IntegrityError("x", {}, Exception("dup"))

    monkeypatch.setattr(auth, "_try_insert", always)
    with pytest.raises(auth.DuplicateEmail):
        auth.create_user(db_session, "late2@example.com", "not-the-password-1", first_hint=True)


# --- reconciler: a broken backup gate must not block deleting an app forever ----------------------------------
from app import backups as backups_mod  # noqa: E402
from app.providers.fake import FakeKubeProvider  # noqa: E402
from app.reconciler import _kube_error_summary  # noqa: E402
from tests.test_backups import _app_with_db, _sweep, user  # noqa: E402,F401  (user is a fixture)


def test_a_failing_final_backup_gate_deletes_the_app_anyway(user, db_session, monkeypatch):
    aid = _app_with_db(user, db_session)
    assert user.delete(f"/apps/{aid}").status_code == 204

    def boom(*a, **k):
        raise RuntimeError("gate broken")

    monkeypatch.setattr(backups_mod, "final_gate", boom)
    _sweep(db_session, FakeKubeProvider())
    app = db_session.get(models.App, aid)
    assert app.status == "deleted" and app.database is None  # torn down; the broken gate did not hold it forever


def test_kube_error_summary_reads_status_message_and_survives_a_garbled_body():
    class Api(Exception):
        status, reason = 422, "Unprocessable Entity"
        body = json.dumps({"message": "spec.replicas invalid"})

    assert _kube_error_summary(Api()) == "422 Unprocessable Entity: spec.replicas invalid"

    class Garbled(Api):
        body = "<html>502</html>"

    assert _kube_error_summary(Garbled()) == "422 Unprocessable Entity: "
    assert _kube_error_summary(ValueError("x")) == "ValueError"
