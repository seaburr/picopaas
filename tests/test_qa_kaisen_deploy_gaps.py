"""Kaisen deploy guards (who may still deploy) and the preview probe's behaviour against an unreachable app."""
from datetime import datetime, timezone

import httpx
import pytest

from app import models
from app.kaisen import deploy as deploy_mod
from app.kaisen.models import KaisenBuild
from app.providers.fake import FakeRegistry
from tests.kaisen_helpers import db
from tests.test_kaisen_api import _new_build, fakes, team  # noqa: F401 (fixtures)


def _deploy(bid):
    s = db()
    return deploy_mod.deploy_build(s, s.get(KaisenBuild, bid), FakeRegistry(default_size_bytes=1024))


def test_a_creator_who_is_no_longer_active_cannot_deploy(team):
    _, a, b, c, pid = team
    bid = _new_build(a, pid)
    s = db()
    s.get(models.User, s.get(KaisenBuild, bid).created_by).status = "suspended"
    s.commit()
    with pytest.raises(deploy_mod.DeployError, match="account not active") as e:
        _deploy(bid)
    assert e.value.final


def test_a_deleted_project_cannot_be_deployed_into(team):
    _, a, b, c, pid = team
    bid = _new_build(a, pid)
    s = db()
    s.get(models.Project, pid).deleted_at = datetime.now(timezone.utc).replace(tzinfo=None)
    s.commit()
    with pytest.raises(deploy_mod.DeployError, match="project this build belongs to was deleted") as e:
        _deploy(bid)
    assert e.value.final
    assert db().query(models.App).filter_by(kaisen_build_id=bid).count() == 0


def test_the_probe_reports_an_unreachable_preview_as_no_answer_not_an_exception(monkeypatch):
    def down(*a, **k):
        raise httpx.ConnectError("refused")

    monkeypatch.setattr(deploy_mod.httpx, "get", down)
    rt = deploy_mod.PlatformRuntime(lambda: None)
    assert rt.probe_ex("https://p.example.test/") == (None, "")
    monkeypatch.setattr(deploy_mod.httpx, "Client", lambda *a, **k: (_ for _ in ()).throw(httpx.ConnectError("refused")))
    assert rt.request("GET", "https://p.example.test/", None, {}, 1024) is None


def test_redirect_location_from_the_untrusted_app_is_reduced_to_a_safe_path():
    assert deploy_mod._location_path("http://[::1/evil") == "(unreadable)"  # unparsable URL
    assert deploy_mod._location_path("https://evil.test/login?next=/x#f") == "/login"
    assert deploy_mod._location_path("  https://evil.test") == "/"
