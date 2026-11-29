"""Coverage and edge cases for the 2026-11-29 wave: owner restore, Kaisen browser errors, wiring API, runtime reporter.

Real register/login flow throughout; infra through the fakes. Dates that meet real-clock code are built from the real
clock, never from fixed dates."""
import functools
import http.client
import http.server
import importlib.util
import json
import threading
from datetime import timedelta
from pathlib import Path

import pytest

from app import backups, config, models
from app.kaisen import browsererrors, deploy as dm
from app.kaisen.models import KaisenBuild
from tests.conftest import utcnow_naive
from tests.kaisen_helpers import app_env, db
from tests.test_backups import APP, _ghost_like, admin, dl, on, other, runner, user  # noqa: F401
from tests.test_kaisen_api import _add_files, _deploy, _new_build, fakes, team  # noqa: F401

TOKEN_ENV = config.KAISEN_BROWSER_ERRORS_TOKEN_ENV


# ===================================================================================================
# owner restore: enqueue_owner_restore edge cases
# ===================================================================================================

def _app(db_session, aid):
    db_session.expire_all()
    return db_session.get(models.App, aid)


def _refusal(db_session, aid, run, now=None):
    with pytest.raises(backups.RestoreRefused) as e:
        backups.enqueue_owner_restore(db_session, _app(db_session, aid), db_session.get(models.BackupRun, run), now)
    return e.value


def test_direct_refusals_suspended_foreign_and_missing_resources(dl, user, db_session):
    aid, run_db, run_bk = dl
    app = _app(db_session, aid)
    app.status = "suspended"
    db_session.commit()
    assert _refusal(db_session, aid, run_db).status == 403
    app.status = "running"
    db_session.commit()
    # a run of another app is "not found", not a hint that it exists
    other_aid = _ghost_like(user, db_session, "elsewhere")
    foreign = models.BackupRun(app_id=other_aid, kind="db", trigger="scheduled", status="succeeded", snapshot_id="f00f00f0",
                               created_at=utcnow_naive())
    db_session.add(foreign)
    db_session.commit()
    assert _refusal(db_session, aid, foreign.id).status == 404
    # being deleted is a 409; a run without a snapshot is a plain refusal
    db_session.get(models.BackupRun, run_db).status = "deleting"
    db_session.commit()
    assert _refusal(db_session, aid, run_db).status == 409
    db_session.get(models.BackupRun, run_db).status = "succeeded"
    db_session.get(models.BackupRun, run_db).snapshot_id = None
    db_session.commit()
    assert _refusal(db_session, aid, run_db).status == 422
    # no database / no storage / bucket over quota
    db_session.get(models.BackupRun, run_db).snapshot_id = "d0d0d0d0"
    db_session.delete(app.database)
    db_session.commit()
    assert "no database" in str(_refusal(db_session, aid, run_db))
    app = _app(db_session, aid)
    app.storage.over_quota = True
    db_session.commit()
    assert "over its quota" in str(_refusal(db_session, aid, run_bk))
    db_session.delete(_app(db_session, aid).storage)
    db_session.commit()
    assert "no blob storage" in str(_refusal(db_session, aid, run_bk))
    assert db_session.query(models.BackupRun).filter_by(trigger="restore").count() == 0


def test_platform_storage_full_refuses_with_nothing_queued(dl, user, db_session, monkeypatch):
    aid, run_db, _ = dl
    monkeypatch.setattr(backups, "total_cap_bytes", lambda s: 0)
    r = user.post(f"/apps/{aid}/backups/{run_db}/restore", json={"confirm": "devlog"})
    assert r.status_code == 409 and r.json()["detail"] == backups.PLATFORM_FULL_MSG
    assert db_session.query(models.BackupRun).filter_by(trigger="restore").count() == 0
    assert db_session.query(models.BackupRun).filter_by(trigger="manual").count() == 0  # no orphan safety backup either


def _old_restores(db_session, aid, run_db, ages_h):
    now = utcnow_naive()
    for h in ages_h:
        db_session.add(models.BackupRun(app_id=aid, kind="db", trigger="restore", status="succeeded", source_run_id=run_db,
                                        created_at=now - timedelta(hours=h)))
    db_session.commit()
    return now


def test_rate_limit_window_edges_and_retry_after(dl, user, db_session, monkeypatch):
    aid, run_db, _ = dl
    monkeypatch.setattr(config, "OWNER_RESTORES_PER_DAY", 1)
    now = _old_restores(db_session, aid, run_db, [23.5])
    e = _refusal(db_session, aid, run_db, now)
    assert e.status == 429 and "1 time per day" in str(e)  # singular wording
    assert 29 * 60 <= e.retry_after <= 30 * 60 + 2  # the oldest restore leaves the window in ~30 minutes
    # exactly 24 h old is outside the window (strictly newer than now-24h counts)
    for row in db_session.query(models.BackupRun).filter_by(trigger="restore"):
        row.created_at = now - backups.OWNER_RESTORE_WINDOW
    db_session.commit()
    run, safety = backups.enqueue_owner_restore(db_session, _app(db_session, aid), db_session.get(models.BackupRun, run_db), now)
    assert run.trigger == "restore" and safety.trigger == "manual" and run.set_id == safety.set_id


def test_rate_limit_counts_failed_restores_and_other_apps_do_not_count(dl, user, db_session, monkeypatch):
    aid, run_db, _ = dl
    monkeypatch.setattr(config, "OWNER_RESTORES_PER_DAY", 2)
    other_aid = _ghost_like(user, db_session, "elsewhere")
    now = utcnow_naive()
    db_session.add(models.BackupRun(app_id=other_aid, kind="db", trigger="restore", status="succeeded", created_at=now))
    db_session.add(models.BackupRun(app_id=other_aid, kind="db", trigger="restore", status="succeeded", created_at=now))
    db_session.add(models.BackupRun(app_id=aid, kind="db", trigger="restore", status="failed", created_at=now - timedelta(hours=2)))
    db_session.commit()
    assert len(backups.owner_restores_in_window(db_session, aid, now)) == 1
    assert user.post(f"/apps/{aid}/backups/{run_db}/restore", json={"confirm": "devlog"}).status_code == 202  # 2nd of 2
    # the first one's safety/active run blocks with 409 before the limit is reached; finish it to reach the limit
    for r in db_session.query(models.BackupRun).filter(models.BackupRun.app_id == aid, models.BackupRun.status == "queued"):
        r.status = "succeeded"
    db_session.commit()
    r = user.post(f"/apps/{aid}/backups/{run_db}/restore", json={"confirm": "devlog"})
    assert r.status_code == 429 and "Retry-After" in r.headers


def _queue(user, db_session, aid, run_db):
    body = user.post(f"/apps/{aid}/backups/{run_db}/restore", json={"confirm": "devlog"}).json()
    return db_session.get(models.BackupRun, body["id"]), db_session.get(models.BackupRun, body["safety_run_id"])


def test_restore_failed_when_safety_backup_vanishes_and_nothing_changes(dl, user, db_session, runner):
    aid, run_db, _ = dl
    run, safety = _queue(user, db_session, aid, run_db)
    db_session.delete(safety)
    db_session.commit()
    backups.tick(db_session, runner, utcnow_naive())
    db_session.expire_all()
    run = db_session.get(models.BackupRun, run.id)
    assert run.status == "failed" and "safety backup" in run.error and "nothing was restored" in run.error
    assert [s for s in runner.started if s.env["MODE"] == "restore"] == []
    # the source backup and the app's own data are untouched
    assert db_session.get(models.BackupRun, run_db).status == "succeeded"
    assert _app(db_session, aid).database is not None


def test_restore_waits_while_safety_backup_is_running(dl, user, db_session, runner):
    aid, run_db, _ = dl
    run, safety = _queue(user, db_session, aid, run_db)
    for _ in range(3):
        backups.tick(db_session, runner, utcnow_naive())
    db_session.expire_all()
    assert db_session.get(models.BackupRun, safety.id).status == "running"
    assert db_session.get(models.BackupRun, run.id).status == "queued"
    assert all(s.env["MODE"] != "restore" for s in runner.started)


def test_queued_restore_fails_when_app_or_project_suspended_meanwhile(dl, user, db_session, runner):
    aid, run_db, _ = dl
    run, safety = _queue(user, db_session, aid, run_db)
    now = utcnow_naive()
    app = _app(db_session, aid)
    run = db_session.get(models.BackupRun, run.id)
    app.status = "suspended"
    db_session.commit()
    with pytest.raises(ValueError, match="suspended after this restore was queued"):
        backups._build_restore_env(db_session, run, app, now)
    app.status = "running"
    proj = db_session.get(models.Project, app.project_id)
    proj.status = "suspended"
    db_session.commit()
    with pytest.raises(ValueError, match="project was suspended"):
        backups._build_restore_env(db_session, run, app, now)
    proj.status = "active"
    # source gone / purged
    cfg = db_session.get(models.AppBackupConfig, aid)
    cfg.purged_at = now
    db_session.commit()
    with pytest.raises(ValueError, match="gone"):
        backups._build_restore_env(db_session, run, app, now)


def test_admin_restore_into_same_app_still_needs_suspension(dl, admin, user, db_session):
    aid, run_db, _ = dl
    r = admin.post(f"/admin/backups/{run_db}/restore", json={"target_app_id": aid})
    assert r.status_code == 409  # an admin restore over a running app stays refused; only the owner flow adds a safety backup
    assert db_session.query(models.BackupRun).filter_by(trigger="restore").count() == 0


# ===================================================================================================
# wiring: visibility and secrecy
# ===================================================================================================

def _env(client, aid, key, value, secret=False):
    cur = client.get(f"/apps/{aid}").json()
    env = [{"key": e["key"], "value": e["value"], "is_secret": False} for e in cur["env"] if not e["is_secret"]]
    return client.patch(f"/apps/{aid}", json={"env": env + [{"key": key, "value": value, "is_secret": secret}]})


def _edges(body, kind):
    return [e for e in body["edges"] if e["kind"] == kind]


def test_wiring_references_platform_subdomain_and_skips_self_and_deleted(on, user, db_session):
    target = user.post("/apps", json={**APP, "name": "api"}).json()
    gone = user.post("/apps", json={**APP, "name": "oldsvc"}).json()
    src = user.post("/apps", json={**APP, "name": "front"}).json()
    t = db_session.get(models.App, target["id"])
    t.platform_subdomain = "pretty-api"
    db_session.get(models.App, gone["id"]).deleted_at = utcnow_naive()
    db_session.commit()
    assert _env(user, src["id"], "A", f"https://pretty-api.{config.APP_DOMAIN}/x").status_code == 200
    assert _env(user, src["id"], "SELF", f"https://{src['hostname']}.{config.APP_DOMAIN}").status_code == 200
    assert _env(user, src["id"], "OLD", f"https://{gone['hostname']}.{config.APP_DOMAIN}").status_code == 200
    body = user.get(f"/apps/{src['id']}/wiring").json()
    (ref,) = _edges(body, "references")
    assert ref["to"] == f"app:{target['id']}" and ref["label"] == "A"
    assert f"app:{gone['id']}" not in str(body) and "oldsvc" not in str(body)


def test_wiring_hostnames_in_secret_and_undecryptable_values_never_leak(on, user, other, db_session):
    theirs = other.post("/apps", json={**APP, "name": "private-thing"}).json()
    src = user.post("/apps", json={**APP, "name": "front"}).json()["id"]
    assert _env(user, src, "OK", "nothing here").status_code == 200
    assert _env(user, src, "SECRET_URL", f"https://{theirs['hostname']}.{config.APP_DOMAIN}", secret=True).status_code == 200
    row = db_session.query(models.AppEnvVar).filter_by(app_id=src, key="OK").one()
    row.value_encrypted = "not-a-valid-ciphertext"
    db_session.commit()
    r = user.get(f"/apps/{src}/wiring")
    assert r.status_code == 200
    assert not _edges(r.json(), "references")
    assert "private-thing" not in r.text and theirs["hostname"] not in r.text


def test_wiring_admin_sees_every_referenced_app_but_member_does_not(on, user, other, admin, db_session):
    theirs = other.post("/apps", json={**APP, "name": "private-thing"}).json()
    src = user.post("/apps", json={**APP, "name": "front"}).json()["id"]
    assert _env(user, src, "U", f"https://{theirs['hostname']}.{config.APP_DOMAIN}").status_code == 200
    assert not _edges(user.get(f"/apps/{src}/wiring").json(), "references")
    assert len(_edges(admin.get(f"/apps/{src}/wiring").json(), "references")) == 1


def test_wiring_reference_labels_are_capped(on, user, db_session, monkeypatch):
    from app.routers import wiring
    monkeypatch.setattr(wiring, "MAX_REFERENCE_LABELS", 2)
    apps = [user.post("/apps", json={**APP, "name": f"svc{i}"}).json() for i in range(4)]
    src = user.post("/apps", json={**APP, "name": "front"}).json()["id"]
    val = " ".join(f"https://{a['hostname']}.{config.APP_DOMAIN}" for a in apps)
    assert _env(user, src, "MANY", val).status_code == 200
    assert len(_edges(user.get(f"/apps/{src}/wiring").json(), "references")) == 2


def test_wiring_backups_node_states(on, user, db_session):
    aid = _ghost_like(user, db_session, "devlog")
    n = {x["id"]: x for x in user.get(f"/apps/{aid}/wiring").json()["nodes"]}
    assert "backups" in n and n["backups"]["detail"]["admin_disabled"] is False
    cfg = db_session.get(models.AppBackupConfig, aid)
    if cfg is None:
        backups.ensure_config(db_session, db_session.get(models.App, aid), utcnow_naive())
        cfg = db_session.get(models.AppBackupConfig, aid)
    cfg.admin_disabled = True
    db_session.commit()
    n = {x["id"]: x for x in user.get(f"/apps/{aid}/wiring").json()["nodes"]}
    assert n["backups"]["detail"]["admin_disabled"] is True and n["backups"]["detail"]["enabled"] is False


# ===================================================================================================
# Kaisen browser errors: app side
# ===================================================================================================

def _allow(admin, pid, on_=True):
    assert admin.put(f"/admin/projects/{pid}/features", json={"kaisen_browser_errors": on_}).status_code == 200


def _opted_in_build(team_, files=None):
    admin, a, b, c, pid = team_
    _allow(admin, pid)
    bid = _new_build(a, pid, files=files)
    assert a.put(f"/kaisen/builds/{bid}/browser-errors", json={"enabled": True}).status_code == 200
    return admin, a, pid, bid


class StubRuntime:
    def __init__(self, out):
        self.out, self.calls = out, []

    def request(self, method, url, body, headers, max_bytes):
        self.calls.append((method, url, headers, max_bytes))
        return self.out


def _live(s, bid):
    b = s.get(KaisenBuild, bid)
    return b, dm.live_app(s, b)


@pytest.mark.parametrize("manifest,expected", [
    ("{not json", "static"), ("[1, 2]", "static"), ('{"runtime": 5}', "static"), ('{"runtime": "python"}', "python"),
    ('{}', "static"), (None, "static")])
def test_runtime_of_is_static_unless_the_manifest_says_otherwise(team, manifest, expected):
    _, a, _, _, pid = team
    bid = _new_build(a, pid, files={"public/index.html": "x"} | ({"kaisen.json": manifest} if manifest is not None else {}))
    s = db()
    assert browsererrors.runtime_of(s, s.get(KaisenBuild, bid)) == expected


def test_token_of_none_and_garbage(team):
    assert browsererrors.token_of(None) is None
    admin, a, pid, bid = _opted_in_build(team)
    assert _deploy(a, bid).status_code == 200
    s = db()
    b, app = _live(s, bid)
    tok = browsererrors.token_of(app)
    assert tok and len(tok) >= 32
    next(v for v in app.env_vars if v.key == TOKEN_ENV).value_encrypted = "not-a-valid-ciphertext"
    assert browsererrors.token_of(app) is None


def test_collect_branches(team):
    admin, a, pid, bid = _opted_in_build(team)
    assert _deploy(a, bid).status_code == 200
    s = db()
    b, app = _live(s, bid)
    tok = browsererrors.token_of(app)
    host = "h.example.test"
    # no host / no app: unavailable, nothing fetched
    rt = StubRuntime((200, {}, b"{}"))
    assert browsererrors.collect(s, b, app, rt, "", []) == browsererrors.UNAVAILABLE + "\n"
    assert browsererrors.collect(s, b, None, rt, host, []) == browsererrors.UNAVAILABLE + "\n"
    assert rt.calls == []
    # unreachable, wrong status, bad JSON, JSON that is not an object
    for out in (None, (500, {}, b"{}"), (200, {}, b"<html>"), (200, {}, b"[1]")):
        got = browsererrors.collect(s, b, app, StubRuntime(out), host, [])
        assert got in (browsererrors.UNAVAILABLE + "\n", browsererrors.NONE_YET + "\n")
    assert browsererrors.collect(s, b, app, StubRuntime((200, {}, b"<html>")), host, []) == browsererrors.UNAVAILABLE + "\n"
    # the token is sent only as a bearer header and capped fetch size; a token echoed back by the page is redacted
    evil = {"events": [{"type": "error", "message": f"leak {tok} end"}]}
    rt = StubRuntime((200, {}, json.dumps(evil).encode()))
    out = browsererrors.collect(s, b, app, rt, host, ["not-the-build-secret"])
    assert tok not in out and "[REDACTED]" in out
    (m, url, headers, cap), = rt.calls
    assert (m, url, headers, cap) == ("GET", f"https://{host}/__kaisen/errors", {"Authorization": f"Bearer {tok}"},
                                      config.KAISEN_BROWSER_ERRORS_FETCH_BYTES)
    assert tok not in url


def test_format_events_truncates_to_result_budget(monkeypatch):
    monkeypatch.setattr(config, "KAISEN_BROWSER_ERRORS_RESULT_BYTES", 300)
    events = [{"type": "error", "message": "x" * 200, "url": f"/u{i}"} for i in range(10)]
    out = browsererrors.format_events(events, [])
    assert out.endswith("...[truncated]") and len(out.encode()) <= 300 + len("\n...[truncated]") + 4


def test_format_events_field_sanitising():
    out = browsererrors.format_events([{"type": "error", "message": "a‮b\x00c\r\nd e", "line": True, "status": "500",
                                        "count": 3, "url": None}], [])
    line = out.splitlines()[-1]
    assert "‮" not in out and "\x00" not in out and "\n" not in line
    assert '"count": 3' in line and '"line"' not in line  # a bool is not a number
    assert '"status": "500"' in line  # a string stays a (capped) string


def test_prompt_note_non_static_and_off(team):
    admin, a, pid, bid = _opted_in_build(team, files={"kaisen.json": '{"runtime": "python"}', "app.py": "x=1"})
    s = db()
    note = browsererrors.prompt_note(s, s.get(KaisenBuild, bid))
    assert "only works for static sites" in note
    _allow(admin, pid, False)
    s.expire_all()
    assert browsererrors.prompt_note(s, s.get(KaisenBuild, bid)) == ""


def test_project_flag_off_after_optin_gates_every_layer_and_drops_the_token(team):
    admin, a, pid, bid = _opted_in_build(team)
    r = _deploy(a, bid)
    app_id = r.json()["app"]["id"]
    env0 = app_env(app_id)
    tok = env0[TOKEN_ENV][0]
    assert env0["KAISEN_BROWSER_ERRORS"][0] == "1"
    _allow(admin, pid, False)  # admin switches the project flag off; the build opt-in stays set
    s = db()
    b, app = _live(s, bid)
    assert b.browser_errors is True
    assert not browsererrors.effective(s, b) and not browsererrors.active(s, b)
    rt = StubRuntime((200, {}, b'{"events": [{"message": "x"}]}'))
    assert browsererrors.collect(s, b, app, rt, "h.example.test", []) == "" and rt.calls == []  # nothing fetched
    assert browsererrors.prompt_note(s, b) == ""
    av = a.get(f"/kaisen/builds/{bid}").json()["browser_errors"]
    assert av["browser_errors_enabled"] is False and av["browser_errors_disabled_reason"] == browsererrors.NOT_ALLOWED
    # the live app still holds the token, so the unchanged bundle is stale and the next deploy removes the env and the token
    assert dm.stale(app, dm.Wanted(), {}, browsererrors.active(s, b)) is True
    assert _deploy(a, bid).status_code == 200
    env1 = app_env(app_id)
    assert TOKEN_ENV not in env1 and "KAISEN_BROWSER_ERRORS" not in env1
    # turning the project flag back on does not silently re-enable the app's reporting without a deploy
    _allow(admin, pid)
    assert TOKEN_ENV not in app_env(app_id)
    assert tok not in str(app_env(app_id))


def test_token_appears_in_no_api_response_event_audit_or_inbox(team):
    admin, a, pid, bid = _opted_in_build(team)
    r = _deploy(a, bid)
    assert r.status_code == 200
    app_id = r.json()["app"]["id"]
    tok = app_env(app_id)[TOKEN_ENV][0]
    assert tok not in r.text
    for path in (f"/apps/{app_id}", f"/apps/{app_id}/events", f"/apps/{app_id}/wiring", "/apps", f"/kaisen/builds/{bid}",
                 "/kaisen/builds", f"/kaisen/builds/{bid}/browser-errors", "/admin/audit"):
        resp = (admin if path.startswith("/admin") else a).get(path)
        assert tok not in resp.text, path
    s = db()
    for model in (models.AuditLog, models.AppEvent):
        for row in s.query(model).all():
            assert tok not in str(row.__dict__), model
    from app.kaisen.models import KaisenEvent, KaisenInbox
    for model in (KaisenEvent, KaisenInbox):
        for row in s.query(model).all():
            assert tok not in str(row.__dict__), model
    # and the app spec / export of the build doesn't carry it either
    assert tok not in a.get(f"/apps/{app_id}/spec").text if a.get(f"/apps/{app_id}/spec").status_code == 200 else True


def test_create_build_opt_in_refused_when_project_off_and_toggle_off_always_allowed(team):
    admin, a, b, c, pid = team
    r = a.post("/kaisen/builds", json={"project_id": pid, "name": "Nope", "brief": "x", "browser_errors": True})
    assert r.status_code == 403 and r.json()["detail"] == browsererrors.NOT_ALLOWED
    admin_, a_, pid_, bid = _opted_in_build(team)
    _allow(admin, pid, False)
    assert a.put(f"/kaisen/builds/{bid}/browser-errors", json={"enabled": False}).status_code == 200
    assert a.put(f"/kaisen/builds/{bid}/browser-errors", json={"enabled": True}).status_code == 403
    assert c.get(f"/kaisen/builds/{bid}/browser-errors").status_code in (403, 404)


# ===================================================================================================
# runtime reporter (images/kaisen-runtime/boot.py)
# ===================================================================================================

BOOT = Path(__file__).resolve().parent.parent / "images" / "kaisen-runtime" / "boot.py"
RT_TOKEN = "not-the-token-0123456789abcdef"


@pytest.fixture(scope="module")
def boot():
    spec = importlib.util.spec_from_file_location("kaisen_boot_wave1129", BOOT)
    m = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(m)
    return m


@pytest.fixture
def site(boot, tmp_path):
    (tmp_path / "index.html").write_text("<html><head></head><body>hi</body></html>")
    (tmp_path / "sub").mkdir()
    (tmp_path / "sub" / "index.html").write_text("<BODY>sub</BODY>")
    (tmp_path / "bare.html").write_text("no markup at all")
    (tmp_path / "app.js").write_text("var x = '</head>';")
    (tmp_path / "big.html").write_text("<head></head>" + "x" * 200)
    (tmp_path / "empty.html").write_text("")
    servers = []

    def serve(collector):
        srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), functools.partial(
            boot.StaticHandler, directory=str(tmp_path), collector=collector))
        threading.Thread(target=srv.serve_forever, daemon=True).start()
        servers.append(srv)
        return srv.server_address[1]

    yield serve, tmp_path
    for s in servers:
        s.shutdown()
        s.server_close()


def req(port, method, path, body=None, headers=None):
    c = http.client.HTTPConnection("127.0.0.1", port, timeout=5)
    try:
        c.request(method, path, body=body, headers=headers or {})
        r = c.getresponse()
        return r.status, dict(r.getheaders()), r.read()
    finally:
        c.close()


def report(port, payload, headers=None, raw=None):
    body = raw if raw is not None else json.dumps(payload).encode()
    return req(port, "POST", "/__kaisen/report", body, {"Content-Type": "application/json", **(headers or {})})


def test_inject_reporter_edge_cases(boot):
    tag = boot.REPORT_SCRIPT_TAG
    assert boot.inject_reporter(b"") == b""
    assert boot.inject_reporter(b"plain text") == b"plain text"
    assert boot.inject_reporter(b"<HTML><HEAD></HEAD ><p>") == b"<HTML><HEAD>" + tag + b"</HEAD ><p>"
    assert boot.inject_reporter(b"<body class=a>x") == b"<body class=a>" + tag + b"x"
    assert boot.inject_reporter(b"<bodyguard>x") == b"<bodyguard>x"  # not a body tag
    assert boot.inject_reporter(b"<p>text</p>\xff\xfe") == b"<p>text</p>\xff\xfe"  # not valid UTF-8, no head/body: untouched


def test_html_served_injected_directory_index_and_non_html_untouched(site, boot):
    serve, root = site
    port = serve(boot.ErrorCollector(RT_TOKEN))
    s, h, body = req(port, "GET", "/index.html")
    assert s == 200 and boot.REPORT_SCRIPT_TAG in body and int(h["Content-Length"]) == len(body)
    s, h, body = req(port, "GET", "/")
    assert boot.REPORT_SCRIPT_TAG in body
    s, h, body = req(port, "GET", "/sub/")
    assert s == 200 and body.startswith(b"<BODY>" + boot.REPORT_SCRIPT_TAG)
    s, h, _ = req(port, "GET", "/sub")  # directory without the slash is redirected, not injected
    assert s == 301
    s, h, body = req(port, "GET", "/app.js")
    assert body == b"var x = '</head>';" and boot.REPORT_SCRIPT_TAG not in body
    s, h, body = req(port, "GET", "/bare.html")
    assert body == b"no markup at all"
    s, h, body = req(port, "GET", "/empty.html")
    assert s == 200 and body == b""
    s, h, body = req(port, "HEAD", "/index.html")
    assert s == 200 and body == b""


def test_huge_html_over_injection_limit_is_served_untouched(site, boot, monkeypatch):
    serve, root = site
    monkeypatch.setattr(boot, "HTML_INJECT_MAX", 100)
    port = serve(boot.ErrorCollector(RT_TOKEN))
    s, h, body = req(port, "GET", "/big.html")
    assert s == 200 and boot.REPORT_SCRIPT_TAG not in body and body == (root / "big.html").read_bytes()
    s, h, body = req(port, "GET", "/bare.html")  # smaller pages still pass through the normal path
    assert s == 200


def test_unreadable_html_falls_back_to_normal_serving(site, boot, monkeypatch):
    serve, root = site
    port = serve(boot.ErrorCollector(RT_TOKEN))
    real = boot.os.path.getsize

    def boom(p):
        if str(p).endswith("index.html"):
            raise OSError("gone")
        return real(p)
    monkeypatch.setattr(boot.os.path, "getsize", boom)
    s, h, body = req(port, "GET", "/index.html")
    assert s == 200 and boot.REPORT_SCRIPT_TAG not in body


def test_reporting_off_reserved_paths_are_ordinary(site, boot):
    serve, root = site
    (root / "__kaisen").mkdir()
    (root / "__kaisen" / "report.js").write_text("tenant file")
    port = serve(None)
    s, _, body = req(port, "GET", "/__kaisen/report.js")
    assert s == 200 and body == b"tenant file"
    assert req(port, "POST", "/__kaisen/report", b"{}", {"Content-Type": "application/json"})[0] == 501
    assert req(port, "GET", "/__kaisen/errors")[0] == 404
    assert boot.REPORT_SCRIPT_TAG not in req(port, "GET", "/index.html")[2]


def test_reserved_paths_when_on(site, boot):
    serve, root = site
    (root / "__kaisen").mkdir()
    (root / "__kaisen" / "report.js").write_text("tenant file")
    port = serve(boot.ErrorCollector(RT_TOKEN))
    s, h, body = req(port, "GET", "/__kaisen/report.js")
    assert s == 200 and body.decode() == boot.REPORT_JS and "javascript" in h["Content-Type"]  # the runtime's, not the tenant's
    s, h, body = req(port, "HEAD", "/__kaisen/report.js")
    assert s == 200 and body == b""
    for method, path in (("GET", "/__kaisen/nope"), ("POST", "/__kaisen/errors"), ("GET", "/__kaisen/report"),
                         ("PUT", "/__kaisen/report")):
        assert req(port, method, path)[0] in (404, 501), (method, path)
    assert req(port, "POST", "/elsewhere", b"x")[0] == 501


def test_report_endpoint_rejections(site, boot):
    serve, root = site
    col = boot.ErrorCollector(RT_TOKEN)
    port = serve(col)
    ok = {"events": [{"type": "error", "message": "boom"}]}
    # wrong content type
    s, _, _ = req(port, "POST", "/__kaisen/report", json.dumps(ok).encode(), {"Content-Type": "text/plain"})
    assert s == 415
    s, _, _ = req(port, "POST", "/__kaisen/report", json.dumps(ok).encode(), {"Content-Type": "Application/JSON; charset=utf-8"})
    assert s == 204  # parameters and case are fine
    # malformed JSON, wrong shapes
    assert report(port, None, raw=b"{not json")[0] == 400
    assert report(port, None, raw=b"\xff\xfe\x00")[0] == 400
    assert report(port, None, raw=b"")[0] == 400
    assert report(port, [1, 2])[0] == 400
    assert report(port, {"events": "nope"})[0] == 400
    assert report(port, {"nothing": 1})[0] == 400
    # oversize body (declared length) and missing/garbage length
    assert report(port, None, raw=b"x" * (boot.REPORT_BODY_MAX + 1))[0] == 413
    c = http.client.HTTPConnection("127.0.0.1", port, timeout=5)
    c.putrequest("POST", "/__kaisen/report")
    c.putheader("Content-Type", "application/json")
    c.putheader("Content-Length", "abc")
    c.endheaders()
    assert c.getresponse().status == 411
    c.close()
    c = http.client.HTTPConnection("127.0.0.1", port, timeout=5)
    c.putrequest("POST", "/__kaisen/report")
    c.putheader("Content-Type", "application/json")
    c.putheader("Content-Length", "-5")
    c.endheaders()
    assert c.getresponse().status == 411
    c.close()
    # cross-origin posts are refused, same-origin accepted
    assert report(port, ok, headers={"Origin": "https://evil.example"})[0] == 403
    assert report(port, ok, headers={"Origin": f"http://127.0.0.1:{port}"})[0] == 204
    # a refused request stored nothing
    drained = col.drain()
    assert len(drained) == 1 and drained[0]["count"] == 2  # the 415 never stored; the two 204s merged


def test_report_rate_limit_and_window_rollover_over_http(site, boot):
    serve, root = site
    now = [1000.0]
    col = boot.ErrorCollector(RT_TOKEN, clock=lambda: now[0])
    port = serve(col)
    ok = {"events": [{"type": "error", "message": "x"}]}
    codes = [report(port, ok)[0] for _ in range(boot.RATE_MAX + 2)]
    assert codes[:boot.RATE_MAX] == [204] * boot.RATE_MAX and codes[boot.RATE_MAX:] == [429, 429]
    now[0] += boot.RATE_WINDOW_S + 1
    assert report(port, ok)[0] == 204  # window rolled over
    # the limiter keys on the last X-Forwarded-For hop (what the edge appended), so a spoofed first hop buys nothing
    for _ in range(boot.RATE_MAX):
        report(port, ok, headers={"X-Forwarded-For": "1.1.1.1, 9.9.9.9"})
    assert report(port, ok, headers={"X-Forwarded-For": "2.2.2.2, 9.9.9.9"})[0] == 429
    assert report(port, ok, headers={"X-Forwarded-For": "2.2.2.2, 8.8.8.8"})[0] == 204


def test_errors_endpoint_token_and_drain_budget(site, boot):
    serve, root = site
    col = boot.ErrorCollector(RT_TOKEN)
    port = serve(col)
    for lo in (0, 20):
        col.add([{"type": "error", "message": "m" * 900, "url": f"/{i}"} for i in range(lo, lo + 20)])
    for hdr in ({}, {"Authorization": "Basic abc"}, {"Authorization": "Bearer"}, {"Authorization": "Bearer wrong"},
                {"Authorization": "bearer " + RT_TOKEN}):
        s, _, body = req(port, "GET", "/__kaisen/errors", headers=hdr)
        assert s == 404 and RT_TOKEN.encode() not in body, hdr
    s, h, body = req(port, "GET", "/__kaisen/errors", headers={"Authorization": f"Bearer {RT_TOKEN}"})
    assert s == 200 and h["Cache-Control"] == "no-store" and len(body) <= 24000
    first = json.loads(body)["events"]
    assert 0 < len(first) < 40  # the rest stays buffered for the next read, never cut in half
    rest = json.loads(req(port, "GET", "/__kaisen/errors", headers={"Authorization": f"Bearer {RT_TOKEN}"})[2])["events"]
    assert len(first) + len(rest) == 40
    assert json.loads(req(port, "GET", "/__kaisen/errors", headers={"Authorization": f"Bearer {RT_TOKEN}"})[2]) == {"events": []}
    # the token is never in what the page can fetch
    assert RT_TOKEN not in boot.REPORT_JS and RT_TOKEN not in req(port, "GET", "/index.html")[2].decode()


def test_drain_always_returns_at_least_one_event(boot):
    col = boot.ErrorCollector(RT_TOKEN)
    col.add([{"message": "m" * 1000}])
    assert len(col.drain(max_bytes=10)) == 1


def test_collector_add_sanitising_and_dedupe_edges(boot):
    col = boot.ErrorCollector(RT_TOKEN)
    assert col.add("nope") == 0 and col.add(None) == 0 and col.add({"a": 1}) == 0
    kept = col.add([5, None, "x", {"type": "weird", "message": 7, "url": None, "status": True, "line": -4, "col": 10 ** 12,
                                   "page": "p\x00\x1b[31m\nq"}])
    assert kept == 1
    (ev,) = col.drain()
    assert ev["type"] == "other" and ev["message"] == "7" and ev["url"] == "" and "status" not in ev
    assert ev["line"] == 0 and ev["col"] == 10 ** 9 and ev["page"] == "p[31m\nq"
    many = [{"type": "error", "message": f"m{i}"} for i in range(boot.REPORT_EVENTS_MAX + 10)]
    assert col.add(many) == boot.REPORT_EVENTS_MAX


def test_allow_evicts_stale_clients_then_refuses_when_table_is_full(boot):
    now = [0.0]
    col = boot.ErrorCollector(RT_TOKEN, clock=lambda: now[0])
    for i in range(boot.RATE_CLIENTS_MAX):
        assert col.allow(f"c{i}")
    assert col.allow("one-too-many") is False  # table full of live clients: refuse new ones
    now[0] += boot.RATE_WINDOW_S + 1
    assert col.allow("one-too-many") is True  # stale entries evicted


def test_token_ok_and_collector_from_env_edges(boot):
    col = boot.ErrorCollector(RT_TOKEN)
    assert col.token_ok(f"Bearer {RT_TOKEN}") and col.token_ok(f"Bearer  {RT_TOKEN} ")
    assert not col.token_ok(None) and not col.token_ok("") and not col.token_ok(RT_TOKEN) and not col.token_ok("Bearer ")
    assert boot.collector_from_env({"KAISEN_BROWSER_ERRORS": "1", "KAISEN_BROWSER_ERRORS_TOKEN": "short"}) is None
    assert boot.collector_from_env({"KAISEN_BROWSER_ERRORS_TOKEN": RT_TOKEN}) is None
    assert boot.collector_from_env({"KAISEN_BROWSER_ERRORS": "0", "KAISEN_BROWSER_ERRORS_TOKEN": RT_TOKEN}) is None
    assert boot.collector_from_env({"KAISEN_BROWSER_ERRORS": "1", "KAISEN_BROWSER_ERRORS_TOKEN": RT_TOKEN}) is not None


def test_nul_in_path_is_a_404_not_a_dropped_connection(site, boot):
    serve, root = site
    port = serve(boot.ErrorCollector(RT_TOKEN))
    assert req(port, "GET", "/index.html%00")[0] == 404
    assert req(port, "GET", "/__kaisen/%00")[0] == 404


def test_directory_without_index_is_not_listed_or_injected(site, boot):
    serve, root = site
    (root / "empty-dir").mkdir()
    port = serve(boot.ErrorCollector(RT_TOKEN))
    s, _, body = req(port, "GET", "/empty-dir/")
    assert s == 404 and boot.REPORT_SCRIPT_TAG not in body
