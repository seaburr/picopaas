"""/.well-known/security.txt (RFC 9116) and the abuse contact setting: plain text, not the SPA, empty = 404."""
from datetime import datetime, timedelta, timezone

from app import config, main, platform_settings

ADDR = "abuse@example.test"
NAV = {"Sec-Fetch-Mode": "navigate", "Accept": "text/html"}


def _set(db, value):
    assert platform_settings.update(db, {"abuse_contact_email": value}, "t@example.test") == []


def test_empty_by_default_is_404(client):
    for headers in ({}, NAV):
        assert client.get("/.well-known/security.txt", headers=headers).status_code == 404
    assert client.get("/api/banner").json()["abuse_contact"] == ""


def test_security_txt_follows_the_setting(client, db_session):
    _set(db_session, ADDR)
    for headers in ({}, NAV):
        r = client.get("/.well-known/security.txt", headers=headers)
        assert r.status_code == 200
        assert r.headers["content-type"].startswith("text/plain")
        assert f"Contact: mailto:{ADDR}" in r.text
        assert f"Canonical: https://{config.PLATFORM_HOST}/.well-known/security.txt" in r.text
        assert "Preferred-Languages: en" in r.text
    assert client.get("/api/banner").json()["abuse_contact"] == ADDR
    _set(db_session, "other@example.test")
    assert "Contact: mailto:other@example.test" in client.get("/.well-known/security.txt").text
    _set(db_session, "")
    assert client.get("/.well-known/security.txt").status_code == 404


def test_setting_rejects_a_bad_address(db_session):
    for bad in ("nope", "a@b", "a b@example.test", 5, "x@example.test\nBcc: y", "x@example.test\n", "a?bcc=z@example.test", "a&b@example.test"):
        assert platform_settings.update(db_session, {"abuse_contact_email": bad}, None)


def test_static_pages_fill_in_the_address(client, db_session, tmp_path, monkeypatch):
    (tmp_path / "privacy.html").write_text("<p>{{ABUSE_LINK}}</p>")
    monkeypatch.setattr(main, "_STATIC_DIR", tmp_path)
    h = {"host": config.PLATFORM_HOST}
    assert "the platform operator" in client.get("/privacy", headers=h).text
    _set(db_session, ADDR)
    assert f'<a href="mailto:{ADDR}">{ADDR}</a>' in client.get("/privacy", headers=h).text


def test_security_txt_expiry_not_within_30_days():
    exp = datetime.strptime(main.SECURITY_TXT_EXPIRES, "%Y-%m-%dT%H:%M:%S.%fZ").replace(tzinfo=timezone.utc)
    assert exp - datetime.now(timezone.utc) > timedelta(days=30), "renew SECURITY_TXT_EXPIRES in app/main.py"
