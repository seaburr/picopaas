"""Secret handling in Kaisen: preview log redaction inputs, build-secret value limits and the test-result state machine."""
import types

import pytest

from app import config, crypto
from app.kaisen import buildsecrets, logs, testresults
from app.kaisen.models import KaisenBuild, KaisenFile
from tests.kaisen_helpers import db
from tests.test_kaisen_api import _new_build, fakes, team  # noqa: F401 (fixtures)

DB_PW = "not-the-db-password/with+chars"
BUCKET_SECRET = "not-the-bucket-secret"


def test_snapshot_secrets_covers_db_password_bucket_keys_secret_env_and_url_quoted_forms(team):
    _, a, b, c, pid = team
    bid = _new_build(a, pid)
    s = db()
    app = types.SimpleNamespace(
        database=types.SimpleNamespace(password_encrypted=crypto.encrypt(DB_PW)),
        storage=types.SimpleNamespace(access_key="not-the-access-key", secret_key_encrypted=crypto.encrypt(BUCKET_SECRET)),
        env_vars=[types.SimpleNamespace(is_secret=True, value_encrypted=crypto.encrypt("not-the-env-secret")),
                  types.SimpleNamespace(is_secret=False, value_encrypted=crypto.encrypt("plain-visible-value"))])
    vals = logs.snapshot_secrets(s, app, s.get(KaisenBuild, bid))
    assert {DB_PW, "not-the-access-key", BUCKET_SECRET, "not-the-env-secret"} <= set(vals)
    assert "plain-visible-value" not in vals  # only secret env vars are redacted
    assert "not-the-db-password%2Fwith%2Bchars" in vals  # db.url carries the URL-quoted form


def test_snapshot_secrets_tolerates_unreadable_credentials(team):
    _, a, b, c, pid = team
    bid = _new_build(a, pid)
    app = types.SimpleNamespace(database=types.SimpleNamespace(password_encrypted="not-fernet-data"),
                                storage=None, env_vars=[])
    s = db()
    assert "" in logs.snapshot_secrets(s, app, s.get(KaisenBuild, bid))  # a key change does not crash the log refresh


def test_secret_value_length_limits():
    with pytest.raises(ValueError, match="at least"):
        buildsecrets.validate_value("x" * (config.KAISEN_SECRET_VALUE_MIN - 1))
    with pytest.raises(ValueError, match="at most"):
        buildsecrets.validate_value("x" * (config.KAISEN_SECRET_VALUE_MAX + 1))
    with pytest.raises(ValueError, match=r"\$\{\{"):
        buildsecrets.validate_value("abc${{ x.y }}def")
    buildsecrets.validate_value("x" * config.KAISEN_SECRET_VALUE_MIN)
    buildsecrets.validate_value("x" * config.KAISEN_SECRET_VALUE_MAX)


def test_a_finished_test_result_is_not_overwritten_by_a_late_running_marker(team):
    _, a, b, c, pid = team
    bid = _new_build(a, pid)
    s = db()
    build = s.get(KaisenBuild, bid)
    build.test_status, build.test_tail = "pass", "ok"
    s.flush()
    running = "KAISEN_TESTS_BEGIN\nhalf done\n"
    assert testresults.parse(running) is not None and testresults.parse(running).status == "running"
    assert testresults.record(s, build, running) is None
    assert (build.test_status, build.test_tail) == ("pass", "ok")


def test_running_result_updates_the_tail_but_keeps_the_watch_window_start(team):
    _, a, b, c, pid = team
    bid = _new_build(a, pid)
    s = db()
    build = s.get(KaisenBuild, bid)
    body = '{"runtime": "static", "test": "node --test"}'
    s.query(KaisenFile).filter_by(build_id=bid, path="kaisen.json").delete()
    s.add(KaisenFile(build_id=bid, path="kaisen.json", content=body, size=len(body)))
    build.test_status, build.test_tail, build.test_ran_at = "running", "old", testresults._now()
    started = build.test_ran_at
    out = testresults.record(s, build, "KAISEN_TESTS_BEGIN\nnew output\n")
    assert out.status == "running" and build.test_tail == out.tail and "new output" in build.test_tail
    assert build.test_ran_at == started  # the watch window is bounded from the first running marker
    assert "still running" in testresults.tool_block(s, build)
