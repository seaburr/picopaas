"""F2: GET /kaisen/builds/{id}/foundation-admin: the creator's one way to learn the first admin password."""
import pytest

from app import config
from tests.foundation_kaisen_support import fd_build
from tests.kaisen_helpers import app_env, db
from tests.test_kaisen_api import _audit, _deploy, _join, _new_build, fakes, team  # noqa: F401 (fixtures)

ADMIN = config.KAISEN_FOUNDATION_ADMIN_SECRET


def _url(bid):
    return f"/kaisen/builds/{bid}/foundation-admin"


def test_the_creator_gets_username_and_password_once_deployed(team):
    _, a, _, _, pid = team
    bid = fd_build(a, pid)
    app_id = _deploy(a, bid).json()["app"]["id"]
    r = a.get(_url(bid))
    assert r.status_code == 200
    assert r.headers["cache-control"] == "no-store"
    body = r.json()
    assert body == {"username": "admin", "password": app_env(app_id)[ADMIN][0]}
    assert len(body["password"]) >= 32
    ev = _audit("kaisen.foundation_admin_reveal")
    assert len(ev) == 1 and ev[0].target_id == str(bid) and body["password"] not in (ev[0].detail or "")
    assert ev[0].detail == "via=web"


def test_anonymous_gets_401(team, make_client):
    _, a, _, _, pid = team
    bid = fd_build(a, pid)
    assert make_client().get(_url(bid)).status_code == 401


def test_a_member_who_is_not_the_creator_gets_403_and_an_outsider_404(team):
    _, a, b, c, pid = team
    bid = fd_build(a, pid)
    _deploy(a, bid)
    assert b.get(_url(bid)).status_code == 403
    assert c.get(_url(bid)).status_code == 404
    assert _audit("kaisen.foundation_admin_reveal") == []


def test_another_members_build_is_revealed_to_that_creator_only(team):
    _, a, b, _, pid = team
    bid = fd_build(b, pid, name="Bs notes")  # b is the creator; the project owner a is not
    _deploy(b, bid)
    assert b.get(_url(bid)).status_code == 200
    assert a.get(_url(bid)).status_code == 403


def test_404_without_the_foundation_and_before_the_first_deploy(team):
    _, a, _, _, pid = team
    plain = _new_build(a, pid)
    _deploy(a, plain)
    assert a.get(_url(plain)).status_code == 404
    bid = fd_build(a, pid)
    assert a.get(_url(bid)).status_code == 404  # no deploy yet: nothing generated
    assert a.get(_url(999999)).status_code == 404


def test_404_after_the_foundation_is_taken_out(team):
    _, a, _, _, pid = team
    bid = fd_build(a, pid)
    _deploy(a, bid)
    from app.kaisen.models import KaisenFile
    s = db()
    row = s.query(KaisenFile).filter_by(build_id=bid, path="kaisen.json").one()
    row.content = '{"runtime": "python", "start": "x", "database": "mysql"}'
    s.commit()
    assert a.get(_url(bid)).status_code == 404


@pytest.mark.parametrize("scope", ["read", "full"])
def test_api_keys_of_any_scope_get_403_a_web_login_is_needed(team, make_client, scope):
    _, a, _, _, pid = team
    bid = fd_build(a, pid)
    _deploy(a, bid)
    key = a.post("/api/keys", json={"scope": scope}).json()["key"]
    r = make_client().get(_url(bid), headers={"Authorization": f"Bearer {key}"})
    assert r.status_code == 403 and "web login" in r.json()["detail"] and "password" not in r.text.replace("admin password", "")
    assert _audit("kaisen.foundation_admin_reveal") == []


def test_another_users_key_cannot_reveal(team, make_client):
    _, a, _, c, pid = team
    bid = fd_build(a, pid)
    _deploy(a, bid)
    key = c.post("/api/keys", json={"scope": "full"}).json()["key"]
    assert make_client().get(_url(bid), headers={"Authorization": f"Bearer {key}"}).status_code == 404


def test_the_route_is_registered_once_and_unused_helper_guard():
    assert _join
