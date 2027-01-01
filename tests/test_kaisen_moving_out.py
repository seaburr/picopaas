"""An app leaves Kaisen, by hand or because its code was changed on GitHub, and keeps all it has. It can return until it has an
image of its own (docs/design/kaisen-moving-out.md)."""
import pytest

from app import config, models
from app.kaisen import github, moving, pushing
from app.kaisen.models import KaisenBuild, KaisenBundle, KaisenFile, KaisenInbox, KaisenPush, KaisenRun
from app.providers.fake import FakeKubeProvider, FakeMySQLAdmin, FakeObjectStore
from app.reconciler import delete_app
from app.routers import kaisen as routes
from tests.kaisen_helpers import db
from tests.test_kaisen_api import _add_files, _audit, fakes, team  # noqa: F401
from tests.test_kaisen_push_jobs import _ready

OWN = "ghcr.io/me/app:1"
EDITED = "The code on the branch kaisen/todo-list was changed outside Kaisen, and Kaisen's next push would undo those changes."


@pytest.fixture(autouse=True)
def _nothing_looked_at():
    routes._looked.clear()


def test_which_commits_are_ours():
    mark = "Kaisen: Tea\n\nKaisen-Build: 7\nKaisen-Tree: t1"
    assert github.is_ours(mark, "t1", 7) and github.is_ours(mark.replace("\n", "\r\n"), "t1", 7)
    assert not github.is_ours(mark, "t2", 7)  # amended, with the message kept
    assert not github.is_ours(mark, "t1", 8)  # another build's
    assert not github.is_ours("Fix a typo", "t1", 7)
    assert not github.is_ours(f'Revert "Kaisen: Tea"\n\n{mark}', "t0", 7)
    assert github.is_ours("Kaisen: Tea", "t1", 7)  # from before the marks
    assert not github.is_ours("Kaisen: Tea\n\nand mine", "t1", 7)


@pytest.mark.parametrize("image, ours", [("ghcr.io/x/rt:2", True), ("ghcr.io/x/rt@sha256:" + "b" * 64, True), ("ghcr.io/x/rt", True),
                                         ("ghcr.io/x/rt2:1", False), ("localhost:5000/x/rt:1", False), ("rt", False)])
def test_which_images_are_kaisens(monkeypatch, image, ours):
    monkeypatch.setattr(config, "KAISEN_RUNTIME_IMAGE", "ghcr.io/x/rt:1@sha256:" + "a" * 64)
    assert moving.on_runtime(image) is ours
    monkeypatch.setattr(config, "KAISEN_RUNTIME_IMAGE", "")
    assert not moving.on_runtime(image)


def _rest(bid, status="done"):
    s = db()
    s.query(KaisenRun).filter_by(build_id=bid).update({"status": status})
    s.get(KaisenBuild, bid).status = status
    s.commit()


def _deployed(team, files=None):
    a, bid = _ready(team)
    if files:
        _add_files(bid, files)
    _rest(bid)
    r = a.post(f"/kaisen/builds/{bid}/deploy")
    assert r.status_code == 200, r.text
    return a, bid, r.json()["app_id"]


def _pushed(team):
    a, bid, app = _deployed(team)
    assert a.post(f"/kaisen/builds/{bid}/push").json()["status"] == "done"
    return a, bid, app


@pytest.mark.parametrize("said, known", [
    ("Pushed to https://github.com/me/app/tree/main", True), ("Pushed to https://github.com/me/app/tree/main (PR: x)", True),
    ("Pushed to https://github.com/me/app/tree/main. Not pushed because", True), ("Pushed to https://github.com/me/app/tree/main-2", False),
    ("Pushed to https://github.com/me/app/tree/mai", False), ("Automatic push failed: x", False)])
def test_what_counts_as_pushed_before(team, fakes, said, known):
    bid = _ready(team)[1]
    s = db()
    s.add(KaisenInbox(build_id=bid, kind="push", text=said))
    s.commit()
    assert pushing.pushed_before(s, s.get(KaisenBuild, bid), pushing.Output(mode="github", repo="me/app", branch="main", token="x")) is known


@pytest.mark.parametrize("path, body", [("feedback", {"text": "more"}), ("run", None), ("push", None), ("check", None)])
def test_a_change_outside_moves_the_build_out(team, fakes, path, body):
    a, bid, app = _pushed(team)
    url = f"/kaisen/builds/{bid}"
    before = a.get(f"/apps/{app}").json()
    fakes.github.edited = True
    r = a.post(f"{url}/{path}", json=body)
    if path in ("feedback", "run"):
        assert r.status_code == 409 and r.json()["detail"] == EDITED + moving.SO_MOVED
    b = a.get(url).json()
    assert b["status"] == "moved" and b["app_id"] is None and len(b["runs"]) == 1
    assert b["moved"] == {"reason": "edited", "message": EDITED + moving.SO_MOVED, "app_id": app, "app_name": "Todo list", "stuck": None,
                          "url": "https://github.com/octo/guitar-tuner/commit/" + "e" * 40}
    assert b["push"]["error_code"] == "edited_outside"
    assert db().query(KaisenPush).filter_by(build_id=bid).count() == 2
    after = a.get(f"/apps/{app}").json()
    assert after.pop("kaisen_build_id") is None and before.pop("kaisen_build_id") == bid and after == before  # nothing else, no restart
    assert len(fakes.github.pushes) == 1 and len(_audit("kaisen.move_out")) == 1


def test_a_moved_build_is_read_only(team, fakes):
    a, bid, app = _deployed(team)
    url = f"/kaisen/builds/{bid}"
    assert a.post(url + "/move-out").json()["moved"]["reason"] == "by_hand"
    for method, path, body in (("post", "/run", None), ("post", "/feedback", {"text": "x"}), ("post", "/feedback", {"text": "x", "mode": "discuss"}),
                               ("post", "/deploy", None), ("post", "/push", None), ("post", "/move-out", None), ("put", "/output", {"mode": "download"}),
                               ("put", "/instructions", {"text": "x"}), ("put", "/secrets/A_KEY", {"value": "not-a-key-at-all"}),
                               ("put", "/browser-errors", {"enabled": False}), ("post", "/snapshots/1/restore", None), ("delete", "/uploads/1", None)):
        r = a.request(method, url + path, json=body)
        assert (r.status_code, r.json()["detail"]) == (409, moving.READ_ONLY), path
    assert a.get(url + "/download").status_code == 200 and a.get(url + "/snapshots").status_code == 200
    assert a.post(url + "/check").json() == {"moved": True}
    assert a.post(url + "/fork", json={}).status_code == 201


def test_not_while_kaisen_works(team, fakes):
    a, bid, app = _pushed(team)
    _rest(bid, "running")
    r = a.post(f"/kaisen/builds/{bid}/move-out")
    assert r.status_code == 409 and "Stop the run first" in r.json()["detail"]
    fakes.github.edited = True
    assert a.post(f"/kaisen/builds/{bid}/push").json()["message"] == EDITED
    assert a.get(f"/kaisen/builds/{bid}").json()["status"] == "running"
    _rest(bid)
    assert a.post(f"/kaisen/builds/{bid}/check").json() == {"moved": True}


@pytest.mark.parametrize("fail", [github.GitHubError("Could not reach GitHub.", "unreachable"), RuntimeError("boom")])
def test_nothing_moves_when_github_cannot_tell(team, fakes, fail):
    a, bid, _ = _pushed(team)
    fakes.github.fail = fail
    assert a.post(f"/kaisen/builds/{bid}/feedback", json={"text": "more"}).status_code == 200
    assert fakes.github.checks == 1


def test_an_open_page_asks_github_now_and_then(team, fakes, monkeypatch):
    a, bid, _ = _pushed(team)
    for _ in range(3):
        assert a.post(f"/kaisen/builds/{bid}/check").json() == {"moved": False}
    assert fakes.github.checks == 1
    monkeypatch.setattr(config, "KAISEN_OUTSIDE_CHECK_SECONDS", 0)
    a.post(f"/kaisen/builds/{bid}/check")
    assert fakes.github.checks == 2


def test_return_goes_on_in_a_new_branch_if_the_old_one_has_changes(team, fakes):
    jobs = '{"runtime": "static", "jobs": [{"name": "tidy", "schedule": "0 3 * * *", "command": ["true"]}]}'
    a, bid, app = _pushed(team)
    s = db()
    s.query(KaisenFile).filter_by(build_id=bid, path="kaisen.json").update({"content": jobs})
    s.add(models.AppJob(app_id=app, name="tidy", schedule="0 3 * * *", command=["true"], source="kaisen"))
    s.add(models.AppJob(app_id=app, name="mine", schedule="0 3 * * *", command=["true"], source="user"))
    s.commit()

    def sources():
        x = db()
        x.expire_all()
        return {j.name: j.source for j in x.query(models.AppJob).filter_by(app_id=app)}
    url = f"/kaisen/builds/{bid}"
    fakes.github.edited = True
    assert a.post(url + "/run").status_code == 409 and sources() == {"tidy": "user", "mine": "user"}
    r = a.post(url + "/return")
    b = r.json()
    assert r.status_code == 200 and b["status"] == "done" and b["moved"] is None and b["app_id"] == app
    assert b["output"]["branch"] == "kaisen/todo-list-2" and b["push"]["error_code"] is None and sources() == {"tidy": "kaisen", "mine": "user"}
    assert a.post(url + "/return").status_code == 409
    assert a.post(url + "/feedback", json={"text": "more"}).status_code == 200
    a.post(url + "/move-out")


def test_return_keeps_the_branch_if_nothing_is_wrong_with_it(team, fakes):
    a, bid, app = _pushed(team)
    a.post(f"/kaisen/builds/{bid}/move-out")
    assert a.post(f"/kaisen/builds/{bid}/return").json()["output"]["branch"] == ""
    assert a.post(f"/kaisen/builds/{bid}/deploy").json()["app_id"] == app


def test_no_return_after_an_image_of_ones_own(team, fakes):
    a, bid, app = _deployed(team)
    a.post(f"/kaisen/builds/{bid}/move-out")
    info = a.get(f"/apps/{app}/moved").json()
    assert info == {"build_id": bid, "build_name": "Todo list", "on_runtime": True, "reason": "by_hand", "message": None, "url": None, "stuck": None,
                    "repo": "octo/guitar-tuner", "branch": "kaisen/todo-list", "health_path": "/", "dockerfile": False}
    s = db()
    for k in ("KAISEN_FOUNDATION_TEST_PASSWORD", "KAISEN_BROWSER_ERRORS_TOKEN", "MINE"):
        s.add(models.AppEnvVar(app_id=app, key=k, value_encrypted="x", is_secret=True))
    s.commit()
    r = a.patch(f"/apps/{app}", json={"image": OWN})
    assert r.status_code == 200, r.text
    keys = {e["key"] for e in r.json()["env"]}
    assert {"MINE", "KAISEN_BUNDLE_URL", "KAISEN_BUNDLE_SHA256"} <= keys and not keys & {"KAISEN_FOUNDATION_TEST_PASSWORD", "KAISEN_BROWSER_ERRORS_TOKEN"}
    assert a.get(f"/apps/{app}/moved").json()["on_runtime"] is False
    r = a.post(f"/kaisen/builds/{bid}/return")
    assert (r.status_code, r.json()["detail"]) == (409, moving.OWN_IMAGE)


def test_only_members_and_only_moved_apps(team, fakes):
    a, bid, app = _deployed(team)
    _, _, b, outsider, _ = team
    assert a.get(f"/apps/{app}/moved").status_code == 404
    for path in ("move-out", "return", "check"):
        assert outsider.post(f"/kaisen/builds/{bid}/{path}").status_code == 404
    assert b.post(f"/kaisen/builds/{bid}/move-out").status_code == 200
    assert outsider.get(f"/apps/{app}/moved").status_code == 404 and b.get(f"/apps/{app}/moved").status_code == 200


def _bundles(bid):
    s = db()
    s.expire_all()
    return s.query(KaisenBundle).filter_by(build_id=bid).count()


@pytest.mark.parametrize("moved", [False, True])
def test_an_app_that_outlives_its_build_keeps_its_code(team, fakes, moved):
    a, bid, app = _deployed(team)
    if moved:
        a.post(f"/kaisen/builds/{bid}/move-out")
    assert a.delete(f"/kaisen/builds/{bid}").status_code == 204
    assert _bundles(bid) == 1
    info = a.get(f"/apps/{app}/moved").json()
    assert info["build_id"] is None and info["on_runtime"] and info["dockerfile"] is None
    assert a.delete(f"/apps/{app}").status_code == 204
    s = db()
    delete_app(s, s.get(models.App, app), kube=FakeKubeProvider(), mysql_admin_factory=FakeMySQLAdmin, object_store=FakeObjectStore())
    assert _bundles(bid) == 0


def test_the_code_goes_with_the_app_and_the_build(team, fakes):
    a, bid, app = _deployed(team)
    assert a.delete(f"/kaisen/builds/{bid}?delete_app=true").status_code == 204
    assert _bundles(bid) == 0


def test_deleting_the_app_leaves_the_moved_build(team, fakes):
    a, bid, app = _deployed(team)
    a.post(f"/kaisen/builds/{bid}/move-out")
    a.delete(f"/apps/{app}")
    b = a.get(f"/kaisen/builds/{bid}").json()
    assert b["moved"]["app_id"] is None
    assert a.post(f"/kaisen/builds/{bid}/return").json()["status"] == "done"


def test_another_project_learns_nothing_of_the_build(team, fakes):
    a, bid, app = _pushed(team)
    assert a.post(f"/kaisen/builds/{bid}/move-out").status_code == 200
    other = a.post("/projects", json={"name": "Elsewhere"}).json()["id"]
    s = db()
    s.get(models.App, app).project_id = other
    s.commit()
    got = a.get(f"/apps/{app}/moved").json()
    assert got.pop("on_runtime") is True and set(got.values()) == {None}
    assert "another project" in a.get(f"/kaisen/builds/{bid}").json()["moved"]["stuck"]
