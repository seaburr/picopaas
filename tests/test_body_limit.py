"""Request bodies are limited before anything reads them (K258)."""
import pytest

from app.body_limit import MOST, OPEN, TOO_LONG
from tests.conftest import DEFAULT_PASSWORD, register_and_login


def pad(n: int) -> bytes:
    return b"{}" + b" " * (n - 2)


def chunks(n: int):
    for i in range(0, n, 32 * 1024):
        yield pad(n)[i:i + 32 * 1024]


@pytest.mark.parametrize("path,size,known,want", [
    ("/auth/login", OPEN, False, 422), ("/auth/login", OPEN + 1, False, 413),
    ("/apps", MOST, True, 401), ("/apps", MOST + 1, True, 413),
])
def test_body_limit(client, path, size, known, want):
    headers = {"Content-Type": "application/json"} | ({"Authorization": "Bearer not-a-key"} if known else {})
    for content in (pad(size), chunks(size)):
        r = client.post(path, content=content, headers=headers)
        if want == 413 and not isinstance(content, bytes):  # FastAPI words what fails while it reads
            assert r.status_code == 400
            continue
        assert r.status_code == want, r.text[:200]
        if want == 413:
            assert r.json() == {"detail": TOO_LONG}
            assert r.headers["x-content-type-options"] == "nosniff"


@pytest.mark.parametrize("n,echo", [(100, True), (50_000, False)])
def test_what_is_wrong_is_told_without_repeating_it_all(make_client, n, echo):
    c = make_client()
    register_and_login(c, "admin@example.com")
    body = {"name": 5} | {f"k{i}": 1 for i in range(n)}
    r = c.post("/projects", json=body)
    detail = r.json()["detail"]
    assert r.status_code == 422 and len(detail) == 20 and len(r.content) < 10_000
    assert (detail[0]["input"] is not None) is echo
    if not echo:
        assert c.patch("/auth/me", json=body).status_code == 413  # open to accounts that nobody approved


def test_an_app_cannot_land_in_a_project_deleted_meanwhile(make_client, db_session, monkeypatch):
    """The other request deletes the project between the first check and the lock."""
    from app import models, projects

    c = make_client()
    register_and_login(c, "admin@example.com")
    pid = c.post("/projects", json={"name": "Team"}).json()["id"]
    lock = projects.lock_project

    def late(db, project_id):
        db.query(models.Project).filter_by(id=project_id).update({"deleted_at": projects._now()})
        lock(db, project_id)

    monkeypatch.setattr(projects, "lock_project", late)
    r = c.post("/apps", json={"name": "a", "image": "x/y:1", "port": 8080, "project_id": pid})
    assert r.status_code == 404 and db_session.query(models.App).count() == 0


def test_deleting_a_project_counts_its_apps_under_the_lock(make_client, db_session, monkeypatch):
    from app import models, projects

    c = make_client()
    register_and_login(c, "admin@example.com")
    pid = c.post("/projects", json={"name": "Team"}).json()["id"]
    lock = projects.lock_project

    def late(db, project_id):
        db.add(models.App(owner_id=1, project_id=pid, name="late", hostname="late", image="x/y:1", port=80, status="running"))
        lock(db, project_id)

    monkeypatch.setattr(projects, "lock_project", late)
    assert c.delete(f"/projects/{pid}").status_code == 409
    db_session.expire_all()
    assert db_session.get(models.Project, pid).deleted_at is None


def test_login_attempts_at_the_same_time_all_count(make_client, db_session, monkeypatch):
    """Nine others get past the first look before this one counts itself, and another ten while it does."""
    from app import config, ratelimit

    monkeypatch.setattr(config, "RATE_LIMIT_ENABLED", True)
    c = make_client()
    register_and_login(c, "admin@example.com")
    bump = ratelimit._bump

    def busy(db, key, window):
        for _ in range(config.LOGIN_EMAIL_MAX_FAILS + 1):
            bump(db, key, window)

    monkeypatch.setattr(ratelimit, "_bump", busy)
    r = c.post("/auth/login", json={"email": "admin@example.com", "password": DEFAULT_PASSWORD})
    assert r.status_code == 429 and int(r.headers["retry-after"]) > 0  # even the right one


def test_a_login_that_works_does_not_count_against_the_address(make_client, db_session, monkeypatch):
    from app import config, models, ratelimit

    monkeypatch.setattr(config, "RATE_LIMIT_ENABLED", True)
    c = make_client()
    register_and_login(c, "admin@example.com")
    for password, left in (("wrong", 1), (DEFAULT_PASSWORD, 1), ("wrong", 2)):
        c.post("/auth/login", json={"email": "admin@example.com", "password": password})
        db_session.expire_all()
        assert db_session.get(models.AuthThrottle, ratelimit.login_ip_key("testclient")).count == left
