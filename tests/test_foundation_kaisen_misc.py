"""F2: package steward ownership of the foundation's pins, and the prompts."""
import json

from app.kaisen import appfoundation, builder, llm, packages
from tests.foundation_kaisen_support import fd_build
from tests.kaisen_helpers import db, ok  # noqa: F401
from tests.test_kaisen_api import _new_build, fakes, team  # noqa: F401 (fixtures)


def _f(kind, name, current):
    return {"kind": kind, "ecosystem": "pypi", "name": name, "current": current}


def test_foundation_pins_are_never_findings_but_the_builders_packages_still_are(team):
    _, a, _, _, pid = team
    bid = fd_build(a, pid)
    owned = packages.foundation_owned(db(), bid)
    assert {"fastapi", "starlette", "sqlalchemy", "pymysql", "psycopg"} <= owned
    inp = {"findings": [_f("outdated", "fastapi", "0.167.0"), _f("unpinned", "starlette", ">=1.10.0"), _f("outdated", "requests", "2.0.0")]}
    looked = {("pypi", "fastapi"): ok("9.0.0"), ("pypi", "starlette"): ok("9.0.0"), ("pypi", "requests"): ok("9.0.0")}
    findings, _ = packages.build_findings(inp, looked, "", owned)
    assert findings == ["requests 2.0.0 -> 9.0.0 (pypi)"]
    findings, _ = packages.build_findings(inp, looked, "")  # a build without the foundation keeps its fastapi findings
    assert len(findings) == 3


def test_scan_skips_the_library_and_its_pins_and_asks_for_nothing_when_only_pins_remain(team):
    _, a, _, _, pid = team
    bid = fd_build(a, pid, extra={"requirements.txt": "\n".join(appfoundation.library_requirements()) + "\n"})
    found = packages.scan(builder.Workspace(db(), bid))
    assert found["manifests"] == []  # no model call: nothing here is the builder's
    bid2 = fd_build(a, pid, name="Two", extra={"requirements.txt": "requests==2.0.0\n"})
    assert packages.scan(builder.Workspace(db(), bid2))["manifests"] == ["requirements.txt"]


def test_scan_of_a_build_without_the_foundation_is_unchanged(team):
    _, a, _, _, pid = team
    bid = _new_build(a, pid, files={"kaisen.json": '{"runtime": "python"}', "requirements.txt": "fastapi==0.167.0\n",
                                    "foundation/requirements.txt": "x==1\n"})
    assert packages.scan(builder.Workspace(db(), bid))["manifests"] == ["foundation/requirements.txt", "requirements.txt"]


def test_the_builder_prompt_has_the_foundation_section():
    p = llm.build_system()
    assert "{{" not in p
    assert "## App foundation (accounts, roles, admin)" in p
    for needle in ("never write your own password hashing", "require_user", "require_role", "foundation/README.md",
                   "as_admin", "Data model", "health path stays public"):
        assert needle in p.replace("Never write your own", "never write your own")


def test_the_reviewer_prompt_trusts_the_foundation_and_checks_routes():
    text = llm.reviewer_system()
    assert "trusted platform code" in text and "require_user" in text and "no second sign-in" in text
    assert json.dumps(text)  # renders
