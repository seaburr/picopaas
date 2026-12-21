"""F2: the platform-generated passwords, the deploy spec, redaction everywhere, the web gate and the export."""
import base64
import io
import json
import tarfile

import pytest
import yaml

from app import config, crypto
from app.kaisen import appfoundation, buildsecrets, deploy as deploy_mod, logs, pushing, settings as ks
from app.kaisen.models import KaisenBuild, KaisenFile, KaisenInbox, KaisenSecret
from app.kaisen.redact import MASK
from app.routers import spec as spec_router
from tests.foundation_kaisen_support import FD_MANIFEST, files_of, fd_build
from tests.kaisen_helpers import KEY, TOKEN, app_env, db
from tests.test_kaisen_api import _deploy, _new_build, fakes, team  # noqa: F401 (fixtures)

ADMIN, TEST = config.KAISEN_FOUNDATION_ADMIN_SECRET, config.KAISEN_FOUNDATION_TEST_SECRET


@pytest.fixture()
def sent(monkeypatch):
    calls = []
    real = spec_router.deploy_spec
    monkeypatch.setattr(spec_router, "deploy_spec", lambda spec, **kw: (calls.append(spec), real(spec, **kw))[1])
    return calls


def _deployed(a, bid):
    r = _deploy(a, bid)
    assert r.status_code == 200, r.text
    return r.json()["app"]["id"]


def test_the_deploy_generates_both_passwords_once_and_passes_them_as_app_secrets(team, sent):
    _, a, _, _, pid = team
    bid = fd_build(a, pid)
    app_id = _deployed(a, bid)
    spec = sent[-1]
    doc = yaml.safe_load(spec.spec)
    assert {ADMIN, TEST} <= set(doc["secrets"]) and set(spec.secrets) == set(doc["secrets"])
    assert doc["env"]["FOUNDATION_TRUSTED_PROXIES"] == "1"  # K203: behind Traefik, one trusted proxy
    pw_admin, pw_test = spec.secrets[ADMIN], spec.secrets[TEST]
    assert len(pw_admin) >= 32 and len(pw_test) >= 32 and pw_admin != pw_test  # 24 random bytes, urlsafe
    assert pw_admin not in spec.spec and pw_test not in spec.spec  # values travel in the request, never the YAML
    stored = app_env(app_id)
    assert stored[ADMIN] == (pw_admin, True) and stored[TEST] == (pw_test, True)
    assert stored["FOUNDATION_TRUSTED_PROXIES"] == ("1", False)
    _deployed(a, bid)  # redeploy: the same passwords, not new ones
    assert sent[-1].secrets[ADMIN] == pw_admin and sent[-1].secrets[TEST] == pw_test
    # encrypted at rest
    rows = {r.name: r for r in db().query(KaisenSecret).filter_by(build_id=bid)}
    assert pw_admin not in rows[ADMIN].value_enc and crypto.decrypt(rows[ADMIN].value_enc) == pw_admin


def test_the_passwords_are_invisible_to_the_secret_views_and_the_model(team, sent):
    _, a, b, _, pid = team
    bid = fd_build(a, pid)
    _deployed(a, bid)
    pw = [sent[-1].secrets[ADMIN], sent[-1].secrets[TEST]]
    s = db()
    assert buildsecrets.names(s, bid) == [] and buildsecrets.values(s, bid) == {} and buildsecrets.prompt_note(s, bid) == ""
    for client in (a, b):
        assert client.get(f"/kaisen/builds/{bid}/secrets").json() == []
        text = client.get(f"/kaisen/builds/{bid}").text
        assert not any(p in text for p in pw) and client.get(f"/kaisen/builds/{bid}").json()["secrets"] == []
    # nothing the user can do with the secret routes reaches them
    r = a.put(f"/kaisen/builds/{bid}/secrets/{ADMIN}", json={"value": "not-the-password-0123456789"})
    assert r.status_code == 422
    assert a.delete(f"/kaisen/builds/{bid}/secrets/{ADMIN}").status_code == 404
    assert crypto.decrypt(db().query(KaisenSecret).filter_by(build_id=bid, name=ADMIN).one().value_enc) == pw[0]
    assert buildsecrets.rows(s, bid) == []  # and they don't count toward the cap


def test_both_passwords_are_in_every_redaction_set(team, sent, fakes):
    _, a, _, _, pid = team
    bid = fd_build(a, pid, extra={"NOTES.md": "placeholder\n"})
    app_id = _deployed(a, bid)
    pw_admin, pw_test = sent[-1].secrets[ADMIN], sent[-1].secrets[TEST]
    pws = [pw_admin, pw_test]
    s = db()
    b = s.get(KaisenBuild, bid)
    s.query(KaisenFile).filter_by(build_id=bid, path="NOTES.md").one().content = (
        f"admin {pw_admin} test {pw_test} b64 {base64.b64encode(pw_admin.encode()).decode()}")
    s.commit()
    # settings.secret_values: transcripts, review, push, download
    values = ks.load_for_build(db(), db().get(KaisenBuild, bid)).secret_values()
    assert pw_admin in values and pw_test in values
    # logs.snapshot_secrets: the preview log tail
    assert set(pws) <= set(logs.snapshot_secrets(db(), db().get(models_app(), app_id), db().get(KaisenBuild, bid)))
    # transcript in the build detail
    from app.kaisen.models import KaisenRun
    run = db().query(KaisenRun).filter_by(build_id=bid).first()
    run.messages = [{"role": "user", "content": f"keys {pw_admin} {pw_test}"}, {"role": "assistant", "content": [
        {"type": "text", "text": f"saw {pw_admin}"}]}]
    run.summary, run.error = f"done {pw_test}", f"boom {pw_admin}"
    db().commit()
    detail = a.get(f"/kaisen/builds/{bid}").text
    assert not any(p in detail for p in pws) and MASK in detail
    # download
    r = a.get(f"/kaisen/builds/{bid}/download")
    assert r.status_code == 200
    with tarfile.open(fileobj=io.BytesIO(r.content), mode="r:gz") as t:
        blob = "\n".join(t.extractfile(m).read().decode("utf-8", "replace") for m in t.getmembers() if m.isfile())
    assert not any(p in blob for p in pws) and base64.b64encode(pw_admin.encode()).decode() not in blob and MASK in blob
    # GitHub push
    b = db().get(KaisenBuild, bid)
    out = ks.output_for(b, ks.load_for_build(db(), b))
    out.repo = out.repo or "octo/demo"
    pushing.push_files(db(), b, out, lambda token: fakes.github)
    pushed = "\n".join(c if isinstance(c, str) else "" for c in fakes.github.pushes[-1]["files"].values())
    assert not any(p in pushed for p in pws) and MASK in pushed


def models_app():
    from app import models
    return models.App


def test_a_log_snapshot_never_holds_either_password(team, sent):
    _, a, _, _, pid = team
    bid = fd_build(a, pid)
    app_id = _deployed(a, bid)
    pw = sent[-1].secrets[ADMIN]
    s = db()
    a_ = s.get(models_app(), app_id)
    text = deploy_mod.sanitize(f"startup printed {pw}", logs.snapshot_secrets(s, a_, s.get(KaisenBuild, bid)))
    assert pw not in text and MASK in text


def test_download_and_push_carry_a_notice_but_no_password_or_test_account(team, sent, fakes):
    _, a, _, _, pid = team
    bid = fd_build(a, pid)
    _deployed(a, bid)
    r = a.get(f"/kaisen/builds/{bid}/download")
    with tarfile.open(fileobj=io.BytesIO(r.content), mode="r:gz") as t:
        names = {m.name.split("/", 1)[1]: t.extractfile(m).read().decode() for m in t.getmembers() if m.isfile()}
    note = names[appfoundation.NOTICE_PATH]
    assert "FOUNDATION_ADMIN_PASSWORD" in note and "FOUNDATION_TRUSTED_PROXIES" in note
    for text in names.values():
        assert sent[-1].secrets[ADMIN] not in text and sent[-1].secrets[TEST] not in text
    assert appfoundation.NOTICE_PATH not in files_of(bid)  # never stored in the build
    b = db().get(KaisenBuild, bid)
    out = ks.output_for(b, ks.load_for_build(db(), b))
    out.repo = out.repo or "octo/demo"
    pushing.push_files(db(), b, out, lambda token: fakes.github)
    assert appfoundation.NOTICE_PATH in dict(fakes.github.pushes[-1]["files"])


# ---- the K185/K190 web gate and the test account -----------------------------------------------------------------

def test_a_foundation_build_holds_app_credentials_for_the_web_gate(team):
    _, a, _, _, pid = team
    bid = fd_build(a, pid)
    s = db()
    b = s.get(KaisenBuild, bid)
    assert deploy_mod.live_app(s, b) is None
    assert deploy_mod.has_app_credentials(s, b) is True  # the manifest's database, before any deploy
    # and not by way of the passwords: KAISEN_ names are not user secrets
    assert deploy_mod.user_secret_names(s, b, None) == []


def test_after_deploy_the_passwords_do_not_count_as_user_secrets(team, sent):
    _, a, _, _, pid = team
    bid = fd_build(a, pid)
    app_id = _deployed(a, bid)
    s = db()
    b = s.get(KaisenBuild, bid)
    assert deploy_mod.user_secret_names(s, b, s.get(models_app(), app_id)) == []
    assert deploy_mod.has_app_credentials(s, b) is True


def test_a_web_used_build_is_refused_by_the_gate_and_gets_no_test_account_without_it(team, sent):
    admin, a, _, _, pid = team
    bid = fd_build(a, pid)
    s = db()
    s.get(KaisenBuild, bid).used_web = True
    s.commit()
    r = _deploy(a, bid)
    assert r.status_code == 409 and deploy_mod.WEB_RESOURCES_REFUSAL in r.text  # the gate (default on)
    assert admin.put("/admin/settings", json={"settings": {"kaisen_web_blocked_with_app_credentials": False}}).status_code == 200
    assert _deploy(a, bid).status_code == 200
    spec = sent[-1]
    assert ADMIN in spec.secrets and TEST not in spec.secrets  # no test account while the build is web-used
    assert TEST not in yaml.safe_load(spec.spec)["secrets"]
    assert appfoundation.platform_secret(db(), bid, TEST) is None


def test_a_build_that_used_the_web_later_stops_passing_the_test_password(team, sent):
    admin, a, _, _, pid = team
    bid = fd_build(a, pid)
    _deployed(a, bid)
    assert TEST in sent[-1].secrets
    assert admin.put("/admin/settings", json={"settings": {"kaisen_web_blocked_with_app_credentials": False}}).status_code == 200
    s = db()
    s.get(KaisenBuild, bid).used_web = True
    s.commit()
    _deployed(a, bid)
    assert TEST not in sent[-1].secrets and ADMIN in sent[-1].secrets


# ---- builds without the foundation stay byte-identical -------------------------------------------------------------

def test_spec_yaml_without_the_foundation_is_unchanged():
    out = deploy_mod.spec_yaml("n", "img:1", "abc", "proj", "mysql", build_secrets=["K_ONE"])
    assert "FOUNDATION" not in out and "KAISEN_ADMIN_PASSWORD" not in out
    assert out == deploy_mod.spec_yaml("n", "img:1", "abc", "proj", "mysql", build_secrets=["K_ONE"], foundation=False)
    on = deploy_mod.spec_yaml("n", "img:1", "abc", "proj", "mysql", build_secrets=["K_ONE"], foundation=True)
    assert on.replace('  "FOUNDATION_TRUSTED_PROXIES": "1"\n', "") == out


def test_a_build_without_the_foundation_deploys_with_the_same_files_and_secrets(team, sent):
    _, a, _, _, pid = team
    files = {"kaisen.json": json.dumps({"runtime": "python", "start": "python app.py", "database": "mysql"}),
             "app.py": "print(1)\n", "requirements.txt": "uvicorn==0.56.0\n"}
    bid = _new_build(a, pid, files=files)
    assert a.put(f"/kaisen/builds/{bid}/secrets/WEATHER_API_KEY", json={"value": "not-the-password-0123456789"}).status_code == 200
    before = files_of(bid)
    _deployed(a, bid)
    assert files_of(bid) == before == files
    doc = yaml.safe_load(sent[-1].spec)
    assert set(doc["secrets"]) == {"KAISEN_BUNDLE_URL", "WEATHER_API_KEY"} and "FOUNDATION_TRUSTED_PROXIES" not in doc["env"]
    assert set(sent[-1].secrets) == set(doc["secrets"])
    assert appfoundation.sync(db(), bid) == [] and files_of(bid) == files  # the writer is a no-op
    assert db().query(KaisenSecret).filter_by(build_id=bid).count() == 1
    assert a.get(f"/kaisen/builds/{bid}").json()["foundation"] is None
    # no foundation notice in the export either
    r = a.get(f"/kaisen/builds/{bid}/download")
    with tarfile.open(fileobj=io.BytesIO(r.content), mode="r:gz") as t:
        assert not [m.name for m in t.getmembers() if m.name.endswith(appfoundation.NOTICE_PATH)]


def test_the_detail_describes_the_foundation_without_the_password(team, sent):
    _, a, _, _, pid = team
    bid = fd_build(a, pid)
    d = a.get(f"/kaisen/builds/{bid}").json()["foundation"]
    assert d == {"enabled": True, "version": 1, "signup": "closed", "roles": ["editor"], "admin_username": "admin",
                 "password_ready": False, "reveal_path": f"/kaisen/builds/{bid}/foundation-admin"}
    _deployed(a, bid)
    assert a.get(f"/kaisen/builds/{bid}").json()["foundation"]["password_ready"] is True


def test_the_step_budget_is_six_only_with_the_foundation(team):
    _, a, _, _, pid = team
    fd = fd_build(a, pid)
    plain = _new_build(a, pid)
    assert config.KAISEN_MAX_STEPS_PER_RUN_FOUNDATION == 6 and config.KAISEN_MAX_STEPS_PER_RUN == 4
    assert appfoundation.max_steps(db(), fd) == 6 and appfoundation.max_steps(db(), plain) == 4


def test_unused_imports_guard():
    assert KEY and TOKEN and KaisenInbox and FD_MANIFEST


def test_a_build_becoming_web_used_deletes_the_stored_test_password(team, sent):
    from app.kaisen import builder
    from app.kaisen.models import KaisenRun
    _, a, _, _, pid = team
    bid = fd_build(a, pid)
    _deployed(a, bid)
    assert appfoundation.platform_secret(db(), bid, TEST) is not None
    run = db().query(KaisenRun).filter_by(build_id=bid).first()
    builder.note_web_use(db(), run, [{"type": "server_tool_use", "name": "web_search"}])
    db().commit()
    assert appfoundation.platform_secret(db(), bid, TEST) is None  # gone, not just withheld
    assert appfoundation.platform_secret(db(), bid, ADMIN) is not None


def test_enabling_takes_a_restore_point_before_removing_the_builders_clashing_files(team):
    from app.kaisen import snapshots
    _, a, _, _, pid = team
    bid = fd_build(a, pid, sync=False, extra={"foundation/mine.py": "x = 1\n", "foundation.py": "y = 2\n"})
    notes = appfoundation.sync(db(), bid)
    db().commit()
    assert any("restore point was taken first" in n and "foundation/mine.py" in n for n in notes)
    snap = snapshots.newest(db(), bid)
    assert snap is not None and snap.kind == "before_foundation"
    saved = snapshots.load(snap)
    assert saved["foundation/mine.py"] == "x = 1\n" and saved["foundation.py"] == "y = 2\n"
    assert "foundation/mine.py" not in files_of(bid)


def test_the_deploy_path_tells_the_builder_what_the_writer_removed(team, sent):
    _, a, _, _, pid = team
    bid = fd_build(a, pid, sync=False, extra={"foundation.py": "y = 2\n"})
    _deployed(a, bid)
    r = a.get(f"/kaisen/builds/{bid}").json()
    assert any("clashed with the foundation" in i["text"] for i in r["inbox"])


def test_the_deploy_sets_the_platform_lock_hash_for_the_runtime_boot_check(team, sent):
    _, a, _, _, pid = team
    bid = fd_build(a, pid)
    app_id = _deployed(a, bid)
    env = yaml.safe_load(sent[-1].spec)["env"]
    lock = db().query(KaisenFile).filter_by(build_id=bid, path=appfoundation.LOCK_PATH).one().content
    import hashlib
    assert env["KAISEN_FOUNDATION_SHA256"] == hashlib.sha256(lock.encode()).hexdigest() == appfoundation.lock_sha256()
    assert app_env(app_id)["KAISEN_FOUNDATION_SHA256"] == (env["KAISEN_FOUNDATION_SHA256"], False)


def test_no_foundation_env_without_a_foundation_build(team, sent):
    _, a, _, _, pid = team
    bid = _new_build(a, pid)
    _deployed(a, bid)
    assert "KAISEN_FOUNDATION_SHA256" not in yaml.safe_load(sent[-1].spec)["env"]
    assert "KAISEN_FOUNDATION_SHA256" not in deploy_mod.spec_yaml("n", "img", "ab", "p")
