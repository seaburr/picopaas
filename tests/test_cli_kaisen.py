"""CLI: the `kaisen` command group, against an httpx MockTransport (same harness as test_cli_commands)."""
import io
import json

import httpx
import pytest

from cli import picopaas

PROJ = {"id": 7, "slug": "team", "name": "Team", "is_personal": False}


def build(id=11, name="Notes", status="done", **kw):
    b = {"id": id, "project_id": 7, "name": name, "slug": name.lower().replace(" ", "-"), "status": status,
         "app_id": None, "app_hostname": None, "app_status": None, "cost_usd": 0.5, "last_error": None,
         "open_questions": 0, "runs": [], "inbox": [], "app": None}
    b.update(kw)
    return b


def question(id, text="Which color?"):
    return {"id": id, "kind": "question", "status": "open", "text": text}


def run(argv, routes, monkeypatch, capsys, stdin=None):
    seen = []

    def handler(req):
        seen.append(req)
        r = routes.get((req.method, req.url.path))
        if r is None:
            return httpx.Response(404, json={"detail": "nope"})
        if isinstance(r, list):  # successive answers
            return r.pop(0) if len(r) > 1 else r[0]
        return r(req) if callable(r) else r

    monkeypatch.setenv("PICOPAAS_TOKEN", "pp_sk_test")
    monkeypatch.setenv("PICOPAAS_URL", "https://pp.test")
    monkeypatch.setattr(picopaas, "_KAISEN_POLL_S", 0)
    if stdin is not None:
        monkeypatch.setattr("sys.stdin", io.StringIO(stdin))
    code = picopaas.main(argv, transport=httpx.MockTransport(handler))
    out = capsys.readouterr()
    return code, out.out, out.err, seen


def J(body, status=200):
    return httpx.Response(status, json=body)


def test_ls_and_project_filter(monkeypatch, capsys):
    listing = [build(id=2, name="B", status="running", app_hostname="b.x.y", open_questions=1)]
    code, out, _, seen = run(["kaisen", "ls", "--project", "team"],
                             {("GET", "/projects"): J([PROJ]), ("GET", "/kaisen/builds"): J(listing)}, monkeypatch, capsys)
    assert code == 0 and "https://b.x.y" in out and "running" in out
    assert seen[-1].url.params["project_id"] == "7"
    code, out, _, _ = run(["kaisen", "ls"], {("GET", "/kaisen/builds"): J([])}, monkeypatch, capsys)
    assert code == 0 and "No builds yet" in out


def test_new_from_file_and_stdin(monkeypatch, capsys, tmp_path):
    f = tmp_path / "brief.md"
    f.write_text("a tiny notes app")
    routes = {("POST", "/kaisen/builds"): J(build(status="queued", start_error=None), 201)}
    code, out, _, seen = run(["kaisen", "new", "Notes", "--brief-file", str(f), "--plan-first"], routes, monkeypatch, capsys)
    assert code == 0 and "id 11" in out
    body = json.loads(seen[-1].content)
    assert body == {"name": "Notes", "brief": "a tiny notes app", "start": True, "plan_first": True}
    code, _, _, seen = run(["kaisen", "new", "Notes", "--brief-file", "-", "--no-plan-first", "--no-start"], routes, monkeypatch,
                           capsys, stdin="from stdin")
    body = json.loads(seen[-1].content)
    assert code == 0 and body["brief"] == "from stdin" and body["start"] is False and body["plan_first"] is False


def test_new_defaults_missing_file_and_start_error(monkeypatch, capsys, tmp_path):
    f = tmp_path / "b.md"
    f.write_text("x")
    routes = {("POST", "/kaisen/builds"): J(build(status="idle", start_error="This project has no Anthropic API key yet."), 201)}
    code, out, err, seen = run(["kaisen", "new", "N", "--brief-file", str(f)], routes, monkeypatch, capsys)
    assert code == 1 and "id 11" in out and "no Anthropic API key" in err
    assert "plan_first" not in json.loads(seen[-1].content)
    code, _, err, _ = run(["kaisen", "new", "N", "--brief-file", str(tmp_path / "nope.md")], routes, monkeypatch, capsys)
    assert code == 1 and "Can't read the brief file" in err


def test_status_shows_fields(monkeypatch, capsys):
    b = build(status="waiting", last_error="boom", app={"id": 1, "hostname": "n.x.y", "status": "running"},
              inbox=[question(5), {"id": 4, "kind": "deploy", "status": "closed", "text": "d"}])
    code, out, _, _ = run(["kaisen", "status", "11"], {("GET", "/kaisen/builds/11"): J(b)}, monkeypatch, capsys)
    assert code == 0
    for want in ("Notes", "id 11", "waiting", "https://n.x.y (running)", "$0.50", "boom", "[5] Which color?"):
        assert want in out


def test_name_resolution(monkeypatch, capsys):
    listing = [build(id=1, name="Dup"), build(id=2, name="Dup"), build(id=3, name="Solo")]
    routes = {("GET", "/kaisen/builds"): J(listing), ("GET", "/kaisen/builds/3"): J(build(id=3, name="Solo"))}
    code, out, _, _ = run(["kaisen", "status", "solo"], routes, monkeypatch, capsys)
    assert code == 0 and "id 3" in out
    code, _, err, _ = run(["kaisen", "status", "Dup"], routes, monkeypatch, capsys)
    assert code == 1 and "More than one build" in err and "1 (Dup)" in err and "2 (Dup)" in err
    code, _, err, _ = run(["kaisen", "status", "ghost"], routes, monkeypatch, capsys)
    assert code == 1 and "No build named ghost" in err


def test_answer_zero_one_several(monkeypatch, capsys):
    def go(inbox, extra=()):
        routes = {("GET", "/kaisen/builds/11"): J(build(inbox=inbox)),
                  ("POST", "/kaisen/builds/11/inbox/5/answer"): J(build()),
                  ("POST", "/kaisen/builds/11/inbox/6/answer"): J(build())}
        return run(["kaisen", "answer", "11", "blue", *extra], routes, monkeypatch, capsys)

    code, _, err, seen = go([])
    assert code == 1 and "no open question" in err and seen[-1].method == "GET"
    code, out, _, seen = go([question(5)])
    assert code == 0 and seen[-1].url.path.endswith("/inbox/5/answer") and json.loads(seen[-1].content) == {"text": "blue"}
    code, _, err, seen = go([question(5), question(6)])
    assert code == 1 and "--item ID" in err and seen[-1].method == "GET"
    code, _, _, seen = go([question(5), question(6)], ["--item", "6"])
    assert code == 0 and seen[-1].url.path.endswith("/inbox/6/answer")
    code, _, err, _ = go([question(5)], ["--item", "9"])
    assert code == 1 and "not open" in err


def test_change_deploy_resume(monkeypatch, capsys):
    routes = {("GET", "/kaisen/builds/11"): J(build()),
              ("POST", "/kaisen/builds/11/feedback"): J(build(status="queued")),
              ("POST", "/kaisen/builds/11/deploy"): J(build()),
              ("POST", "/kaisen/builds/11/run"): J(build(status="queued"))}
    code, out, _, seen = run(["kaisen", "change", "11", "make it red"], routes, monkeypatch, capsys)
    assert code == 0 and json.loads(seen[-1].content) == {"text": "make it red"} and "queued" in out
    code, out, _, seen = run(["kaisen", "deploy", "11"], routes, monkeypatch, capsys)
    assert code == 0 and seen[-1].url.path.endswith("/deploy")
    code, out, _, seen = run(["kaisen", "resume", "11"], routes, monkeypatch, capsys)
    assert code == 0 and seen[-1].url.path.endswith("/run")


def test_stop_waiting_run(monkeypatch, capsys):
    b = build(status="waiting", runs=[{"id": 9, "status": "waiting"}, {"id": 3, "status": "done"}])
    routes = {("GET", "/kaisen/builds/11"): J(b), ("POST", "/kaisen/builds/11/runs/9/stop"): J(build(status="stopped"))}
    code, out, _, seen = run(["kaisen", "stop", "11"], routes, monkeypatch, capsys)
    assert code == 0 and seen[-1].url.path == "/kaisen/builds/11/runs/9/stop"


def test_stop_running_has_no_route_and_idle(monkeypatch, capsys):
    b = build(status="running", runs=[{"id": 9, "status": "running"}])
    code, _, err, seen = run(["kaisen", "stop", "11"], {("GET", "/kaisen/builds/11"): J(b)}, monkeypatch, capsys)
    assert code == 1 and "only stops a run that is waiting" in err and all(r.method == "GET" for r in seen)
    code, _, err, _ = run(["kaisen", "stop", "11"], {("GET", "/kaisen/builds/11"): J(build(runs=[{"id": 1, "status": "done"}]))},
                          monkeypatch, capsys)
    assert code == 1 and "no active run" in err


@pytest.mark.parametrize("final,code", [
    (build(status="done"), 0),
    (build(status="error", last_error="boom"), 1),
    (build(status="stopped"), 1),
    (build(status="waiting", inbox=[question(5)]), 2),
])
def test_watch_exit_codes(final, code, monkeypatch, capsys):
    steps = [J(build(status="queued")),
             J(build(status="running", runs=[{"id": 1, "status": "running", "step": 2, "last_tool": "write_file"}])),
             J(build(status="running", runs=[{"id": 1, "status": "running", "step": 2, "last_tool": "write_file"}])), J(final)]
    rc, out, _, seen = run(["kaisen", "status", "11", "--watch"], {("GET", "/kaisen/builds/11"): steps}, monkeypatch, capsys)
    assert rc == code
    assert "step 2, write_file" in out and out.count("step 2") == 1  # unchanged polls print nothing
    assert len(seen) == 4


def test_watch_already_terminal_and_ctrl_c(monkeypatch, capsys):
    rc, _, _, seen = run(["kaisen", "status", "11", "--watch"], {("GET", "/kaisen/builds/11"): J(build(status="done"))},
                         monkeypatch, capsys)
    assert rc == 0 and len(seen) == 1

    def boom(_):
        raise KeyboardInterrupt

    monkeypatch.setattr(picopaas.time, "sleep", boom)
    rc, _, err, _ = run(["kaisen", "status", "11", "--watch"], {("GET", "/kaisen/builds/11"): J(build(status="running"))},
                        monkeypatch, capsys)
    assert rc == 130 and "keeps going" in err


def test_kaisen_off_shows_404(monkeypatch, capsys):
    gone = httpx.Response(404, json={"detail": "That page doesn't exist."})
    for argv in (["kaisen", "ls"], ["kaisen", "status", "11"]):
        code, _, err, _ = run(argv, {("GET", "/kaisen/builds"): gone, ("GET", "/kaisen/builds/11"): gone}, monkeypatch, capsys)
        assert code == 1 and "That page doesn't exist." in err
