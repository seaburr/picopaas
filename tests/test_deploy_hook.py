"""Inbound deploy hook: token lifecycle, the public trigger, repo lock, rate limits, suspension."""
import pytest

from app import config, models, ratelimit
from app.dependencies import get_registry
from app.main import app as fastapi_app
from app.providers.fake import FakeRegistry
from app.security import hash_api_key
from tests.conftest import register_and_login

REPO = "ghcr.io/example/demo"
TAG = f"{REPO}:latest"
D1 = "sha256:" + "1" * 64
D2 = "sha256:" + "2" * 64
OTHER = "ghcr.io/evil/other"


@pytest.fixture()
def reg():
    r = FakeRegistry(default_size_bytes=1024, digests={TAG: D1})
    fastapi_app.dependency_overrides[get_registry] = lambda: r
    return r


@pytest.fixture()
def owned(make_client, reg):
    c = make_client()
    register_and_login(c, "owner@example.com")
    resp = c.post("/apps", json={"name": "demo", "image": TAG, "port": 8080})
    assert resp.status_code == 201, resp.text
    return c, resp.json()["id"]


def _row(db_session, app_id):
    db_session.expire_all()
    return db_session.get(models.App, app_id)


def _make_hook(c, app_id):
    r = c.post(f"/apps/{app_id}/deploy-hook")
    assert r.status_code == 201, r.text
    return r.json()


def _token_path(token):
    return f"/hooks/deploy/{token}"


# --- management ---

def test_create_shows_token_once_and_stores_only_a_hash(owned, db_session):
    c, app_id = owned
    out = _make_hook(c, app_id)
    assert out["token"].startswith(config.DEPLOY_HOOK_PREFIX) and len(out["token"]) == len(config.DEPLOY_HOOK_PREFIX) + 64
    assert out["url"].endswith(f"/hooks/deploy/{out['token']}")
    row = _row(db_session, app_id)
    assert row.deploy_hook_hash == hash_api_key(out["token"])  # same sha256 scheme as API keys
    assert out["token"] not in (row.deploy_hook_hash, row.deploy_hook_prefix)
    got = c.get(f"/apps/{app_id}/deploy-hook").json()
    assert got["enabled"] is True and got["prefix"] == out["prefix"] and "token" not in got and "url" not in got
    assert db_session.query(models.AuditLog).filter_by(action="app.deploy_hook_create").count() == 1


def test_status_when_none(owned):
    c, app_id = owned
    assert c.get(f"/apps/{app_id}/deploy-hook").json() == {
        "enabled": False, "prefix": None, "created_at": None, "last_triggered_at": None}


def test_rotation_invalidates_the_old_token(owned, make_client, db_session):
    c, app_id = owned
    old = _make_hook(c, app_id)["token"]
    new = _make_hook(c, app_id)["token"]
    assert old != new
    anon = make_client()
    assert anon.post(_token_path(old)).status_code == 404
    assert anon.post(_token_path(new)).status_code == 200
    assert db_session.query(models.AuditLog).filter_by(action="app.deploy_hook_rotate").count() == 1


def test_revoke_stops_the_hook(owned, make_client, db_session):
    c, app_id = owned
    token = _make_hook(c, app_id)["token"]
    assert c.delete(f"/apps/{app_id}/deploy-hook").status_code == 204
    assert make_client().post(_token_path(token)).status_code == 404
    row = _row(db_session, app_id)
    assert row.deploy_hook_hash is None and row.deploy_hook_prefix is None
    assert db_session.query(models.AuditLog).filter_by(action="app.deploy_hook_revoke").count() == 1
    assert c.delete(f"/apps/{app_id}/deploy-hook").status_code == 204  # idempotent


def test_management_needs_login(owned, make_client):
    _, app_id = owned
    anon = make_client()
    for method in ("get", "post", "delete"):
        assert getattr(anon, method)(f"/apps/{app_id}/deploy-hook").status_code == 401


def test_other_user_gets_404(owned, make_client):
    _, app_id = owned
    other = make_client()
    register_and_login(other, "other@example.com")
    for method in ("get", "post", "delete"):
        assert getattr(other, method)(f"/apps/{app_id}/deploy-hook").status_code == 404


def test_api_key_cannot_mint_or_revoke_a_hook(owned, make_client):
    c, app_id = owned
    key = c.post("/api/keys").json()["key"]
    k = make_client()
    h = {"Authorization": f"Bearer {key}"}
    assert k.post(f"/apps/{app_id}/deploy-hook", headers=h).status_code == 403
    assert k.delete(f"/apps/{app_id}/deploy-hook", headers=h).status_code == 403
    assert k.get(f"/apps/{app_id}/deploy-hook", headers=h).status_code == 200  # metadata only


def test_unknown_app_404(owned):
    c, _ = owned
    assert c.post("/apps/99999/deploy-hook").status_code == 404


# --- trigger ---

def test_trigger_unchanged_tag_is_a_noop_check(owned, make_client, db_session):
    c, app_id = owned
    token = _make_hook(c, app_id)["token"]
    r = make_client().post(_token_path(token))
    assert r.status_code == 200 and r.json()["result"] == "unchanged" and r.json()["image"] == TAG
    row = _row(db_session, app_id)
    assert row.deploy_hook_last_at is not None
    ev = db_session.query(models.AuditLog).filter_by(action="app.deploy_hook_trigger").one()
    assert ev.actor_id is None and ev.target_id == str(app_id) and token not in (ev.detail or "") + (ev.actor_email or "")


def test_trigger_picks_up_a_moved_tag_and_queues_rollout(owned, make_client, db_session, reg):
    c, app_id = owned
    token = _make_hook(c, app_id)["token"]
    row = _row(db_session, app_id)
    row.status = "running"
    db_session.commit()
    reg.digests[TAG] = D2  # CI pushed a new image under the same tag
    r = make_client().post(_token_path(token))
    assert r.status_code == 200 and r.json()["result"] == "updated"
    row = _row(db_session, app_id)
    assert row.image_digest == D2 and row.status == "pending"  # the reconciler's health gate and rollback take over


def test_trigger_with_tag_moves_within_the_repo(owned, make_client, db_session):
    c, app_id = owned
    token = _make_hook(c, app_id)["token"]
    r = make_client().post(_token_path(token), json={"tag": "v1.2.3"})
    assert r.status_code == 200 and r.json()["image"] == f"{REPO}:v1.2.3"
    row = _row(db_session, app_id)
    assert row.image == f"{REPO}:v1.2.3" and row.status == "pending" and row.image_digest


def test_trigger_with_digest_pins_within_the_repo(owned, make_client, db_session):
    c, app_id = owned
    token = _make_hook(c, app_id)["token"]
    r = make_client().post(_token_path(token), json={"digest": D2})
    assert r.status_code == 200 and r.json()["image"] == f"{REPO}@{D2}"
    row = _row(db_session, app_id)
    assert row.image == f"{REPO}@{D2}" and row.image_digest == D2


@pytest.mark.parametrize("body", [
    {"tag": f"{OTHER}:v1"}, {"tag": "a/b"}, {"tag": "evil.example.com/x:1"}, {"tag": "v1@sha256:" + "a" * 64},
    {"tag": ""}, {"tag": "x" * (config.DEPLOY_HOOK_TAG_MAX + 1)}, {"tag": 5}, {"digest": "sha256:short"},
    {"digest": f"{OTHER}@{D2}"}, {"tag": "v1", "digest": D2}, {"image": f"{OTHER}:v1"}, {"repo": OTHER}, ["v1"],
])
def test_repo_lock_and_validation(owned, make_client, db_session, body):
    c, app_id = owned
    token = _make_hook(c, app_id)["token"]
    r = make_client().post(_token_path(token), json=body)
    assert r.status_code == 422, r.text
    row = _row(db_session, app_id)
    assert row.image == TAG  # nothing changed


def test_trigger_to_a_missing_tag_is_refused_and_changes_nothing(owned, make_client, db_session, reg):
    c, app_id = owned
    token = _make_hook(c, app_id)["token"]
    reg.missing.add(f"{REPO}:nope")
    r = make_client().post(_token_path(token), json={"tag": "nope"})
    assert r.status_code == 422 and _row(db_session, app_id).image == TAG


def test_oversize_image_is_refused(owned, make_client, db_session, reg):
    c, app_id = owned
    token = _make_hook(c, app_id)["token"]
    reg.sizes[f"{REPO}:big"] = config.MAX_IMAGE_SIZE_BYTES + 1024 * 1024
    assert make_client().post(_token_path(token), json={"tag": "big"}).status_code == 422
    assert _row(db_session, app_id).image == TAG


def test_registry_outage_is_502(owned, make_client, reg):
    c, app_id = owned
    token = _make_hook(c, app_id)["token"]
    reg.failing.add(TAG)
    assert make_client().post(_token_path(token)).status_code == 502


@pytest.mark.parametrize("token", [
    "nope", config.DEPLOY_HOOK_PREFIX + "0" * 64, config.DEPLOY_HOOK_PREFIX + "0" * 63, "pp_sk_" + "0" * 64,
    config.DEPLOY_HOOK_PREFIX + "Z" * 64, "a" * 500,
])
def test_invalid_tokens_get_one_generic_404(owned, make_client, token):
    anon = make_client()
    r = anon.post(_token_path(token))
    assert r.status_code == 404 and r.json() == {"detail": "Not found."}
    # a body doesn't change the answer, and a revoked token looks the same as one that never existed
    assert anon.post(_token_path(token), json={"tag": "v1"}).json() == r.json()


def test_a_revoked_and_a_never_issued_token_look_identical(owned, make_client):
    c, app_id = owned
    token = _make_hook(c, app_id)["token"]
    c.delete(f"/apps/{app_id}/deploy-hook")
    anon = make_client()
    a = anon.post(_token_path(token))
    b = anon.post(_token_path(config.DEPLOY_HOOK_PREFIX + "f" * 64))
    assert (a.status_code, a.json()) == (b.status_code, b.json())


def test_a_hook_only_reaches_its_own_app(owned, make_client, db_session):
    c, app_id = owned
    other = make_client()
    register_and_login(other, "second@example.com")
    made = other.post("/apps", json={"name": "second", "image": f"{OTHER}:1", "port": 8080})
    assert made.status_code == 201, made.text
    other_id = made.json()["id"]
    token = _make_hook(c, app_id)["token"]
    make_client().post(_token_path(token), json={"tag": "v9"})
    assert _row(db_session, other_id).image == f"{OTHER}:1"


def test_deleted_app_hook_is_404(owned, make_client):
    c, app_id = owned
    token = _make_hook(c, app_id)["token"]
    assert c.delete(f"/apps/{app_id}").status_code == 204
    assert make_client().post(_token_path(token)).status_code == 404


# --- suspension and sleep ---

def test_suspended_app_refuses_the_hook(owned, make_client, db_session):
    c, app_id = owned
    token = _make_hook(c, app_id)["token"]
    row = _row(db_session, app_id)
    row.status = "suspended"
    db_session.commit()
    r = make_client().post(_token_path(token), json={"tag": "v2"})
    assert r.status_code == 409 and "suspended" in r.json()["detail"]
    assert _row(db_session, app_id).image == TAG


def test_suspended_project_refuses_the_hook(owned, make_client, db_session):
    c, app_id = owned
    token = _make_hook(c, app_id)["token"]
    project = db_session.get(models.Project, _row(db_session, app_id).project_id)
    project.status = "suspended"
    db_session.commit()
    assert make_client().post(_token_path(token)).status_code == 409


def test_suspended_owner_refuses_the_hook(owned, make_client, db_session):
    c, app_id = owned
    token = _make_hook(c, app_id)["token"]
    owner = db_session.get(models.User, _row(db_session, app_id).owner_id)
    owner.status = "suspended"
    db_session.commit()
    assert make_client().post(_token_path(token)).status_code == 409


def test_sleeping_app_refuses_the_hook_with_a_clear_message(owned, make_client, db_session):
    c, app_id = owned
    token = _make_hook(c, app_id)["token"]
    assert c.post(f"/apps/{app_id}/sleep").status_code == 200
    r = make_client().post(_token_path(token), json={"tag": "v2"})
    assert r.status_code == 409 and "asleep" in r.json()["detail"] and "Wake" in r.json()["detail"]
    assert _row(db_session, app_id).image == TAG


# --- rate limits ---

@pytest.fixture()
def limiter_on(monkeypatch):
    monkeypatch.setattr(config, "RATE_LIMIT_ENABLED", True)


def test_unknown_token_guessing_is_throttled_per_ip(owned, make_client, limiter_on, monkeypatch):
    monkeypatch.setattr(config, "DEPLOY_HOOK_INVALID_MAX", 3)
    anon = make_client()
    codes = [anon.post(_token_path(config.DEPLOY_HOOK_PREFIX + f"{i:064x}")).status_code for i in range(5)]
    assert codes[:3] == [404, 404, 404] and codes[3:] == [429, 429]


def test_per_ip_cap_applies_to_valid_tokens_too(owned, make_client, limiter_on, monkeypatch):
    c, app_id = owned
    token = _make_hook(c, app_id)["token"]
    monkeypatch.setattr(config, "DEPLOY_HOOK_IP_MAX", 2)
    anon = make_client()
    codes = [anon.post(_token_path(token)).status_code for _ in range(3)]
    assert codes == [200, 200, 429]


def test_per_hook_cap_holds_across_ips(owned, make_client, limiter_on, monkeypatch):
    c, app_id = owned
    token = _make_hook(c, app_id)["token"]
    monkeypatch.setattr(config, "DEPLOY_HOOK_TOKEN_MAX", 2)
    codes = []
    for i in range(3):
        r = make_client().post(_token_path(token), headers={"X-Forwarded-For": f"203.0.113.{i}"})
        codes.append(r.status_code)
    assert codes == [200, 200, 429]
    assert r.headers.get("retry-after")


def test_rate_limit_defaults_come_from_config():
    assert config.DEPLOY_HOOK_IP_MAX > config.DEPLOY_HOOK_TOKEN_MAX > 0 and config.DEPLOY_HOOK_INVALID_MAX > 0
    assert ratelimit.check_deploy_hook_ip  # exported helper exists


# --- secrecy ---

def test_token_never_reaches_logs(owned):
    from app import log_redact, logging_setup
    c, app_id = owned
    token = _make_hook(c, app_id)["token"]
    assert token not in logging_setup.scrub_request_path(_token_path(token))
    assert token not in log_redact.redact_line(f"POST {_token_path(token)} 200")


# --- K217 owner-only management and creator-bound lifetime; K218 bearer form ---

def _add_member(db_session, make_client, app_id, role):
    other = make_client()
    email = f"{role}-extra@example.com"
    register_and_login(other, email)
    user = db_session.query(models.User).filter_by(email=email).one()
    pid = _row(db_session, app_id).project_id
    db_session.add(models.ProjectMember(project_id=pid, user_id=user.id, role=role))
    db_session.commit()
    return other, user, pid


def test_plain_member_can_see_but_not_manage_the_hook(owned, make_client, db_session):
    c, app_id = owned
    token = _make_hook(c, app_id)["token"]
    member, _, _ = _add_member(db_session, make_client, app_id, "member")
    assert member.get(f"/apps/{app_id}/deploy-hook").status_code == 200
    assert member.post(f"/apps/{app_id}/deploy-hook").status_code == 403
    assert member.delete(f"/apps/{app_id}/deploy-hook").status_code == 403
    assert make_client().post(_token_path(token)).status_code == 200  # untouched


def test_second_project_owner_can_rotate(owned, make_client, db_session):
    c, app_id = owned
    _make_hook(c, app_id)
    co_owner, user, _ = _add_member(db_session, make_client, app_id, "owner")
    assert co_owner.post(f"/apps/{app_id}/deploy-hook").status_code == 201
    assert _row(db_session, app_id).deploy_hook_created_by == user.id


def test_hook_dies_when_its_creator_stops_being_an_owner(owned, make_client, db_session):
    c, app_id = owned
    token = _make_hook(c, app_id)["token"]
    co, user, pid = _add_member(db_session, make_client, app_id, "owner")
    token = co.post(f"/apps/{app_id}/deploy-hook").json()["token"]
    db_session.query(models.ProjectMember).filter_by(project_id=pid, user_id=user.id).update({"role": "member"})
    db_session.commit()
    anon = make_client()
    assert anon.post(_token_path(token)).status_code == 404
    row = _row(db_session, app_id)
    assert row.deploy_hook_hash is None and row.deploy_hook_created_by is None  # revoked for good


def test_hook_dies_when_its_creator_is_removed_from_the_project(owned, make_client, db_session):
    c, app_id = owned
    co, user, pid = _add_member(db_session, make_client, app_id, "owner")
    token = co.post(f"/apps/{app_id}/deploy-hook").json()["token"]
    db_session.query(models.ProjectMember).filter_by(project_id=pid, user_id=user.id).delete()
    db_session.commit()
    assert make_client().post(_token_path(token)).status_code == 404
    assert _row(db_session, app_id).deploy_hook_hash is None


def test_hook_of_a_suspended_creator_refuses_until_restored(owned, make_client, db_session):
    c, app_id = owned
    co, user, _ = _add_member(db_session, make_client, app_id, "owner")
    token = co.post(f"/apps/{app_id}/deploy-hook").json()["token"]
    user.status = "suspended"
    db_session.commit()
    assert make_client().post(_token_path(token)).status_code == 409
    user.status = "active"
    db_session.commit()
    assert make_client().post(_token_path(token)).status_code == 200


def test_bearer_header_form_works_and_matches_the_path_form(owned, make_client, db_session):
    c, app_id = owned
    token = _make_hook(c, app_id)["token"]
    anon = make_client()
    r = anon.post("/hooks/deploy", headers={"Authorization": f"Bearer {token}"}, json={"tag": "v3"})
    assert r.status_code == 200 and r.json()["image"] == f"{REPO}:v3"
    assert _row(db_session, app_id).image == f"{REPO}:v3"


@pytest.mark.parametrize("headers", [
    {}, {"Authorization": "Bearer nope"}, {"Authorization": "Basic abc"}, {"Authorization": "Bearer "},
    {"Authorization": "Bearer " + config.DEPLOY_HOOK_PREFIX + "0" * 64},
])
def test_bearer_form_misses_get_the_same_404(owned, make_client, headers):
    r = make_client().post("/hooks/deploy", headers=headers)
    assert r.status_code == 404 and r.json() == {"detail": "Not found."}


def test_bearer_form_shares_the_rate_limits(owned, make_client, limiter_on, monkeypatch):
    c, app_id = owned
    token = _make_hook(c, app_id)["token"]
    monkeypatch.setattr(config, "DEPLOY_HOOK_IP_MAX", 2)
    anon = make_client()
    h = {"Authorization": f"Bearer {token}"}
    assert [anon.post("/hooks/deploy", headers=h).status_code for _ in range(3)] == [200, 200, 429]
    assert anon.post(_token_path(token)).status_code == 429  # same per-IP bucket as the path form


def test_hook_tag_and_digest_reject_a_trailing_newline():
    from app import deploy_hook
    assert deploy_hook.TAG_RE.match("latest\n") is None and deploy_hook.TAG_RE.match("latest") is not None
    assert deploy_hook.DIGEST_RE.match("sha256:" + "a" * 64 + "\n") is None
    assert deploy_hook.TOKEN_RE.match(config.DEPLOY_HOOK_PREFIX + "a" * 64 + "\n") is None
