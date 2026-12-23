"""GET /projects/{id}/kaisen/spend: windows, per-build rows, project-level row, member visibility, authz, query count."""
from datetime import datetime, timedelta, timezone

import pytest
from sqlalchemy import event

from app import models
from app.kaisen.models import KaisenBuild, KaisenEvent, KaisenRun
from tests.conftest import register_and_login
from tests.kaisen_helpers import KEY, db


def _now():
    return datetime.now(timezone.utc).replace(tzinfo=None)


@pytest.fixture()
def team(make_client):
    def user(email):
        c = make_client()
        register_and_login(c, email)
        return c
    user("admin@example.com")
    a, b, c = user("a@example.com"), user("b@example.com"), user("c@example.com")
    pid = a.post("/projects", json={"name": "Team"}).json()["id"]
    inv = a.post(f"/projects/{pid}/invites", json={"role": "member"}).json()
    assert b.post(f"/invites/{inv['token']}/accept").status_code == 200
    assert a.put(f"/projects/{pid}/kaisen", json={"anthropic_key": KEY}).status_code == 200
    return a, b, c, pid


def _uid(email):
    return db().query(models.User).filter_by(email=email).one().id


def _build(c, pid, name):
    r = c.post("/kaisen/builds", json={"project_id": pid, "name": name, "brief": "A tiny todo list"})
    assert r.status_code == 201, r.text
    return r.json()["id"]


def _event(pid, bid, usd, ago, user_email="a@example.com", run=None):
    s = db()
    s.add(KaisenEvent(project_id=pid, build_id=bid, run_id=run, user_id=_uid(user_email), model="m", usd=usd,
                      at=_now() - ago))
    s.commit()


def _run(bid):
    s = db()
    r = KaisenRun(build_id=bid)
    s.add(r)
    s.commit()
    return r.id


def _get(c, pid, **q):
    return c.get(f"/projects/{pid}/kaisen/spend", params=q)


def test_empty_project(team):
    a, _, _, pid = team
    r = _get(a, pid)
    assert r.status_code == 200
    j = r.json()
    assert j["window"] == "7d" and j["totals"] == {"1d": 0.0, "7d": 0.0, "30d": 0.0}
    assert j["builds"] == [] and j["project_level"]["usd"] == 0.0 and len(j["daily"]) == 30


def test_window_boundaries(team):
    a, _, _, pid = team
    bid = _build(a, pid, "One")
    _event(pid, bid, 1.0, timedelta(hours=23))
    _event(pid, bid, 2.0, timedelta(days=1, hours=1))
    _event(pid, bid, 4.0, timedelta(days=6, hours=23))
    _event(pid, bid, 8.0, timedelta(days=7, hours=1))
    _event(pid, bid, 16.0, timedelta(days=31))
    j = _get(a, pid).json()
    assert j["totals"] == {"1d": 1.0, "7d": 7.0, "30d": 15.0}
    assert j["builds"][0]["usd"] == 7.0
    assert _get(a, pid, window="1d").json()["builds"][0]["usd"] == 1.0
    assert _get(a, pid, window="30d").json()["builds"][0]["usd"] == 15.0
    assert round(sum(d["usd"] for d in _get(a, pid, window="30d").json()["daily"]), 2) >= 7.0


def test_build_to_app_mapping_and_deleted_app(team):
    a, _, _, pid = team
    b1, b2, b3 = (_build(a, pid, n) for n in ("Has app", "Gone app", "No app"))
    s = db()
    apps = []
    for n in ("preview-one", "preview-two"):
        ap = models.App(owner_id=_uid("a@example.com"), project_id=pid, name=n, hostname=f"{n}-h", image="ghcr.io/example/x:1",
                        port=8080, status="running")
        s.add(ap)
        apps.append(ap)
    s.commit()
    s.get(KaisenBuild, b1).app_id = apps[0].id
    s.get(KaisenBuild, b2).app_id = apps[1].id
    apps[1].deleted_at = _now()
    s.commit()
    r1, r1b = _run(b1), _run(b1)
    _event(pid, b1, 3.0, timedelta(hours=1), run=r1)
    _event(pid, b1, 1.0, timedelta(hours=2), run=r1)
    _event(pid, b1, 1.0, timedelta(hours=3), run=r1b)
    _event(pid, b2, 2.0, timedelta(hours=1))
    _event(pid, b3, 1.0, timedelta(hours=1))
    rows = {r["build_id"]: r for r in _get(a, pid).json()["builds"]}
    assert rows[b1]["app_name"] == "preview-one" and rows[b1]["app_id"] == apps[0].id
    assert rows[b1]["usd"] == 5.0 and rows[b1]["runs"] == 2 and rows[b1]["build_title"] == "Has app"
    assert rows[b1]["last_run_at"]
    assert rows[b2]["app_id"] is None and rows[b2]["app_name"] is None and rows[b2]["usd"] == 2.0
    assert rows[b3]["app_id"] is None
    assert [r["build_id"] for r in _get(a, pid).json()["builds"]][0] == b1  # biggest spender first


def test_project_level_spend_is_not_a_build_row(team):
    a, _, _, pid = team
    _event(pid, None, 0.5, timedelta(hours=1))
    j = _get(a, pid).json()
    assert j["builds"] == [] and j["project_level"]["usd"] == 0.5 and j["project_level"]["calls"] == 1
    assert j["totals"]["1d"] == 0.5


def test_member_visibility(team):
    a, b, _, pid = team
    bid = _build(a, pid, "Shared")
    _event(pid, bid, 2.0, timedelta(hours=1), "a@example.com")
    _event(pid, bid, 1.0, timedelta(hours=1), "b@example.com")
    owner = _get(a, pid).json()
    assert owner["members_scope"] == "all"
    assert {m["email"]: m["usd"] for m in owner["members"]} == {"a@example.com": 2.0, "b@example.com": 1.0}
    member = _get(b, pid).json()
    assert member["members_scope"] == "self"
    assert [(m["email"], m["usd"]) for m in member["members"]] == [("b@example.com", 1.0)]
    assert member["totals"] == owner["totals"] and member["builds"][0]["usd"] == 3.0


def test_authz_and_validation(team, make_client):
    a, b, c, pid = team
    assert _get(c, pid).status_code == 404
    assert _get(make_client(), pid).status_code == 401
    assert _get(a, pid, window="90d").status_code == 422
    assert _get(a, 99999).status_code == 404
    key = a.post("/api/keys", json={"scope": "read"}).json()["key"]
    k = make_client()
    assert k.get(f"/projects/{pid}/kaisen/spend", headers={"Authorization": f"Bearer {key}"}).status_code == 200


def test_query_count_is_flat(team):
    a, _, _, pid = team
    engine = db().get_bind()

    def count():
        stmts = []
        fn = lambda conn, cur, stmt, *x: stmts.append(stmt)  # noqa: E731
        event.listen(engine, "before_cursor_execute", fn)
        try:
            assert _get(a, pid).status_code == 200
        finally:
            event.remove(engine, "before_cursor_execute", fn)
        return len(stmts)

    _event(pid, _build(a, pid, "first"), 1.0, timedelta(hours=1))
    few = count()
    for i in range(8):
        _event(pid, _build(a, pid, f"b{i}"), 1.0, timedelta(hours=1))
    assert count() <= few
