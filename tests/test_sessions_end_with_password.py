"""A session ends when the account gets another password; the one that changed it goes on."""
import jwt

from app import config, models
from tests.conftest import DEFAULT_PASSWORD, register_and_login

NEW = "not-the-old-password"


def _login(make_client, password):
    c = make_client()
    assert c.post("/auth/login", json={"email": "admin@example.com", "password": password}).status_code == 200
    return c


def test_changing_the_password_ends_every_other_session(make_client):
    here = make_client()
    register_and_login(here, "admin@example.com")
    there, stolen = _login(make_client, DEFAULT_PASSWORD), here.cookies[config.SESSION_COOKIE_NAME]
    key = here.post("/api/keys", json={"name": "k"}).json()["key"]
    assert here.post("/auth/change-password", json={"current_password": "wrong-one", "new_password": NEW}).status_code == 400
    assert there.get("/auth/me").status_code == 200  # a failed try ends nothing
    r = here.post("/auth/change-password", json={"current_password": DEFAULT_PASSWORD, "new_password": NEW})
    assert r.status_code == 204 and "httponly" in r.headers["set-cookie"].lower()
    assert here.get("/auth/me").status_code == 200
    assert there.get("/auth/me").status_code == 401
    assert make_client().get("/auth/me", headers={"Cookie": f"{config.SESSION_COOKIE_NAME}={stolen}"}).status_code == 401
    assert make_client().get("/auth/me", headers={"Authorization": f"Bearer {key}"}).status_code == 200  # keys aren't sessions
    assert _login(make_client, NEW).get("/auth/me").status_code == 200


def test_changing_it_with_a_key_sets_no_cookie(make_client):
    web = make_client()
    register_and_login(web, "admin@example.com")
    key = web.post("/api/keys", json={"name": "k", "scope": "full"}).json()["key"]
    r = make_client().post("/auth/change-password", json={"current_password": DEFAULT_PASSWORD, "new_password": NEW},
                           headers={"Authorization": f"Bearer {key}"})
    assert r.status_code == 204 and "set-cookie" not in r.headers
    assert web.get("/auth/me").status_code == 401


def test_an_admin_reset_ends_the_users_sessions(make_client):
    admin, user = make_client(), make_client()
    register_and_login(admin, "admin@example.com")
    uid = register_and_login(user, "two@example.com").json()["id"]
    r = admin.post(f"/admin/users/{uid}/reset-password")
    assert r.status_code == 200 and "set-cookie" not in r.headers
    assert user.get("/auth/me").status_code == 401 and admin.get("/auth/me").status_code == 200
    # their own: this session stays, so that the temporary password can be read; the others end
    other, me = _login(make_client, DEFAULT_PASSWORD), admin.get("/auth/me").json()["id"]
    assert admin.post(f"/admin/users/{me}/reset-password").status_code == 200
    assert admin.get("/auth/me").status_code == 200 and other.get("/auth/me").status_code == 401


def test_sessions_from_before_the_mark_still_work(make_client, db_session):
    register_and_login(make_client(), "admin@example.com")
    uid = db_session.query(models.User).one().id
    old = jwt.encode({"sub": str(uid), "exp": 4102444800}, config.SECRET_KEY, algorithm=config.JWT_ALGORITHM)
    wrong = jwt.encode({"sub": str(uid), "exp": 4102444800, "pwd": "0" * 32}, config.SECRET_KEY, algorithm=config.JWT_ALGORITHM)
    for token, status in ((old, 200), (wrong, 401)):
        assert make_client().get("/auth/me", headers={"Cookie": f"{config.SESSION_COOKIE_NAME}={token}"}).status_code == status
