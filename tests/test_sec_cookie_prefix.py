"""K181: the session cookie is `__Host-` prefixed outside dev, so a tenant app on a sibling subdomain cannot toss a
parent-domain cookie of the same name at the platform (cookie tossing / forced login as another account)."""
import os
import subprocess
import sys

from app.routers import auth as auth_router


def _name_in_env(env_name: str) -> str:
    env = {**os.environ, "ENVIRONMENT": env_name, "SECRET_KEY": "not-the-secret-" * 4, "FERNET_KEY": "x" * 44}
    out = subprocess.run(
        [sys.executable, "-I", "-c", "import sys; sys.path.insert(0, '.'); from app import config; print(config.SESSION_COOKIE_NAME)"],
        capture_output=True, text=True, env=env, cwd=os.getcwd(),
    )
    return out.stdout.strip()


def test_cookie_name_is_host_prefixed_outside_dev():
    assert _name_in_env("production").startswith("__Host-")
    assert _name_in_env("dev") == "session"


def test_logout_delete_carries_the_attributes_a_host_cookie_needs(client, monkeypatch):
    monkeypatch.setattr(auth_router, "SESSION_COOKIE_SECURE", True)
    resp = client.post("/auth/logout")
    header = resp.headers["set-cookie"].lower()
    assert "secure" in header and "path=/" in header and "domain" not in header


def test_two_session_cookies_the_last_one_wins(make_client):
    """Grounds K181: with a victim cookie and a tossed attacker cookie of the same name, the app authenticates the
    LAST one (Starlette's cookie parser keeps the last duplicate), and browsers list the older cookie first. This is why
    the cookie name must be one a sibling subdomain cannot set."""
    from tests.conftest import register_and_login
    victim, attacker = make_client(), make_client()
    register_and_login(victim, "victim-1203@example.com")
    register_and_login(attacker, "attacker-1203@example.com")
    v, a = victim.cookies.get("session"), attacker.cookies.get("session")
    fresh = make_client()
    fresh.cookies.clear()
    me = fresh.get("/auth/me", headers={"cookie": f"session={v}; session={a}"})
    assert me.status_code == 200 and me.json()["email"] == "attacker-1203@example.com"
