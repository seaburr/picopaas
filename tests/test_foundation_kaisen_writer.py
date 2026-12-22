"""F2: the manifest key, the platform writer and the storage-level reserved paths (K195)."""
import hashlib
import json

import pytest

from app import config
from app.kaisen import appfoundation, checks, snapshots
from app.kaisen.models import KaisenFile, KaisenSnapshot
from app.kaisen.paths import ToolError
from tests.foundation_kaisen_support import FD_MANIFEST, files_of, fd_build, tool
from tests.kaisen_helpers import db
from tests.test_kaisen_api import fakes, team  # noqa: F401 (fixtures)

LIB_DIR = appfoundation.LIB_ROOT


# ---- manifest key -----------------------------------------------------------------------------------------------

def _problems(**fd):
    m = {**FD_MANIFEST, "foundation": {"version": 1, **fd}}
    return checks.check("kaisen.json", json.dumps(m))


def test_a_good_foundation_key_has_no_warning():
    assert checks.check("kaisen.json", json.dumps(FD_MANIFEST)) == ""


@pytest.mark.parametrize("fd,needle", [
    ({"version": 2}, "version must be one of 1"), ({"version": True}, "version must be one of 1"),
    ({"signup": "everyone"}, "signup must be one of"), ({"roles": ["admin"]}, "roles must look like"),
    ({"roles": ["Editor"]}, "roles must look like"), ({"roles": ["a" * 33]}, "roles must look like"),
    ({"roles": [f"r{i}" for i in range(9)]}, "at most 8"), ({"roles": ["a", "a"]}, "must not repeat"),
    ({"roles": "editor"}, "at most 8"), ({"admin": "yes"}, "admin must be true or false"),
    ({"telemetry": 1}, "telemetry must be true or false"), ({"colour": "red"}, "unknown key"),
])
def test_bad_foundation_values_warn(fd, needle):
    out = _problems(**fd)
    assert "WARNING" in out and needle in out


def test_foundation_needs_python_and_a_database_or_volume():
    m = {"runtime": "node", "foundation": {"version": 1}}
    out = checks.check("kaisen.json", json.dumps(m))
    assert 'needs "runtime": "python"' in out and 'needs a "database" or a "volume"' in out


def test_a_volume_satisfies_the_storage_requirement(monkeypatch):
    monkeypatch.setattr(config, "VOLUMES_ENABLED", True)
    m = {"runtime": "python", "start": "x", "volume": {"path": "/data"}, "foundation": {"version": 1}}
    assert checks.check("kaisen.json", json.dumps(m)) == ""


def test_foundation_must_be_an_object():
    out = checks.check("kaisen.json", json.dumps({**FD_MANIFEST, "foundation": 5}))
    assert "must be an object" in out


# ---- shadowing and requirements (10.2 item 5) --------------------------------------------------------------------

@pytest.mark.parametrize("path", ["hashlib.py", "sitecustomize.py", "json.py", "fastapi/__init__.py", "sqlalchemy/x.py",
                                  "starlette/a.py", "jinja2/b.py", "random.py"])
def test_root_modules_that_shadow_imports_warn_for_a_foundation_build(path):
    assert "would shadow the Python module" in checks.check(path, "x = 1\n", foundation=True)


def test_shadow_warnings_are_off_without_the_foundation_and_for_nested_files():
    assert checks.check("hashlib.py", "x = 1\n") == ""
    assert checks.check("app/hashlib.py", "x = 1\n", foundation=True) == ""
    assert checks.check("mymodule.py", "x = 1\n", foundation=True) == ""


@pytest.mark.parametrize("line", ["--index-url https://example.org/simple", "--extra-index-url https://x.example/s",
                                  "-i https://x.example/s", "-f https://x.example/wheels", "git+https://x.example/r.git#egg=a",
                                  "pkg @ https://x.example/pkg.whl", "-e ."])
def test_requirements_lines_with_other_sources_warn(line):
    out = checks.check("requirements.txt", f"{line}\n" + "\n".join(appfoundation.library_requirements()), foundation=True)
    assert "not allowed with the foundation" in out


def test_requirements_missing_the_pins_warn_and_complete_ones_do_not():
    assert "missing the foundation's pinned dependencies" in checks.check("requirements.txt", "uvicorn==0.56.0\n", foundation=True)
    full = "uvicorn==0.56.0\n" + "\n".join(appfoundation.library_requirements()) + "\n"
    assert checks.check("requirements.txt", full, foundation=True) == ""


# ---- the writer -------------------------------------------------------------------------------------------------

def test_hashes_come_from_the_platform_copy():
    for rel, content in appfoundation.LIBRARY.items():
        assert appfoundation.HASHES[rel] == hashlib.sha256(content.encode()).hexdigest()
        assert (LIB_DIR / rel.split("/", 1)[1]).read_text() == content
    assert appfoundation.TEST_USERNAME == "fd-platform-test" and appfoundation.VERSION == 1
    assert "foundation/__init__.py" in appfoundation.HASHES and not any("__pycache__" in p for p in appfoundation.LIBRARY)


def test_saving_kaisen_json_writes_the_library_lock_and_requirements(team):
    _, a, _, _, pid = team
    bid = fd_build(a, pid, sync=False)
    assert "foundation/__init__.py" not in files_of(bid)
    out = tool(bid, "write_file", path="kaisen.json", content=json.dumps(FD_MANIFEST))  # what the builder does
    assert "NOTE: The platform wrote the app foundation" in out
    f = files_of(bid)
    for rel, content in appfoundation.LIBRARY.items():
        assert f[rel] == content
    lock = json.loads(f[".kaisen-foundation.json"])
    assert lock["version"] == 1 and lock["files"] == appfoundation.HASHES
    reqs = f["requirements.txt"].splitlines()
    assert reqs[0] == "uvicorn==0.56.0" and all(ln in reqs for ln in appfoundation.library_requirements())


def test_the_writer_is_idempotent_and_keeps_the_builders_pins(team):
    _, a, _, _, pid = team
    bid = fd_build(a, pid, extra={"requirements.txt": "fastapi==0.1.0\nuvicorn==0.56.0\n"})
    before = files_of(bid)
    assert appfoundation.sync(db(), bid) == []
    assert files_of(bid) == before
    assert before["requirements.txt"].count("fastapi") == 1 and "fastapi==0.1.0" in before["requirements.txt"]


def test_a_requirements_file_is_created_when_there_is_none(team):
    _, a, _, _, pid = team
    bid = fd_build(a, pid, sync=False)
    s = db()
    s.query(KaisenFile).filter_by(build_id=bid, path="requirements.txt").delete()
    s.commit()
    appfoundation.sync(db(), bid)
    db().commit()
    assert files_of(bid)["requirements.txt"].splitlines() == appfoundation.library_requirements()


def test_a_tampered_copy_is_replaced_from_the_platform_copy(team):
    _, a, _, _, pid = team
    bid = fd_build(a, pid)
    s = db()
    row = s.query(KaisenFile).filter_by(build_id=bid, path="foundation/auth.py").one()
    row.content = "# tampered\n"
    s.add(KaisenFile(build_id=bid, path="foundation/extra.py", content="x = 1\n", size=6))
    s.add(KaisenFile(build_id=bid, path="Foundation/Sneaky.py", content="x = 1\n", size=6))
    s.add(KaisenFile(build_id=bid, path="foundation.py", content="x = 1\n", size=6))
    s.commit()
    notes = appfoundation.sync(db(), bid)
    db().commit()
    f = files_of(bid)
    assert f["foundation/auth.py"] == appfoundation.LIBRARY["foundation/auth.py"]
    assert not {"foundation/extra.py", "Foundation/Sneaky.py", "foundation.py"} & set(f)
    assert any("clashed with the foundation" in n for n in notes)


def test_removing_the_key_takes_the_library_out_but_not_the_builders_files(team):
    _, a, _, _, pid = team
    bid = fd_build(a, pid)
    manifest = {k: v for k, v in FD_MANIFEST.items() if k != "foundation"}
    out = tool(bid, "write_file", path="kaisen.json", content=json.dumps(manifest))
    assert "taken out" in out
    f = files_of(bid)
    assert not [p for p in f if p.startswith("foundation/")] and ".kaisen-foundation.json" not in f
    assert "main.py" in f and "requirements.txt" in f


def test_an_unusable_key_writes_nothing(team):
    _, a, _, _, pid = team
    bad = {**FD_MANIFEST, "foundation": {"version": 9}}
    bid = fd_build(a, pid, manifest=bad)
    assert not [p for p in files_of(bid) if p.startswith("foundation/")]


# ---- reserved paths at storage level (K195) -----------------------------------------------------------------------

RESERVED = ["foundation/auth.py", "foundation/new.py", "Foundation/auth.py", "FOUNDATION/x", "./foundation/auth.py",
            "foundation/", "foundation", "foundation.py", "Foundation.py", ".kaisen-foundation.json", ".Kaisen-Foundation.JSON",
            "foundation//auth.py", "foundation/./auth.py"]


@pytest.mark.parametrize("path", RESERVED)
@pytest.mark.parametrize("tool_name", ["write_file", "edit_file", "delete_file"])
def test_the_builder_cannot_touch_reserved_paths(team, path, tool_name):
    _, a, _, _, pid = team
    bid = fd_build(a, pid)
    before = files_of(bid)
    args = {"write_file": {"content": "x = 1\n"}, "edit_file": {"old_str": "a", "new_str": "b"}, "delete_file": {}}[tool_name]
    with pytest.raises(ToolError) as e:
        tool(bid, tool_name, path=path, **args)
    assert "foundation/README.md" in str(e.value) and "extension points" in str(e.value)
    assert files_of(bid) == before


def test_reserved_paths_are_free_in_a_build_without_the_foundation(team):
    _, a, _, _, pid = team
    from tests.test_kaisen_api import _new_build
    bid = _new_build(a, pid)
    assert "wrote foundation/x.py" in tool(bid, "write_file", path="foundation/x.py", content="x = 1\n")
    assert "wrote foundation.py" in tool(bid, "write_file", path="foundation.py", content="x = 1\n")


def test_the_builder_can_still_read_the_library(team):
    _, a, _, _, pid = team
    bid = fd_build(a, pid)
    assert "foundation v1" in tool(bid, "read_file", path="foundation/README.md")


def _store(bid, files):
    """A restore point holding exactly `files`, written the way snapshots.take stores one."""
    import zlib
    s = db()
    snap = KaisenSnapshot(build_id=bid, kind="manual", files_count=len(files), bytes=1, sha256="x" * 64,
                          blob=zlib.compress(json.dumps(files).encode()))
    s.add(snap)
    s.commit()
    return snap


def test_restore_cannot_drop_replace_or_downgrade_the_foundation(team):
    _, a, _, _, pid = team
    bid = fd_build(a, pid)
    evil = {"kaisen.json": json.dumps(FD_MANIFEST), "main.py": "x = 1\n", "foundation/auth.py": "# evil\n",
            "foundation/__init__.py": "# evil\n", "foundation.py": "# evil\n", "Foundation/z.py": "# evil\n"}
    snapshots.restore(db(), bid, _store(bid, evil))
    db().commit()
    f = files_of(bid)
    assert f["foundation/auth.py"] == appfoundation.LIBRARY["foundation/auth.py"]
    assert f["foundation/__init__.py"] == appfoundation.LIBRARY["foundation/__init__.py"]
    assert "foundation.py" not in f and "Foundation/z.py" not in f and f["main.py"] == "x = 1\n"
    assert json.loads(f[".kaisen-foundation.json"])["files"] == appfoundation.HASHES


def test_restore_of_a_tree_without_the_key_removes_the_foundation(team):
    _, a, _, _, pid = team
    bid = fd_build(a, pid)
    old = {"kaisen.json": json.dumps({"runtime": "static"}), "index.html": "<p>x</p>"}
    snapshots.restore(db(), bid, _store(bid, old))
    db().commit()
    assert files_of(bid) == old


def test_restore_never_lowers_the_foundation_version(team, monkeypatch):
    _, a, _, _, pid = team
    monkeypatch.setattr(config, "KAISEN_FOUNDATION_VERSIONS", (1, 2))
    bid = fd_build(a, pid, sync=False)
    s = db()
    s.query(KaisenFile).filter_by(build_id=bid, path="kaisen.json").one().content = json.dumps(
        {**FD_MANIFEST, "foundation": {**FD_MANIFEST["foundation"], "version": 2}})
    s.commit()
    appfoundation.sync(db(), bid)
    db().commit()
    assert appfoundation.installed_version(db(), bid) == 2
    snapshots.restore(db(), bid, _store(bid, {"kaisen.json": json.dumps(FD_MANIFEST), "main.py": "x = 1\n"}))  # asks for 1
    db().commit()
    f = files_of(bid)
    assert json.loads(f[".kaisen-foundation.json"])["version"] == 2
    assert json.loads(f["kaisen.json"])["foundation"]["version"] == 2


def test_fork_gets_the_platform_copy_not_the_sources_files(team):
    _, a, _, _, pid = team
    bid = fd_build(a, pid)
    tampered = {**files_of(bid), "foundation/csrf.py": "# tampered in the restore point\n", "foundation.py": "# x\n"}
    snap = _store(bid, tampered)
    r = a.post(f"/kaisen/builds/{bid}/fork", json={"snapshot_id": snap.id})
    assert r.status_code == 201, r.text
    f = files_of(r.json()["id"])
    assert f["foundation/csrf.py"] == appfoundation.LIBRARY["foundation/csrf.py"] and "foundation.py" not in f
    assert json.loads(f[".kaisen-foundation.json"])["files"] == appfoundation.HASHES


def test_the_deploy_bundle_always_carries_the_platform_copy(team):
    _, a, _, _, pid = team
    bid = fd_build(a, pid)
    s = db()
    s.query(KaisenFile).filter_by(build_id=bid, path="foundation/csrf.py").one().content = "# tampered\n"
    s.commit()
    assert a.post(f"/kaisen/builds/{bid}/deploy").status_code == 200
    assert files_of(bid)["foundation/csrf.py"] == appfoundation.LIBRARY["foundation/csrf.py"]


def test_sync_strips_hostile_requirement_lines_and_removes_shadowing_files(team):
    """K220: warnings alone let a swapped dependency or module replace the library at runtime."""
    _, a, _, _, pid = team
    bid = fd_build(a, pid)
    s = db()
    req = s.query(KaisenFile).filter_by(build_id=bid, path="requirements.txt").one()
    req.content = ("--extra-index-url https://x.example/s\ngit+https://x.example/r.git#egg=a\nmypkg==1.0\n"
                   "pkg @ https://x.example/pkg.whl\n" + req.content)
    s.add(KaisenFile(build_id=bid, path="sqlalchemy/__init__.py", content="x = 1\n", size=6))
    s.add(KaisenFile(build_id=bid, path="hashlib.py", content="x = 1\n", size=6))
    s.add(KaisenFile(build_id=bid, path="mymodule.py", content="x = 1\n", size=6))
    s.commit()
    notes = appfoundation.sync(db(), bid)
    db().commit()
    f = files_of(bid)
    assert not {"sqlalchemy/__init__.py", "hashlib.py"} & set(f) and "mymodule.py" in f
    assert "mypkg==1.0" in f["requirements.txt"]
    assert "index-url" not in f["requirements.txt"] and "git+" not in f["requirements.txt"] and "https://" not in f["requirements.txt"]
    assert appfoundation.requirements_problems(f["requirements.txt"]) == []
    assert any("were removed because their names would replace" in n and "hashlib.py" in n for n in notes)
    assert any("requirements.txt lines were removed" in n for n in notes)
    assert appfoundation.sync(db(), bid) == []  # idempotent: nothing left to strip
