"""Package steward failure arms: each ends in a visible 'skipped' result and a finished run, never a failed build."""
import json

from app import config
from app.kaisen.llm import FakeModelClient, reply, tool_use
from tests.kaisen_helpers import FakeIndex
from tests.test_kaisen_packages import PKG_JSON, TABLE, _finish, _lookup, _report
from tests.test_kaisen_worker import db, detail, env, go, start, write  # noqa: F401 (env is a fixture)


def _run_pass(env, steward_script, index=None):
    start(env)
    model = FakeModelClient([reply(write("package.json", PKG_JSON)), _finish(), *steward_script])
    go(model, package_index=index or FakeIndex(TABLE))
    d = detail(env)
    return d, d["runs"][0]["packages"], model


def test_a_turn_with_no_tool_call_is_nudged_and_the_next_report_counts(env):
    d, pk, model = _run_pass(env, [reply({"type": "text", "text": "thinking"}), reply(_lookup(("npm", "react"))),
                                   _report("current")])
    assert d["status"] == "done" and pk["verdict"] == "current" and pk["checked"] == 1
    nudge = model.calls[3][-1]  # the steward's second call: it was told to submit its verdict
    assert any("submit_package_report" in json.dumps(m) for m in model.calls[3])
    assert model.roles.count("packages") == 3 and nudge


def test_an_unavailable_tool_is_an_error_result_not_a_crash(env):
    d, pk, model = _run_pass(env, [reply(tool_use("run_shell", {"cmd": "id"})), reply(_lookup(("npm", "react"))),
                                   _report("current")])
    assert d["status"] == "done" and pk["verdict"] == "current"
    assert "not available to the package steward" in json.dumps(model.calls[3])


def test_a_refusal_skips_the_pass(env):
    d, pk, _ = _run_pass(env, [reply({"type": "text", "text": "no"}, stop_reason="refusal")])
    assert d["status"] == "done" and pk["verdict"] == "skipped" and "refusal" in pk["note"]


def test_an_unexpected_client_failure_skips_without_leaking_the_exception(env):
    d, pk, _ = _run_pass(env, [RuntimeError("secret-internal-detail")])
    assert d["status"] == "done" and pk["verdict"] == "skipped"
    assert "secret-internal-detail" not in json.dumps(d)


def test_no_verdict_within_the_turn_budget_is_skipped(env):
    script = [reply(tool_use("list_files", {})) for _ in range(config.KAISEN_PACKAGES_MAX_TURNS)]
    d, pk, model = _run_pass(env, script)
    assert d["status"] == "done" and pk["verdict"] == "skipped" and "no verdict after" in pk["note"]
    assert model.roles.count("packages") == config.KAISEN_PACKAGES_MAX_TURNS
