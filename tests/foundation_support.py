"""Shared helpers for the foundation tests: the package is loaded from its source dir, like a tenant project would."""
import sys
from pathlib import Path

from fastapi import Depends, FastAPI
from fastapi.testclient import TestClient

FOUNDATION_SRC = Path(__file__).resolve().parent.parent / "app" / "kaisen" / "foundation" / "python"
if str(FOUNDATION_SRC) not in sys.path:
    sys.path.insert(0, str(FOUNDATION_SRC))

from foundation import Foundation, require_role, require_user  # noqa: E402

ADMIN_PW = "not-the-password-0000"
ADMIN_NEW = "not-the-password-3333"
TEST_PW = "not-the-password-1111"
USER_PW = "not-the-password-2222"
BASE = "https://testserver"
HDR = {"Origin": BASE}  # what a browser sends on a same-origin form post


_FOUNDATIONS: list = []


def dispose_foundations():
    """Dispose the engines Foundation tests opened (conftest runs this after every test: no ResourceWarnings).
    Some tests build Foundation directly, so sweep every live Engine rather than track only make_app's."""
    import gc

    from sqlalchemy.engine import Engine
    _FOUNDATIONS.clear()
    for obj in gc.get_objects():
        if isinstance(obj, Engine):
            obj.dispose()


def make_app(tmp_path, config=None, env=None, name="app.db", engine=None):
    """A FastAPI app with the foundation on a file SQLite database; returns (app, fd)."""
    app = FastAPI()
    full_env = {"FOUNDATION_ADMIN_PASSWORD": ADMIN_PW}
    full_env.update(env or {})
    cfg = {"sqlite_path": str(tmp_path / name)}
    cfg.update(config or {})
    fd = Foundation(app, cfg, env=full_env, engine=engine)
    _FOUNDATIONS.append(fd)

    @app.get("/api/me")
    def me(user=Depends(require_user)):
        return {"u": user.username, "role": user.role}

    @app.get("/page")
    def page(user=Depends(require_user)):
        return {"ok": True}

    @app.get("/editors")
    def editors(user=Depends(require_role("editor"))):
        return {"ok": True}

    @app.post("/api/things")
    def things(user=Depends(require_user)):
        return {"made": True}

    return app, fd


def client(app, **kw):
    return TestClient(app, base_url=BASE, follow_redirects=False, **kw)


def sign_in(c, username, password, next_=None, headers=None):
    data = {"username": username, "password": password}
    if next_ is not None:
        data["next"] = next_
    return c.post("/login", data=data, headers=headers or HDR)


def admin_client(app):
    """Signed in as admin with the temporary password replaced (must-change cleared)."""
    c = client(app)
    if sign_in(c, "admin", ADMIN_NEW).status_code == 303:  # already settled by an earlier helper call
        return c
    assert sign_in(c, "admin", ADMIN_PW).status_code == 303
    r = c.post("/account/password", data={"current_password": ADMIN_PW, "new_password": "not-the-password-3333"}, headers=HDR)
    assert r.status_code == 303
    return c


def create_user(c, username, role="user", password=USER_PW, admin_pw=ADMIN_NEW):
    r = c.post("/admin/users", data={"username": username, "password": password, "role": role, "admin_password": admin_pw}, headers=HDR)
    assert r.status_code == 303, r.text
    return int(r.headers["location"].rsplit("/", 1)[1])


def settled_user(app, username, password=USER_PW, role="user"):
    """An account that has already replaced its temporary password, via an admin-created user + password change."""
    a = admin_client(app)
    create_user(a, username, role=role, password=password)
    c = client(app)
    assert sign_in(c, username, password).status_code == 303
    new = password + "x"
    assert c.post("/account/password", data={"current_password": password, "new_password": new}, headers=HDR).status_code == 303
    return c, a, new
