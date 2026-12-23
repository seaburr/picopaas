import pytest
from sqlalchemy import event

from app.db import get_db
from app.main import app as fastapi_app
from tests.conftest import register_and_login

PW = "not-the-password"


def _mk(client, name="demo"):
    r = client.post("/apps", json={"name": name, "image": "ghcr.io/example/demo:1.0", "port": 8080,
                                   "want_db": False, "want_storage": False, "env": []})
    assert r.status_code == 201, r.text
    return r.json()["id"]


@pytest.fixture()
def two(make_client):
    a, b = make_client(), make_client()
    register_and_login(a, "a@example.com", PW)
    register_and_login(b, "b@example.com", PW)
    return a, b


def _count(fn):
    bind = next(fastapi_app.dependency_overrides[get_db]()).get_bind()
    stmts = []

    def _before(conn, cursor, statement, params, context, executemany):
        stmts.append(statement)

    event.listen(bind, "before_cursor_execute", _before)
    try:
        fn()
    finally:
        event.remove(bind, "before_cursor_execute", _before)
    return len(stmts)


def test_bootstrap_matches_underlying_routes(two):
    a, _ = two
    _mk(a)
    r = a.get("/bootstrap")
    assert r.status_code == 200
    assert r.headers["cache-control"] == "no-store"
    body = r.json()
    assert set(body) == {"me", "projects", "banner"}
    assert body["me"] == a.get("/auth/me").json()
    assert body["projects"] == a.get("/projects").json()
    assert body["banner"] == a.get("/api/banner").json()


def test_bootstrap_anonymous_401(make_client):
    assert make_client().get("/bootstrap").status_code == 401


def test_bootstrap_pending_gets_me_and_no_projects(make_client):
    register_and_login(make_client(), "first@example.com", PW)
    c = make_client()
    register_and_login(c, "pend@example.com", PW, approve=False)
    r = c.get("/bootstrap")
    assert r.status_code == 200
    assert r.json()["me"]["status"] == "pending"
    assert r.json()["projects"] == []
    assert c.get("/projects").status_code == 403


def test_bootstrap_other_user_data_not_leaked(two):
    a, b = two
    _mk(a)
    assert [p["id"] for p in b.get("/bootstrap").json()["projects"]] == [p["id"] for p in b.get("/projects").json()]
    assert b.get("/bootstrap").json()["me"]["email"] == "b@example.com"


def test_bootstrap_query_count_not_above_sum(two):
    a, _ = two
    _mk(a)
    boot = _count(lambda: a.get("/bootstrap"))
    parts = _count(lambda: (a.get("/auth/me"), a.get("/projects"), a.get("/api/banner")))
    assert boot <= parts


@pytest.mark.parametrize("path", ["/projects", "/apps", "/auth/me"])
def test_list_etag_304(two, path):
    a, _ = two
    _mk(a)
    r = a.get(path)
    etag = r.headers["etag"]
    assert etag.startswith('W/"')
    assert r.headers["cache-control"] == "private, no-cache"
    again = a.get(path, headers={"If-None-Match": etag})
    assert again.status_code == 304
    assert again.content == b""
    assert again.headers["etag"] == etag
    assert a.get(path, headers={"If-None-Match": '"nope"'}).status_code == 200


def test_app_detail_etag_changes_with_data(two):
    a, _ = two
    app_id = _mk(a)
    r = a.get(f"/apps/{app_id}")
    etag = r.headers["etag"]
    assert a.get(f"/apps/{app_id}", headers={"If-None-Match": etag}).status_code == 304
    assert a.patch(f"/apps/{app_id}", json={"port": 9090}).status_code == 200
    after = a.get(f"/apps/{app_id}", headers={"If-None-Match": etag})
    assert after.status_code == 200
    assert after.headers["etag"] != etag


def test_etag_never_matches_across_users(two):
    a, b = two
    ea = a.get("/projects").headers["etag"]
    assert b.get("/projects", headers={"If-None-Match": ea}).status_code == 200
    assert b.get("/projects").headers["etag"] != ea
    assert b.get("/apps", headers={"If-None-Match": a.get("/apps").headers["etag"]}).status_code == 200


def test_etag_works_with_api_key(two, make_client):
    a, _ = two
    raw = a.post("/api/keys").json()["key"]
    hdr = {"Authorization": f"Bearer {raw}"}
    k = make_client()
    r = k.get("/apps", headers=hdr)
    assert r.status_code == 200
    assert k.get("/apps", headers={**hdr, "If-None-Match": r.headers["etag"]}).status_code == 304
    assert k.get("/bootstrap", headers=hdr).status_code == 200


def test_etag_endpoints_still_401_anonymous(make_client):
    c = make_client()
    for p in ("/projects", "/apps", "/auth/me", "/apps/1"):
        assert c.get(p).status_code == 401


def test_etag_route_vary_keeps_cookie_authorization_and_navigation_keys(two):
    a, _ = two
    r = a.get("/auth/me")
    assert r.headers.get("etag")
    vary = [v.strip().lower() for v in r.headers["vary"].split(",")]
    for want in ("cookie", "authorization", "sec-fetch-mode", "accept"):
        assert vary.count(want) == 1


def test_logout_clears_browser_cache_only(two):
    a, _ = two
    r = a.post("/auth/logout")
    assert r.status_code == 204
    assert r.headers["clear-site-data"] == '"cache"'
