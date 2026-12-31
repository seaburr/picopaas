"""Sonnet/Opus 5.5 are no longer selectable (2026-12-23); they stay priced and are read as their 5.6 successor."""
import os
import sqlite3
import subprocess
import sys

import pytest

from app import config
from app.kaisen import builder
from app.kaisen import settings as ksettings
from app.kaisen.models import KaisenSettings
from app.routers.kaisen import get_github_factory, get_model_factory  # noqa: F401  (same fixtures as the API tests)
from tests.kaisen_helpers import db
from tests.test_kaisen_api import fakes, team  # noqa: F401


def test_selectable_list_drops_old_sonnet_and_opus():
    assert config.KAISEN_SELECTABLE_MODELS == ("claude-haiku-5-5", "claude-sonnet-5-6", "claude-opus-5-6")
    assert config.KAISEN_DEFAULT_MODEL in config.KAISEN_SELECTABLE_MODELS
    assert set(config.KAISEN_SELECTABLE_MODELS) <= set(config.KAISEN_WEB_MODELS)


def test_old_models_stay_priced_for_metering():
    for m in config.KAISEN_MODEL_SUCCESSORS:
        assert m in config.KAISEN_PRICES
        assert config.KAISEN_PRICES[m] == config.KAISEN_PRICES[config.KAISEN_MODEL_SUCCESSORS[m]]
        assert config.KAISEN_MODEL_SUCCESSORS[m] in config.KAISEN_SELECTABLE_MODELS


def test_picker_list_comes_from_the_api(team):
    _, a, b, c, pid = team
    body = a.get(f"/projects/{pid}/kaisen").json()
    assert body["models"] == list(config.KAISEN_SELECTABLE_MODELS)
    assert "claude-sonnet-5-5" not in body["models"] and "claude-opus-5-5" not in body["models"]


@pytest.mark.parametrize("field", ["model", "reviewer_model"])
@pytest.mark.parametrize("old", ["claude-sonnet-5-5", "claude-opus-5-5"])
def test_put_old_model_is_422_and_nothing_is_saved(team, field, old):
    _, a, b, c, pid = team
    before = a.get(f"/projects/{pid}/kaisen").json()
    assert a.put(f"/projects/{pid}/kaisen", json={field: old}).status_code == 422
    assert a.get(f"/projects/{pid}/kaisen").json()[field] == before[field]


def test_put_new_model_is_accepted(team):
    _, a, b, c, pid = team
    r = a.put(f"/projects/{pid}/kaisen", json={"model": "claude-opus-5-6"})
    assert r.status_code == 200 and r.json()["model"] == "claude-opus-5-6"


def test_stored_old_model_reads_as_its_successor_and_other_saves_still_work(team):
    _, a, b, c, pid = team
    a.put(f"/projects/{pid}/kaisen", json={"cap_run": 1.0})
    s = db()
    row = s.get(KaisenSettings, pid)
    row.model, row.reviewer_model = "claude-opus-5-5", "claude-sonnet-5-5"
    s.commit()
    body = a.get(f"/projects/{pid}/kaisen").json()
    assert body["model"] == "claude-opus-5-6" and body["reviewer_model"] == "claude-sonnet-5-6"
    assert body["web_supported"] is True
    assert ksettings.load(db(), pid).model == "claude-opus-5-6"
    r = a.put(f"/projects/{pid}/kaisen", json={"cap_run": 2.0})  # no 400/422 from the stale stored value
    assert r.status_code == 200 and r.json()["model"] == "claude-opus-5-6"


def test_blank_stored_model_falls_back_to_default():
    assert ksettings.effective_model("", config.KAISEN_DEFAULT_MODEL) == config.KAISEN_DEFAULT_MODEL
    assert ksettings.effective_model(None, config.KAISEN_DEFAULT_MODEL) == config.KAISEN_DEFAULT_MODEL
    assert ksettings.effective_model("claude-haiku-5-5", "x") == "claude-haiku-5-5"


def test_model_change_checkpoint_fires_for_old_tag_without_error():
    from app.kaisen import builder
    msgs = [{"role": "user", "content": "hi"},
            {"role": "assistant", "content": [{"type": "text", "text": "a"}], "model": "claude-sonnet-5-5"}]
    assert builder.model_changed(msgs, "claude-sonnet-5-6")  # one fresh view, then steady


def test_migration_maps_settings_rows(tmp_path):
    root = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
    dbfile = tmp_path / "m.db"
    env_ = {**os.environ, "DATABASE_URL": f"sqlite:///{dbfile}", "ENVIRONMENT": "dev"}

    def alembic(*args):
        subprocess.run([sys.executable, "-m", "alembic", *args], cwd=root, env=env_, check=True, capture_output=True, text=True)

    alembic("upgrade", "a7d3f1b9c2e5")
    con = sqlite3.connect(dbfile)
    rows = [(1, "claude-sonnet-5-5", "claude-opus-5-5"), (2, "claude-opus-5-5", None),
            (3, "claude-haiku-5-5", "claude-haiku-5-5"), (4, "claude-sonnet-5-6", None)]
    for pid, model, rmodel in rows:
        con.execute("INSERT INTO kaisen_settings (project_id, model, effort, cap_run, cap_day, cap_build, web_access,"
                    " reviewer, reviewer_model, package_steward, plan_first, updated_at) VALUES"
                    " (?,?,'low',1,1,1,0,'off',?,'on',0,CURRENT_TIMESTAMP)", (pid, model, rmodel))
    con.commit()
    con.close()
    alembic("upgrade", "head")
    con = sqlite3.connect(dbfile)
    got = con.execute("SELECT project_id, model, reviewer_model FROM kaisen_settings ORDER BY project_id").fetchall()
    con.close()
    assert got == [(1, "claude-sonnet-5-6", "claude-opus-5-6"), (2, "claude-opus-5-6", None),
                   (3, "claude-haiku-5-5", "claude-haiku-5-5"), (4, "claude-sonnet-5-6", None)]


def test_a_long_prompt_costs_more_on_haiku_only():
    """Over 100,000 prompt tokens, cached ones included, the whole call has the higher price (Anthropic's pricing page)."""
    at = {"input_tokens": 60_000, "output_tokens": 1000, "cache_read_input_tokens": 30_000, "cache_creation_input_tokens": 10_000}
    over = {**at, "input_tokens": 60_001}
    assert builder.cost_usd("claude-haiku-5-5", at) == pytest.approx(0.00805)
    assert builder.cost_usd("claude-haiku-5-5", over) == pytest.approx(0.0402505)
    assert builder.cost_usd("claude-sonnet-5-6", over) == pytest.approx(0.158002)
