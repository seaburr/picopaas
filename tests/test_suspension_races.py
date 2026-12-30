"""Changes that arrive while a request waits for something outside: a suspension, or another domain (K252, K253)."""
import pytest
from sqlalchemy import update

from app import custom_domains, models
from app.dependencies import get_registry
from app.providers.fake import FakeRegistry
from tests.conftest import DEFAULT_FAKE_IMAGE_SIZE_BYTES, register_and_login

APP = {"name": "web", "image": "ghcr.io/example/demo:1.0", "port": 8080, "env": []}


@pytest.fixture()
def owner(make_client):
    admin = make_client()
    register_and_login(admin, "admin@example.com")
    c = make_client()
    register_and_login(c, "owner@example.com")
    return c


def _behind(db_session, app_id, **values):
    """Change the row the way another process would: the objects a request has already loaded don't notice."""
    db_session.execute(update(models.App).where(models.App.id == app_id).values(**values), execution_options={"synchronize_session": False})


def _row(db_session, app_id):
    db_session.expire_all()
    return db_session.get(models.App, app_id)


def test_suspension_during_an_image_check_stays(owner, db_session):
    from app.main import app as api
    app_id = owner.post("/apps", json=APP).json()["id"]

    class Slow(FakeRegistry):
        def inspect(self, image):
            _behind(db_session, app_id, status="suspended", suspended_via="admin")
            return super().inspect(image)

    api.dependency_overrides[get_registry] = lambda: Slow(default_size_bytes=DEFAULT_FAKE_IMAGE_SIZE_BYTES)
    r = owner.patch(f"/apps/{app_id}", json={"image": "ghcr.io/example/demo:2.0"})
    assert r.status_code == 200 and r.json()["status"] == "suspended"
    row = _row(db_session, app_id)
    assert (row.status, row.suspended_via, row.image) == ("suspended", "admin", "ghcr.io/example/demo:2.0")


@pytest.mark.parametrize("path,body", [("/apps", APP), ("/apps/spec", {"spec": "apiVersion: picopaas/v1\nname: web\nimage: x\nport: 8080\n"})])
def test_a_project_suspended_just_before_the_lock_gets_no_app(owner, db_session, monkeypatch, path, body):
    from app import projects
    real = projects.lock_project

    def lock(db, project_id):
        db.execute(update(models.Project).where(models.Project.id == project_id).values(status="suspended"), execution_options={"synchronize_session": False})
        real(db, project_id)

    monkeypatch.setattr(projects, "lock_project", lock)
    r = owner.post(path, json=body)
    assert r.status_code == 403, r.text
    assert db_session.query(models.App).count() == 0


@pytest.mark.parametrize("loaded", ["pending", "running"])
def test_any_status_written_from_an_older_read_loses(owner, db_session, loaded):
    app_id = owner.post("/apps", json=APP).json()["id"]
    _behind(db_session, app_id, status=loaded)
    row = _row(db_session, app_id)
    assert row.status == loaded
    _behind(db_session, app_id, status="suspended")
    row.status = "deploying"  # as the scheduler does after talking to the cluster
    db_session.commit()
    assert _row(db_session, app_id).status == "suspended"


def test_status_is_checked_even_if_it_was_never_loaded(owner, db_session):
    app_id = owner.post("/apps", json=APP).json()["id"]
    row = _row(db_session, app_id)
    _behind(db_session, app_id, status="suspended")
    db_session.expire(row)
    row.status = "pending"
    db_session.commit()
    assert _row(db_session, app_id).status == "suspended"


def test_lifting_a_suspension_and_suspending_still_work(owner, db_session):
    app_id = owner.post("/apps", json=APP).json()["id"]
    for status in ("suspended", "pending", "running"):
        row = _row(db_session, app_id)
        assert row.status != status
        row.status = status
        db_session.commit()
        assert _row(db_session, app_id).status == status


@pytest.mark.parametrize("change", [
    {"custom_domain": "other.example.org"}, {"custom_domain_token": "another"}, {"status": "suspended"}, {"custom_domain": None, "custom_domain_status": None},
])
def test_a_domain_check_only_counts_for_what_it_checked(owner, db_session, monkeypatch, change):
    app_id = owner.post("/apps", json=APP).json()["id"]
    assert owner.put(f"/apps/{app_id}/domain", json={"host": "blog.example.org"}).status_code == 200
    fails = False

    def slow(host, token):
        assert host == "blog.example.org" and token
        _behind(db_session, app_id, **change)
        if fails:
            raise custom_domains.CustomDomainError("No record yet.")
        return "direct"

    monkeypatch.setattr(custom_domains, "verify", slow)
    r = owner.post(f"/apps/{app_id}/domain/verify")
    assert r.status_code == 409 and "changed while" in r.json()["detail"]
    row = _row(db_session, app_id)
    assert row.custom_domain_status != "active" and row.custom_domain_verified_at is None
    for k, v in change.items():
        assert getattr(row, k) == v
    fails = True
    if "status" in change:
        return
    _behind(db_session, app_id, custom_domain="blog.example.org", custom_domain_status="pending", custom_domain_token="first")
    db_session.expire_all()
    assert owner.post(f"/apps/{app_id}/domain/verify").status_code == 200
    assert _row(db_session, app_id).custom_domain_error is None  # the message is about the domain that was replaced


def test_a_long_domain_error_fits_its_column(owner, db_session, monkeypatch):
    app_id = owner.post("/apps", json=APP).json()["id"]
    owner.put(f"/apps/{app_id}/domain", json={"host": "blog.example.org"})

    def fail(host, token):
        raise custom_domains.CustomDomainError("x" * 600)

    monkeypatch.setattr(custom_domains, "verify", fail)
    assert owner.post(f"/apps/{app_id}/domain/verify").status_code == 200
    assert len(_row(db_session, app_id).custom_domain_error) == 255
