import json

import pytest
from sqlalchemy import func, select

from tests.foundation_support import ADMIN_NEW, HDR, admin_client, client, make_app, settled_user
from foundation import config as C  # noqa: E402
from foundation import db as D  # noqa: E402
from foundation.telemetry import Redactor  # noqa: E402

SECRET = "not-the-secret-value-9999"


def rows(fd, t):
    with fd.db.engine.connect() as c:
        return list(c.execute(select(t)))


def tel_app(tmp_path, **kw):
    app, fd = make_app(tmp_path, **kw)

    @app.get("/items/{item_id}")
    def item(item_id: int):
        return {"id": item_id}

    @app.get("/boom/{n}")
    def boom(n: int):
        raise RuntimeError(f"failed with {SECRET} and password=hunter22")

    return app, fd


def c500(app):
    from fastapi.testclient import TestClient
    return TestClient(app, base_url="https://testserver", follow_redirects=False, raise_server_exceptions=False)


def test_counts_per_route_template_status_class_and_latency(tmp_path):
    app, fd = tel_app(tmp_path)
    c = client(app)
    for i in (1, 2, 3):
        assert c.get(f"/items/{i}").status_code == 200
    assert c.get("/items/zzz").status_code == 422
    fd.telemetry.flush()
    r = {x.route: x for x in rows(fd, D.tel_requests)}
    assert set(r) == {"/items/{item_id}"}
    x = r["/items/{item_id}"]
    assert (x.n, x.s2, x.s4, x.s5) == (4, 3, 1, 0)
    assert sum(getattr(x, f"l{i}") for i in range(8)) == 4


def test_unmatched_paths_count_as_other_not_raw_path(tmp_path):
    app, fd = tel_app(tmp_path)
    c = client(app)
    for i in range(5):
        assert c.get(f"/nope/{i}").status_code == 404
    fd.telemetry.flush()
    got = rows(fd, D.tel_requests)
    assert [(x.route, x.n, x.s4) for x in got] == [("other", 5, 5)]


def test_token_pages_are_templated_and_health_is_not_counted(tmp_path):
    app, fd = tel_app(tmp_path)
    c = client(app)
    c.get("/invite/abcdefghijklmnop")
    c.get("/__foundation/health")
    fd.telemetry.flush()
    routes = {x.route for x in rows(fd, D.tel_requests)}
    assert routes == {"/invite/{token}"}
    assert not any("abcdefgh" in x for x in routes)


def test_route_cardinality_cap_rolls_into_other(tmp_path, monkeypatch):
    app, fd = tel_app(tmp_path)
    monkeypatch.setattr(C, "TEL_MAX_ROUTES", 2)
    t = fd.telemetry
    seen = [t.route_template({"route": type("R", (), {"path_format": f"/r{i}/{{x}}"})()}) for i in range(4)]
    assert seen == ["/r0/{x}", "/r1/{x}", "other", "other"]
    again = t.route_template({"route": type("R", (), {"path_format": "/r0/{x}"})()})
    assert again == "/r0/{x}"


def test_unhandled_exception_stores_type_and_frames_never_the_message(tmp_path):
    app, fd = tel_app(tmp_path, env={"KAISEN_ADMIN_PASSWORD": SECRET, "FOUNDATION_ADMIN_PASSWORD": "not-the-password-0000"})
    c = c500(app)
    assert c.get("/boom/1").status_code == 500
    assert c.get("/boom/2").status_code == 500
    fd.telemetry.flush()
    errs = rows(fd, D.tel_errors)
    assert len(errs) == 1 and errs[0].n == 2
    e = errs[0]
    assert e.etype == "builtins.RuntimeError" and e.route == "/boom/{n}"
    frames = json.loads(e.frames)
    assert frames and all(len(f) == 3 and isinstance(f[1], int) for f in frames)
    assert any(f[2] == "boom" for f in frames)
    blob = json.dumps([tuple(r) for r in rows(fd, D.tel_errors)] + [tuple(r) for r in rows(fd, D.tel_requests)])
    assert SECRET not in blob and "hunter22" not in blob and "failed with" not in blob
    assert rows(fd, D.tel_requests)[0].s5 == 2


def test_secret_env_values_are_redacted_in_stored_text(tmp_path):
    app, fd = tel_app(tmp_path, env={"S3_SECRET_KEY": SECRET, "FOUNDATION_ADMIN_PASSWORD": "not-the-password-0000"})
    assert fd.telemetry.redact(f"x{SECRET}y") == f"x{C.TEL_REDACTED}y"
    fd.telemetry.track("signup", note=f"code {SECRET}")
    ev = rows(fd, D.tel_events)[0]
    assert SECRET not in ev.props and C.TEL_REDACTED in ev.props


def test_redact_runs_before_the_cap():
    r = Redactor({"DB_PASSWORD": "abcdefghijkl"})
    assert r("1234abcdefghijkl", 10) == "1234[redac"
    assert Redactor({"DB_PASSWORD": "short"})("short") == "short"  # too short to redact safely
    assert Redactor({"OTHER": "abcdefghijkl"})("abcdefghijkl") == "abcdefghijkl"


def test_error_group_cap_keeps_newest(tmp_path, monkeypatch):
    app, fd = tel_app(tmp_path)
    monkeypatch.setattr(C, "TEL_MAX_ERROR_GROUPS", 3)
    for i in range(6):
        fd.now = lambda i=i: 1_700_000_000 + i
        fd.telemetry.record_error(type(f"E{i}", (Exception,), {})("m"), "/x")
    fd.telemetry._errors.prune()
    got = rows(fd, D.tel_errors)
    assert len(got) == 3
    assert min(x.last_seen for x in got) == 1_700_000_003


def test_error_byte_budget_prunes(tmp_path, monkeypatch):
    app, fd = tel_app(tmp_path)
    monkeypatch.setattr(C, "TEL_ERRORS_BUDGET_BYTES", 3000)
    for i in range(30):
        fd.now = lambda i=i: 1_700_000_000 + i
        fd.telemetry.record_error(type(f"Err{i}", (Exception,), {})("m"), f"/x{i}")
    fd.telemetry._errors.prune()
    with fd.db.engine.connect() as c:
        total = c.execute(select(func.sum(D.tel_errors.c.size))).scalar()
    assert total <= 3000


def test_track_validation():
    from foundation.telemetry import Telemetry
    v = Telemetry.validate_event
    assert v("signup.done", {"plan": "free", "n": 3, "f": 1.5}) == {"plan": "free", "n": 3, "f": 1.5}
    assert v("a", {"s": "x" * 500})["s"] == "x" * C.TEL_EVENT_PROP_CHARS
    for bad in ("", "Upper", "a b", "x" * 65, 5, "a-b"):
        with pytest.raises(ValueError):
            v(bad, {})
    with pytest.raises(ValueError):
        v("a", {f"p{i}": 1 for i in range(9)})
    for bad_props in ({"Bad": 1}, {"ok": True}, {"ok": None}, {"ok": [1]}, {"ok": float("nan")}, {"ok": 2 ** 70}):
        with pytest.raises(ValueError):
            v("a", bad_props)


def test_track_counts_per_day_and_stores_raw(tmp_path):
    app, fd = tel_app(tmp_path)
    fd.telemetry.track("signup_completed", plan="free")
    fd.telemetry.track("signup_completed", plan="pro")
    assert [(x.name, x.n) for x in rows(fd, D.tel_event_days)] == [("signup_completed", 2)]
    raw = rows(fd, D.tel_events)
    assert [json.loads(x.props) for x in raw] == [{"plan": "free"}, {"plan": "pro"}]


def test_track_name_cardinality_cap(tmp_path, monkeypatch):
    app, fd = tel_app(tmp_path)
    monkeypatch.setattr(C, "TEL_MAX_EVENT_NAMES", 2)
    for n in ("a", "b", "c", "d"):
        fd.telemetry.track(n)
    assert {(x.name, x.n) for x in rows(fd, D.tel_event_days)} == {("a", 1), ("b", 1), ("other", 2)}


def test_raw_events_budget_and_retention(tmp_path, monkeypatch):
    app, fd = tel_app(tmp_path)
    monkeypatch.setattr(C, "TEL_EVENTS_BUDGET_BYTES", 5000)
    monkeypatch.setattr(C, "PRUNE_CHECK_EVERY", 5)
    for i in range(60):
        fd.telemetry.track("e", k="x" * 100)
    with fd.db.engine.connect() as c:
        total = c.execute(select(func.sum(D.tel_events.c.size))).scalar()
    assert total <= 5000 + 5 * (C.TEL_EVENTS_ROW_BYTES + 120)
    later = fd.now() + 8 * 86400
    fd.now = lambda: later
    fd.telemetry._events.prune()
    assert rows(fd, D.tel_events) == []


def test_track_never_fails_when_the_database_write_fails(tmp_path, monkeypatch):
    app, fd = tel_app(tmp_path)
    monkeypatch.setattr(fd.db, "engine", None)
    fd.telemetry.track("ok_event")  # no exception
    fd.telemetry.record_error(RuntimeError("x"), "/r")
    fd.telemetry.flush()


def test_request_rows_roll_up_to_hours_and_respect_budget(tmp_path, monkeypatch):
    app, fd = tel_app(tmp_path)
    base = 1_700_000_000 // 3600 * 3600
    fd.now = lambda: base + 100
    for m in range(5):
        fd.telemetry._pending[(base + m * 60, "/a")] = [1, 1, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0, 10]
    fd.telemetry.flush()
    assert len(rows(fd, D.tel_requests)) == 5
    fd.now = lambda: base + 5 * 3600
    fd.telemetry.prune_requests()
    got = rows(fd, D.tel_requests)
    assert [(x.span, x.n, x.ms_sum) for x in got] == [(3600, 5, 50)]
    monkeypatch.setattr(C, "TEL_REQUESTS_BUDGET_BYTES", 5 * C.TEL_REQUESTS_ROW_BYTES)
    for h in range(20):
        fd.telemetry._pending[(base + 5 * 3600 - 60 * (h + 1), f"/r{h}")] = [1] * 14
    fd.telemetry.flush()
    fd.telemetry.prune_requests()
    assert len(rows(fd, D.tel_requests)) <= 5


def test_seven_day_retention_for_requests(tmp_path):
    app, fd = tel_app(tmp_path)
    fd.now = lambda: 1_700_000_000
    fd.telemetry._pending[(1_700_000_000 // 60 * 60, "/a")] = [1] * 14
    fd.telemetry.flush()
    fd.now = lambda: 1_700_000_000 + 8 * 86400
    fd.telemetry.prune_requests()
    assert rows(fd, D.tel_requests) == []


def test_daily_active_users_record_account_id_only(tmp_path):
    app, fd = tel_app(tmp_path)
    a = admin_client(app)
    assert a.get("/api/me").status_code == 200
    assert a.get("/api/me").status_code == 200
    client(app).get("/items/1")
    fd.telemetry.flush()
    got = rows(fd, D.tel_dau)
    assert len(got) == 1 and set(got[0]._mapping.keys()) == {"day", "user_id"}


def test_disabled_telemetry_adds_nothing(tmp_path):
    app, fd = tel_app(tmp_path, config={"telemetry": False})
    client(app).get("/items/1")
    fd.telemetry.track("e")
    fd.telemetry.flush()
    assert rows(fd, D.tel_requests) == [] and rows(fd, D.tel_events) == []
    a = admin_client(app)
    assert a.get("/admin/telemetry").status_code == 404
    assert "Telemetry" not in a.get("/admin").text


def test_telemetry_config_must_be_boolean(tmp_path):
    with pytest.raises(Exception, match="telemetry"):
        make_app(tmp_path, config={"telemetry": "yes"})


def test_flush_on_shutdown_writes_pending(tmp_path):
    app, fd = tel_app(tmp_path)
    from fastapi.testclient import TestClient
    with TestClient(app, base_url="https://testserver") as c:
        c.get("/items/1")
    assert [x.route for x in rows(fd, D.tel_requests)] == ["/items/{item_id}"]


def test_table_budgets_total_under_five_megabytes():
    total = sum(getattr(C, n) for n in dir(C) if n.endswith("_BUDGET_BYTES"))
    assert total < 5_000_000


def test_overview_page_is_admin_only_and_escapes_everything(tmp_path):
    app, fd = tel_app(tmp_path)
    assert client(app).get("/admin/telemetry").status_code in (303, 401)
    user, _a, _pw = settled_user(app, "plainuser")
    assert user.get("/admin/telemetry").status_code == 403
    evil = '<script>alert(1)</script>"x'
    fd.telemetry.record_error(type("<img src=x onerror=1>", (Exception,), {})("m"), "/<b>")
    fd.telemetry.track("e.v")
    fd.telemetry._pending[(fd.now() // 60 * 60, '/<svg onload=1>"')] = [1] * 14
    a = admin_client(app)
    r = a.get("/admin/telemetry")
    assert r.status_code == 200
    assert "<svg" in r.text and "Content-Security-Policy" not in r.text
    assert "default-src 'self'" in r.headers["content-security-policy"]
    assert "<script" not in r.text and "<img src=x" not in r.text and "<svg onload" not in r.text and "<b>" not in r.text
    assert "&lt;" in r.text
    assert "style=" not in r.text.split("<main>")[1]
    _ = evil, ADMIN_NEW, HDR


def test_rollup_is_idempotent_when_runs_overlap(tmp_path):
    app, fd = tel_app(tmp_path)
    base = 1_700_000_000 // 3600 * 3600
    fd.now = lambda: base + 100
    for m in range(5):
        fd.telemetry._pending[(base + m * 60, "/a")] = [1] * 14
    fd.telemetry.flush()
    fd.now = lambda: base + 5 * 3600
    # a second run that read the same minute rows before the first deleted them merges nothing
    fd.telemetry.prune_requests()
    fd.telemetry.prune_requests()
    got = rows(fd, D.tel_requests)
    assert [(x.span, x.n) for x in got] == [(3600, 5)]


def test_frame_paths_are_relative_and_library_prefixes_stripped(tmp_path):
    from foundation.telemetry import Telemetry
    rel = Telemetry._relative
    assert rel("/srv/venv/lib/python3.12/site-packages/starlette/routing.py", "/app/") == "starlette/routing.py"
    assert rel("/app/main.py", "/app/") == "main.py"
    assert rel("/usr/lib/python3.12/json/decoder.py", "/app/") == "stdlib/json/decoder.py"
    assert rel("/elsewhere/deep/tool.py", "/app/") == "deep/tool.py"


def test_frame_file_is_redacted_before_it_is_cut(tmp_path):
    app, fd = tel_app(tmp_path, env={"KAISEN_X_TOKEN": "not-the-token-value", "FOUNDATION_ADMIN_PASSWORD": "not-the-password-0000"})
    try:
        exec(compile("raise ValueError('x')", "/app/" + "d/" * 30 + "not-the-token-value", "exec"))
    except ValueError as exc:
        frames = fd.telemetry.frames_of(exc)
    assert frames and all("not-the-token-value" not in f[0] and "not-the-token" not in f[0] for f in frames)
