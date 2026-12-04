"""Reviewer pass failure arms: each ends in a visible 'skipped' review and a finished run, never a failed build."""
import json

from app import config
from app.kaisen.llm import FakeModelClient, reply, tool_use
from tests.test_kaisen_reviewer import _finish, _set, _verdict
from tests.test_kaisen_worker import detail, env, go, start, write  # noqa: F401 (env is a fixture)


def _run_review(env, script):
    _set(env, reviewer="on")
    start(env)
    model = FakeModelClient([reply(write("app.py", "print(1)")), _finish(), *script])
    go(model)
    d = detail(env)
    return d, d["runs"][0]["review"], model


def test_a_turn_without_a_tool_call_is_nudged_to_submit(env):
    d, review, model = _run_review(env, [reply({"type": "text", "text": "hmm"}), _verdict("approve")])
    assert d["status"] == "done" and review["verdict"] == "approve"
    assert "submit_review" in json.dumps(model.calls[-1][-1])


def test_a_refusal_skips_the_review(env):
    d, review, _ = _run_review(env, [reply({"type": "text", "text": "no"}, stop_reason="refusal")])
    assert d["status"] == "done" and review["verdict"] == "skipped" and "refusal" in review["note"]


def test_an_unexpected_client_failure_skips_without_leaking_the_error(env):
    d, review, _ = _run_review(env, [RuntimeError("internal-detail-xyz")])
    assert review["verdict"] == "skipped" and "internal-detail-xyz" not in json.dumps(d)


def test_http_get_with_no_preview_running_is_an_error_result_for_the_reviewer(env):
    d, review, model = _run_review(env, [reply(tool_use("http_get", {"path": "/"})), _verdict("approve")])
    assert review["verdict"] == "approve"
    assert "No preview is running" in json.dumps(model.calls[-1]) and '"is_error": true' in json.dumps(model.calls[-1])


def test_no_verdict_within_the_turn_budget_is_skipped(env):
    script = [reply(tool_use("list_files", {})) for _ in range(config.KAISEN_REVIEWER_MAX_TURNS)]
    d, review, _ = _run_review(env, script)
    assert d["status"] == "done" and review["verdict"] == "skipped" and "no verdict after" in review["note"]
