"""Kaisen offers only the database engines the platform has a server for (prompt wording and the deploy hint)."""
import json

import pytest

from app import config, db_placement, models
from app.kaisen import deploy as deploy_mod
from app.kaisen import llm
from app.kaisen.models import KaisenBuild, KaisenFile
from app.providers.fake import FakeRegistry
from tests.kaisen_helpers import db
from tests.test_kaisen_api import _new_build, fakes, team  # noqa: F401 (fixtures)

BOTH, MYSQL, PG, NONE = ("mysql", "pg"), ("mysql",), ("pg",), ()


def _bullet(text: str) -> str:
    return next(line for line in text.splitlines() if line.startswith("- Database:"))


def test_both_engines_recommend_postgres_and_allow_mysql():
    text = llm.build_system(False, BOTH)
    bullet = _bullet(text)
    assert '`"database": "postgres"` (the default; `"mysql"` is also allowed)' in bullet
    assert "psycopg" in bullet and "PyMySQL" in bullet and "{{" not in text
    assert llm.build_system() == text  # callers that don't know the platform get the same prompt
    assert '"database": "postgres"' in text  # the kaisen.json example


def test_mysql_only_never_mentions_postgres():
    text = llm.build_system(False, MYSQL)
    assert '"database": "mysql"' in _bullet(text) and '"database": "mysql"' in text
    assert "postgres" not in text.lower() and "psycopg" not in text and "DB_TLS" not in text and "{{" not in text
    assert f"max {config.MAX_DB_USER_CONNECTIONS} connections" in text


def test_postgres_only_never_mentions_mysql():
    text = llm.build_system(False, PG)
    assert "`\"database\": \"postgres\"` (the only engine here)" in _bullet(text)
    assert "mysql" not in text.lower() and "pymysql" not in text.lower() and "{{" not in text


def test_no_engine_points_to_the_volume():
    text = llm.build_system(False, NONE)
    bullet = _bullet(text)
    assert "no database available" in bullet and "volume" in bullet
    assert "postgres" not in text.lower() and "mysql" not in text.lower()
    assert '"database"' not in text.split("`kaisen.json` at the repo root", 1)[1].split("\n", 1)[0]
    assert "{{" not in text


def test_the_request_carries_the_engine_specific_prompt():
    kw = llm.build_request("m", [{"role": "user", "content": "hi"}], "low", db_engines=MYSQL)
    assert kw["system"][0]["text"] == llm.build_system(False, MYSQL)
    assert llm.build_request("m", [{"role": "user", "content": "hi"}], "low")["system"][0]["text"] == llm.build_system()
    assert llm.discuss_system(NONE).startswith(llm.build_system(False, NONE))


def test_engines_with_server_reads_the_db_servers(team):
    s = db()
    assert db_placement.engines_with_server(s) == ()
    s.add(models.DbServer(name="m", engine="mysql", host="h", port=3306, admin_user="a", admin_password_encrypted="x"))
    s.commit()
    assert db_placement.engines_with_server(s) == ("mysql",)


def _build_wanting(team, database, monkeypatch):
    monkeypatch.setattr(config, "KAISEN_RUNTIME_IMAGE", "registry.test/rt@sha256:" + "a" * 64)
    _, a, b, c, pid = team
    bid = _new_build(a, pid)
    s = db()
    body = json.dumps({"runtime": "python", "database": database})
    row = s.query(KaisenFile).filter_by(build_id=bid, path="kaisen.json").first()
    if row is None:
        s.add(KaisenFile(build_id=bid, path="kaisen.json", content=body, size=len(body)))
    else:
        row.content, row.size = body, len(body)
    s.commit()
    return bid


def _deploy(bid):
    s = db()
    return deploy_mod.deploy_build(s, s.get(KaisenBuild, bid), FakeRegistry(default_size_bytes=1024))


def test_deploy_tells_the_agent_to_switch_to_mysql_when_postgres_is_missing(team, monkeypatch):
    bid = _build_wanting(team, "postgres", monkeypatch)
    s = db()
    s.add(models.DbServer(name="m", engine="mysql", host="h", port=3306, admin_user="a", admin_password_encrypted="x"))
    s.commit()
    with pytest.raises(deploy_mod.DeployError) as e:
        _deploy(bid)
    assert 'Set "database": "mysql" in kaisen.json' in str(e.value) and not e.value.final
    assert db().query(models.App).filter_by(kaisen_build_id=bid).count() == 0


def test_deploy_says_to_use_a_volume_when_no_database_exists(team, monkeypatch):
    bid = _build_wanting(team, "postgres", monkeypatch)
    with pytest.raises(deploy_mod.DeployError, match="neither is any other database"):
        _deploy(bid)


def test_the_hint_is_silent_once_the_app_has_a_database(team):
    want = deploy_mod.wanted_from_manifest({"runtime": "python", "database": "postgres"})
    existing = models.App(want_db=True, db_engine="pg")
    deploy_mod.check_engine_available(db(), existing, want)  # check_existing owns that case


def test_the_real_client_sends_the_mysql_only_prompt():
    """K227: AnthropicClient.create must carry db_engines down to the request; only the HTTP layer is faked."""
    from types import SimpleNamespace

    sent = {}

    class _Stream:
        def __init__(self, kw):
            sent.update(kw)

        def __enter__(self):
            return self

        def __exit__(self, *a):
            return False

        def get_final_message(self):
            usage = SimpleNamespace(input_tokens=1, cache_creation_input_tokens=0, cache_read_input_tokens=0,
                                    output_tokens=1, server_tool_use=None)
            return SimpleNamespace(content=[], stop_reason="end_turn", usage=usage)

    class _Messages:
        def stream(self, **kw):  # no output_config parameter: the client falls back to extra_body
            return _Stream(kw)

    client = llm.AnthropicClient(client=SimpleNamespace(messages=_Messages()))
    client.create(model="m", messages=[{"role": "user", "content": "hi"}], effort="low", db_engines=MYSQL)
    assert sent["system"][0]["text"] == llm.build_system(False, MYSQL)
    assert sent["system"][0]["text"] != llm.build_system()
