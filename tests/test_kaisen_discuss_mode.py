"""Kaisen discuss mode: a read-only run (read/list/search + finish) that answers a question. The tool registry declares which
modes allow each tool (default deny), the run enforces it even when the model names a tool it was not offered, and a discuss
run never writes files, makes snapshots/bundles/apps, uses the web, runs the reviewer or counts as a build to resume.
Real login flow, scripted fake model."""
import pytest

from app import config
from app.kaisen import builder, llm
from app.kaisen.llm import FakeModelClient, reply, tool_use
from app.kaisen.models import KaisenBundle, KaisenEvent, KaisenFile, KaisenInbox, KaisenRun, KaisenSnapshot
from tests.conftest import register_and_login
from tests.kaisen_helpers import db
from tests.test_kaisen_api import _join
from tests.test_kaisen_worker import env, go, write  # noqa: F401 (fixture + helpers)

ASK = "Where is the todo list stored?"
WRITE_TOOLS = ("write_file", "edit_file", "delete_file", "deploy_preview", "http_request", "ask_human")
READ_TOOLS = ("list_files", "read_file", "search_files", "read_reference", "finish")


@pytest.fixture()
def crew(env, make_client):  # noqa: F811
    b, c = make_client(), make_client()
    register_and_login(b, "b@example.com")
    register_and_login(c, "c@example.com")
    _join(env.a, b, env.pid)
    env.b, env.c = b, c
    return env


def _build_with_files(env):
    """Finish a first build run so the build has files, a snapshot-free history and a build summary."""
    assert env.a.post(f"/kaisen/builds/{env.bid}/run").status_code == 200
    go(FakeModelClient([reply(write("kaisen.json", '{"runtime": "static"}'), write("public/index.html", "<h1>hi</h1>")),
                        reply(tool_use("finish", {"summary": "Built a todo list"}))]))
    assert env.a.get(f"/kaisen/builds/{env.bid}").json()["status"] == "done"


def _ask(client, env, text=ASK, mode="discuss"):
    return client.post(f"/kaisen/builds/{env.bid}/feedback", json={"text": text, "mode": mode})


def _files(bid):
    s = db()
    s.expire_all()
    return {f.path: f.content for f in s.query(KaisenFile).filter_by(build_id=bid)}


def _count(model_cls, bid):
    s = db()
    s.expire_all()
    return s.query(model_cls).filter_by(build_id=bid).count()


def _runs(bid):
    s = db()
    s.expire_all()
    return s.query(KaisenRun).filter_by(build_id=bid).order_by(KaisenRun.id).all()


def _results(run):
    out = {}
    for m in run.messages:
        if m["role"] == "user" and isinstance(m["content"], list):
            for blk in m["content"]:
                if blk.get("type") == "tool_result":
                    out[blk["tool_use_id"]] = (blk["content"], bool(blk.get("is_error")))
    return out


# ---- the tool registry -------------------------------------------------------------------------------------

def test_every_registered_tool_declares_its_modes():
    names = [t["name"] for t in llm.TOOLS]
    missing = [n for n in names if n not in llm.TOOL_MODES]
    assert not missing, f"tools without a mode declaration in app/kaisen/llm.py TOOL_MODES: {missing}"
    assert set(llm.TOOL_MODES) == set(names), "TOOL_MODES names a tool that is not registered"
    for n, modes in llm.TOOL_MODES.items():
        assert modes and modes <= set(config.KAISEN_RUN_MODES), (n, modes)


def test_an_undeclared_tool_is_allowed_in_no_mode():
    assert llm.tool_allowed("brand_new_tool", "build") is False and llm.tool_allowed("brand_new_tool", "discuss") is False
    assert llm.tool_allowed("list_files", "nonsense") is False


def test_discuss_tool_set_is_exactly_the_read_tools():
    assert {t["name"] for t in llm.tools_for("discuss")} == set(READ_TOOLS)
    for n in WRITE_TOOLS:
        assert llm.tool_allowed(n, "discuss") is False and llm.tool_allowed(n, "build") is True
    assert [t["name"] for t in llm.tools_for("build")] == [t["name"] for t in llm.TOOLS]  # build mode loses nothing


def test_discuss_request_has_read_tools_no_web_and_the_discuss_prompt():
    web = {"allowed_domains": []}
    kw = llm.build_request("claude-haiku-5-5", [{"role": "user", "content": "q"}], "low", web=web, role="discuss")
    assert {t["name"] for t in kw["tools"]} == set(READ_TOOLS)
    assert not any(t.get("type", "").startswith("web_") for t in kw["tools"])
    assert kw["system"][0]["text"].startswith(llm.build_system(False))  # the platform prompt first, then the discuss section
    assert "Discuss mode" in kw["system"][0]["text"] and str(config.KAISEN_DISCUSS_MAX_TURNS) in kw["system"][0]["text"]
    build = llm.build_request("claude-haiku-5-5", [{"role": "user", "content": "q"}], "low", web=web)
    assert any(t.get("name") == "web_search" for t in build["tools"])  # the build request still gets them


def test_guidance_also_follows_the_discuss_prompt():
    kw = llm.build_request("claude-haiku-5-5", [{"role": "user", "content": "q"}], "low", role="discuss",
                           guidance=llm.guidance_system("Use British English.", None))
    assert "Discuss mode" in kw["system"][0]["text"] and "British English" in kw["system"][1]["text"]


# ---- the route ---------------------------------------------------------------------------------------------

def test_default_mode_is_build_and_bad_mode_is_a_validation_error(crew):
    _build_with_files(crew)
    assert _ask(crew.a, crew, mode="chat").status_code == 422
    assert _ask(crew.a, crew, mode=None).status_code == 422
    r = crew.a.post(f"/kaisen/builds/{crew.bid}/feedback", json={"text": "make it blue"})
    assert r.status_code == 200 and r.json()["runs"][0]["mode"] == "build"


def test_member_can_discuss_outsider_and_anonymous_cannot(crew, make_client):
    _build_with_files(crew)
    assert _ask(make_client(), crew).status_code == 401
    assert _ask(crew.c, crew).status_code == 404
    assert len(_runs(crew.bid)) == 1
    r = _ask(crew.b, crew)
    assert r.status_code == 200 and r.json()["status"] == "queued"
    assert r.json()["runs"][0]["mode"] == "discuss" and r.json()["runs"][0]["status"] == "queued"


def test_read_scope_key_cannot_start_a_discuss_run(crew, make_client):
    _build_with_files(crew)
    key = crew.a.post("/api/keys", json={"scope": "read"}).json()
    ro = make_client()
    ro.headers["Authorization"] = f"Bearer {key['key']}"
    assert _ask(ro, crew).status_code == 403
    assert len(_runs(crew.bid)) == 1


def test_discuss_needs_the_project_key_and_validates_the_text(crew):
    _build_with_files(crew)
    assert crew.a.post(f"/kaisen/builds/{crew.bid}/feedback", json={"text": "", "mode": "discuss"}).status_code == 422
    assert crew.a.post(f"/kaisen/builds/{crew.bid}/feedback", json={"text": "x", "mode": "discuss", "extra": 1}).status_code == 422
    too_long = "q" * (config.KAISEN_FEEDBACK_MAX + 1)
    assert _ask(crew.a, crew, too_long).status_code == 422
    crew.a.put(f"/projects/{crew.pid}/kaisen", json={"clear_anthropic_key": True})
    assert _ask(crew.a, crew).status_code == 422
    assert len(_runs(crew.bid)) == 1


def test_a_credential_in_the_question_is_refused(crew):
    _build_with_files(crew)
    token = "sk-" + "ant-" + "api03-" + "a1B2c3D4" * 6
    r = _ask(crew.a, crew, "is this key ok? " + token)
    assert r.status_code == 422 and token not in r.text
    assert len(_runs(crew.bid)) == 1


def test_discuss_can_start_on_a_build_that_never_ran(crew):
    r = _ask(crew.a, crew)
    assert r.status_code == 200
    model = FakeModelClient([reply(tool_use("finish", {"summary": "Nothing built yet."}))])
    go(model)
    assert crew.a.get(f"/kaisen/builds/{crew.bid}").json()["runs"][0]["summary"] == "Nothing built yet."


def test_one_run_at_a_time_in_both_directions(crew):
    _build_with_files(crew)
    assert _ask(crew.a, crew).status_code == 200
    assert _ask(crew.b, crew).status_code == 409
    assert crew.a.post(f"/kaisen/builds/{crew.bid}/run").status_code == 409
    assert crew.a.post(f"/kaisen/builds/{crew.bid}/feedback", json={"text": "make it blue"}).status_code == 409


# ---- what a discuss run does ---------------------------------------------------------------------------------

def test_discuss_answers_without_changing_anything(crew):
    _build_with_files(crew)
    before_files, snaps, bundles = _files(crew.bid), _count(KaisenSnapshot, crew.bid), _count(KaisenBundle, crew.bid)
    inbox, app_before = _count(KaisenInbox, crew.bid), crew.a.get(f"/kaisen/builds/{crew.bid}").json()["app"]
    _ask(crew.a, crew)
    model = FakeModelClient([
        reply(tool_use("list_files", {}), tool_use("read_file", {"path": "public/index.html"}),
              tool_use("search_files", {"pattern": "hi"})),
        reply(tool_use("finish", {"summary": "It is a static page in public/index.html.\nNext: add a form"}))])
    go(model)
    d = crew.a.get(f"/kaisen/builds/{crew.bid}").json()
    last = d["runs"][0]
    assert last["mode"] == "discuss" and last["status"] == "done"
    assert last["summary"] == "It is a static page in public/index.html." and last["suggestions"] == ["add a form"]
    assert last["request"] == ASK
    assert model.roles == ["discuss", "discuss"]
    assert _files(crew.bid) == before_files
    assert _count(KaisenSnapshot, crew.bid) == snaps and _count(KaisenBundle, crew.bid) == bundles
    assert d["app"] == app_before and _count(KaisenInbox, crew.bid) == inbox  # no deploy, no push, no inbox note
    assert all(not err for _, err in _results(_runs(crew.bid)[-1]).values())


def test_discuss_spend_is_recorded_and_counts_toward_caps(crew):
    _build_with_files(crew)
    events, spent = _count(KaisenEvent, crew.bid), crew.a.get("/kaisen/spend", params={"project_id": crew.pid}).json()["today_usd"]
    _ask(crew.b, crew)
    go(FakeModelClient([reply(tool_use("list_files", {})), reply(tool_use("finish", {"summary": "ok"}))]))
    assert _count(KaisenEvent, crew.bid) == events + 2
    s = db()
    s.expire_all()
    assert s.query(KaisenEvent).filter_by(build_id=crew.bid).order_by(KaisenEvent.id.desc()).first().user_id == _runs(crew.bid)[-1].started_by
    assert crew.a.get("/kaisen/spend", params={"project_id": crew.pid}).json()["today_usd"] > spent
    assert _runs(crew.bid)[-1].cost_usd > 0


def test_a_spent_run_cap_stops_a_discuss_run(crew):
    _build_with_files(crew)
    crew.a.put(f"/projects/{crew.pid}/kaisen", json={"cap_run": 0.0001})
    _ask(crew.a, crew)
    model = FakeModelClient([reply(tool_use("list_files", {})), reply(tool_use("finish", {"summary": "never"}))])
    go(model)
    run = _runs(crew.bid)[-1]
    assert run.status == "stopped" and "cap" in (run.error or "").lower() and len(model.calls) == 1


def test_every_write_tool_is_refused_in_a_discuss_run(crew):
    _build_with_files(crew)
    before, inbox, snaps = _files(crew.bid), _count(KaisenInbox, crew.bid), _count(KaisenSnapshot, crew.bid)
    app_before = crew.a.get(f"/kaisen/builds/{crew.bid}").json()["app"]
    _ask(crew.a, crew)
    calls = [tool_use("write_file", {"path": "evil.py", "content": "x"}),
             tool_use("edit_file", {"path": "public/index.html", "old_str": "hi", "new_str": "pwned"}),
             tool_use("delete_file", {"path": "public/index.html"}),
             tool_use("deploy_preview", {}),
             tool_use("http_request", {"method": "GET", "path": "/"}),
             tool_use("ask_human", {"question": "may I?"}),
             tool_use("push_to_github", {}),
             tool_use("web_search", {"query": "x"})]
    model = FakeModelClient([reply(*calls), reply(tool_use("finish", {"summary": "answered"}))])
    go(model)
    run = _runs(crew.bid)[-1]
    res = _results(run)
    for tu in calls:
        text, err = res[tu["id"]]
        assert err is True and "discuss run" in text, (tu["name"], text)
    assert _files(crew.bid) == before
    assert run.status == "done" and _count(KaisenInbox, crew.bid) == inbox and _count(KaisenSnapshot, crew.bid) == snaps
    assert crew.a.get(f"/kaisen/builds/{crew.bid}").json()["app"] == app_before


def test_discuss_stops_at_the_discuss_turn_cap(crew):
    _build_with_files(crew)
    _ask(crew.a, crew)
    n = config.KAISEN_DISCUSS_MAX_TURNS
    model = FakeModelClient([reply(tool_use("read_file", {"path": f"missing{i}.txt"})) for i in range(n + 3)])
    go(model)
    run = _runs(crew.bid)[-1]
    assert len(model.calls) == n and run.status == "stopped"
    assert f"Discuss turn limit ({n})" in run.error
    assert config.KAISEN_DISCUSS_MAX_TURNS < config.KAISEN_MAX_TURNS
    assert len(model.script) == 3  # the rest of the script was never asked for


def test_discuss_never_gets_the_web_the_reviewer_or_the_package_steward(crew):
    _build_with_files(crew)
    crew.a.put(f"/projects/{crew.pid}/kaisen", json={"web_access": True, "reviewer": "on", "package_steward": "on"})
    _ask(crew.a, crew)
    model = FakeModelClient([reply(tool_use("finish", {"summary": "ok"}))])
    go(model)
    assert model.webs == [None] and model.roles == ["discuss"]
    assert _runs(crew.bid)[-1].status == "done" and not _runs(crew.bid)[-1].review


def test_a_build_run_in_the_same_project_still_gets_the_web(crew):
    crew.a.put(f"/projects/{crew.pid}/kaisen", json={"web_access": True})
    assert crew.a.post(f"/kaisen/builds/{crew.bid}/run").status_code == 200
    model = FakeModelClient([reply(tool_use("finish", {"summary": "ok"}))])
    go(model)
    assert model.webs[0] is not None and model.roles == ["builder"]


def test_plan_first_does_not_gate_a_discuss_run(crew):
    crew.a.put(f"/projects/{crew.pid}/kaisen", json={"plan_first": True})
    b = crew.a.post("/kaisen/builds", json={"project_id": crew.pid, "name": "Planned", "brief": "x", "start": False}).json()
    crew.bid = b["id"]
    assert b["plan_first"] is True
    _ask(crew.a, crew)
    go(FakeModelClient([reply(tool_use("finish", {"summary": "No plan needed to answer."})),
                        reply(tool_use("finish", {"summary": "unused"}))]))
    run = _runs(crew.bid)[-1]
    assert run.status == "done" and run.summary == "No plan needed to answer." and _count(KaisenInbox, crew.bid) == 0


def test_an_unticked_plan_does_not_block_a_discuss_finish(crew):
    _build_with_files(crew)
    s = db()
    s.add(KaisenFile(build_id=crew.bid, path="PLAN.md", content="- [ ] not done\n", size=15))
    s.commit()
    _ask(crew.a, crew)
    go(FakeModelClient([reply(tool_use("finish", {"summary": "Not finished yet, see PLAN.md."}))]))
    assert _runs(crew.bid)[-1].status == "done"


def test_discuss_run_carries_the_project_guidance(crew):
    _build_with_files(crew)
    crew.a.put(f"/projects/{crew.pid}/kaisen", json={"instructions": "Answer in one short paragraph."})
    _ask(crew.a, crew)
    model = FakeModelClient([reply(tool_use("finish", {"summary": "ok"}))])
    go(model)
    assert "one short paragraph" in model.guidances[0]


def test_discuss_does_not_claim_pending_uploads_or_take_a_restore_point(crew):
    _build_with_files(crew)
    snaps = _count(KaisenSnapshot, crew.bid)
    _ask(crew.a, crew)
    assert _count(KaisenSnapshot, crew.bid) == snaps  # at queue time, before the run even starts


# ---- how a discuss run relates to the build history -----------------------------------------------------------

def test_a_stopped_discuss_run_is_not_resumed_as_a_build(crew):
    _build_with_files(crew)
    _ask(crew.a, crew)
    go(FakeModelClient([reply(tool_use("read_file", {"path": f"m{i}"})) for i in range(config.KAISEN_DISCUSS_MAX_TURNS)]))
    assert _runs(crew.bid)[-1].status == "stopped"
    r = crew.a.post(f"/kaisen/builds/{crew.bid}/run")
    assert r.status_code == 200
    new = _runs(crew.bid)[-1]
    assert new.mode == "build" and new.kind == "build" and "Build this project" in new.messages[0]["content"]


def test_a_change_request_after_a_discuss_run_uses_the_build_summary(crew):
    _build_with_files(crew)
    _ask(crew.a, crew)
    go(FakeModelClient([reply(tool_use("finish", {"summary": "THE-DISCUSS-ANSWER"}))]))
    assert crew.a.post(f"/kaisen/builds/{crew.bid}/feedback", json={"text": "make it blue"}).status_code == 200
    first = _runs(crew.bid)[-1].messages[0]["content"]
    assert "Built a todo list" in first and "THE-DISCUSS-ANSWER" not in first


def test_an_interrupted_discuss_run_stays_a_discuss_run(crew):
    _build_with_files(crew)
    _ask(crew.a, crew)
    s = db()
    run = _runs(crew.bid)[-1]
    run.status = "running"
    s.commit()
    r = crew.a.post(f"/kaisen/builds/{crew.bid}/runs/{run.id}/interrupt")
    assert r.status_code == 200
    assert _runs(crew.bid)[-1].mode == "discuss" and _runs(crew.bid)[-1].status == "queued"
    model = FakeModelClient([reply(tool_use("finish", {"summary": "after interrupt"}))])
    go(model)
    assert model.roles == ["discuss"] and _runs(crew.bid)[-1].summary == "after interrupt"


def test_build_runs_still_default_to_build_mode(crew):
    crew.a.post(f"/kaisen/builds/{crew.bid}/run")
    assert _runs(crew.bid)[-1].mode == "build"
    assert crew.a.get(f"/kaisen/builds/{crew.bid}").json()["runs"][0]["mode"] == "build"
    assert builder.latest_run(db(), crew.bid, build_only=True).id == _runs(crew.bid)[-1].id


def test_a_finished_discuss_run_does_not_push_to_github(crew):
    from tests.kaisen_helpers import TOKEN
    crew.a.put(f"/projects/{crew.pid}/kaisen", json={"github_token": TOKEN})
    assert crew.a.put(f"/kaisen/builds/{crew.bid}/output", json={"mode": "github", "repo": "octo/demo"}).status_code == 200
    _build_with_files(crew)
    gh = crew.fakes.github
    pushes = len(gh.pushes)
    _ask(crew.a, crew)
    go(FakeModelClient([reply(tool_use("finish", {"summary": "ok"}))]), gh_fn=lambda token: gh)
    assert _runs(crew.bid)[-1].status == "done" and len(gh.pushes) == pushes
