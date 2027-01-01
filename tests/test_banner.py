import pytest

from app import config, models
from tests.conftest import register_and_login

@pytest.fixture(autouse=True)
def _no_snow(monkeypatch):
    monkeypatch.setattr(config, "HOLIDAY_SNOW", False)  # the snow flag is date-dependent; tests/test_holiday_snow.py covers it


GOOD = {"enabled": True, "level": "info", "text": "**Maintenance** Back at noon."}


def _admin(make_client, email="admin@example.com"):
    c = make_client()
    register_and_login(c, email)  # first user is the platform admin
    return c


def test_defaults_public_no_auth(client):
    r = client.get("/api/banner")
    assert r.status_code == 200
    assert r.json() == {"enabled": config.BANNER_ENABLED, "level": config.BANNER_LEVEL,
                        "text": config.BANNER_TEXT, "abuse_contact": "", "snow": False}
    assert r.json()["enabled"] is True and r.json()["level"] == "warning"
    assert "don't store personal data" in r.json()["text"]


def test_admin_get_defaults(make_client):
    admin = _admin(make_client)
    assert admin.get("/admin/banner").json()["text"] == config.BANNER_TEXT


def test_put_happy_path_persists_and_audits(make_client, db_session):
    admin = _admin(make_client)
    r = admin.put("/admin/banner", json={**GOOD, "text": "  **Maintenance** Back at noon. \r\n"})
    assert r.status_code == 200 and r.json() == {**GOOD, "abuse_contact": "", "snow": False}
    assert admin.get("/api/banner").json() == {**GOOD, "abuse_contact": "", "snow": False}
    assert admin.get("/admin/banner").json() == {**GOOD, "abuse_contact": "", "snow": False}
    db_session.expire_all()
    assert db_session.get(models.PlatformSetting, "banner_md_1").value == GOOD["text"]
    log = db_session.query(models.AuditLog).filter_by(action="banner.update").all()
    assert len(log) == 1 and "enabled True -> True" in log[0].detail and "level warning -> info" in log[0].detail
    # a second save updates rows in place
    assert admin.put("/admin/banner", json={**GOOD, "enabled": False, "text": ""}).status_code == 200
    assert admin.get("/api/banner").json()["enabled"] is False
    assert db_session.query(models.PlatformSetting).filter(models.PlatformSetting.key.like("banner_%")).count() == 4


def test_public_get_works_anonymous_after_save(make_client):
    admin = _admin(make_client)
    admin.put("/admin/banner", json=GOOD)
    anon = make_client()
    assert anon.get("/api/banner").json() == {**GOOD, "abuse_contact": "", "snow": False}


def test_non_admin_403(make_client):
    _admin(make_client)
    user = make_client()
    register_and_login(user, "user@example.com")
    assert user.put("/admin/banner", json=GOOD).status_code == 403
    assert user.get("/admin/banner").status_code == 403
    assert user.get("/api/banner").json()["text"] == config.BANNER_TEXT  # unchanged


def test_anonymous_401(client):
    assert client.put("/admin/banner", json=GOOD).status_code == 401
    assert client.get("/admin/banner").status_code == 401


def test_validation(make_client, db_session):
    admin = _admin(make_client)
    bad = [
        {**GOOD, "title": "x"},
        {**GOOD, "text": "x" * (config.BANNER_TEXT_MAX + 1)},
        {**GOOD, "level": "error"},
        {**GOOD, "text": "tab\there"},
        {**GOOD, "text": "bell\x07"},
        {**GOOD, "text": "   "},
        {**GOOD, "extra": 1},
        {"enabled": True, "level": "info"},
    ]
    for body in bad:
        assert admin.put("/admin/banner", json=body).status_code == 422, body
    assert db_session.query(models.PlatformSetting).filter(models.PlatformSetting.key.like("banner_%")).count() == 0
    for text in ("é" * 254 + " ☃ " + "y" * (config.BANNER_TEXT_MAX - 257), "short again", "First.\n\n- one\n- two"):
        assert admin.put("/admin/banner", json={**GOOD, "text": text}).json()["text"] == text
        assert admin.get("/api/banner").json()["text"] == text


def test_plain_text_is_stored_verbatim(make_client):
    admin = _admin(make_client)
    body = {**GOOD, "text": "<b>hi</b> & bye"}
    assert admin.put("/admin/banner", json=body).json()["text"] == "<b>hi</b> & bye"


def _rows(db_session):
    return {r.key: r.value for r in db_session.query(models.PlatformSetting).filter(models.PlatformSetting.key.like("banner_%"))}


def test_second_client_sees_put_immediately_despite_cache(make_client):
    admin = _admin(make_client)
    reader = make_client()
    assert reader.get("/api/banner").json()["text"] == config.BANNER_TEXT  # primes the settings cache
    assert admin.put("/admin/banner", json=GOOD).status_code == 200
    assert reader.get("/api/banner").json() == {**GOOD, "abuse_contact": "", "snow": False}  # cache invalidated by the PUT, no TTL wait
    assert reader.get("/api/banner").json() == {**GOOD, "abuse_contact": "", "snow": False}  # and a cache hit returns the same


def test_a_banner_saved_before_markdown_still_shows(make_client, db_session):
    from app import platform_settings
    admin = _admin(make_client)
    db_session.add_all([models.PlatformSetting(key=k, value=v, updated_by="x") for k, v in
                        {"banner_title": "Maintenance", "banner_text": "Back at noon."}.items()])
    db_session.commit()
    platform_settings.invalidate()
    assert admin.get("/api/banner").json()["text"] == "**Maintenance** Back at noon."
    db_session.query(models.PlatformSetting).filter_by(key="banner_title").update({"value": ""})
    db_session.commit()
    platform_settings.invalidate()
    assert admin.get("/api/banner").json()["text"] == "Back at noon."
    assert admin.put("/admin/banner", json={**GOOD, "text": "New"}).status_code == 200  # what's saved now wins
    assert admin.get("/api/banner").json()["text"] == "New"


def test_stored_enabled_zero_and_bad_level(make_client, db_session):
    from app import platform_settings
    admin = _admin(make_client)
    for k, v in {"banner_enabled": "0", "banner_level": "error"}.items():
        db_session.add(models.PlatformSetting(key=k, value=v, updated_by="x"))
    db_session.commit()
    platform_settings.invalidate()
    out = admin.get("/api/banner").json()
    assert out["enabled"] is False and out["level"] == config.BANNER_LEVEL


def test_put_after_partial_rows_updates_missing_and_existing(make_client, db_session):
    admin = _admin(make_client)
    db_session.add(models.PlatformSetting(key="banner_md_1", value="old", updated_by="x"))
    db_session.commit()
    assert admin.put("/admin/banner", json=GOOD).status_code == 200
    db_session.expire_all()
    assert _rows(db_session) == {"banner_enabled": "1", "banner_level": "info",
                                 "banner_md_1": GOOD["text"], "banner_md_2": ""}


def test_invisible_and_separator_characters_rejected(make_client, db_session):
    admin = _admin(make_client)
    for ch in ("‮", "​", " ", " ", "﻿", "\x7f", "\x85", ""):
        assert admin.put("/admin/banner", json={**GOOD, "text": f"a{ch}b"}).status_code == 422, repr(ch)
    assert _rows(db_session) == {}
    assert admin.put("/admin/banner", json={**GOOD, "text": "café — ok"}).status_code == 200


def test_disabled_with_empty_text_allowed_and_audit_unchanged(make_client, db_session):
    admin = _admin(make_client)
    admin.put("/admin/banner", json=GOOD)
    admin.put("/admin/banner", json=GOOD)
    last = db_session.query(models.AuditLog).filter_by(action="banner.update").order_by(models.AuditLog.id.desc()).first()
    assert "text unchanged" in last.detail


def test_api_keys_on_banner_routes(make_client):
    admin = _admin(make_client)
    user = make_client()
    register_and_login(user, "keyuser@example.com")
    hdr = lambda k: {"Authorization": f"Bearer {k}"}  # noqa: E731
    ukey = user.post("/api/keys").json()["key"]
    akey = admin.post("/api/keys").json()["key"]
    other = make_client()
    assert other.put("/admin/banner", json=GOOD, headers=hdr(ukey)).status_code == 403
    assert other.get("/api/banner", headers=hdr(ukey)).status_code == 200
    # a banner write is a platform-policy change: an admin key is refused, the admin's browser session is accepted
    r = other.put("/admin/banner", json=GOOD, headers=hdr(akey))
    assert r.status_code == 403 and "web login" in r.json()["detail"]
    assert admin.put("/admin/banner", json=GOOD).status_code == 200
    assert other.get("/admin/banner", headers=hdr(akey)).status_code == 200  # reads stay available to an admin key


SCRIPTS = ["[x](JavaScript:alert(1))", "javascript: x", "vbscript:x", "data:text/html,hi", "[x](data:text/html,hi)"]
FINE = ["No uptime guarantees; don't store personal data.", "See [the docs](https://example.com/a?b=c#d), www.example.com or example.com.",
        "[Write](mailto:help@example.com) or read [the guide](/guide).", "Runs v1.2 now.", "Data: none. Note: fine.", "metadata:x"]


def test_default_banner_passes_validation(make_client):
    admin = _admin(make_client)
    body = {"enabled": True, "level": "warning", "text": config.BANNER_TEXT, "abuse_contact": "", "snow": False}
    assert admin.put("/admin/banner", json=body).status_code == 200


def test_links_that_run_something_are_refused(make_client):
    admin = _admin(make_client)
    for text in SCRIPTS:
        r = admin.put("/admin/banner", json={**GOOD, "text": text})
        assert r.status_code == 422 and "Links can only go to" in r.text, text
    assert admin.get("/admin/banner").json()["text"] == config.BANNER_TEXT


def test_links_and_normal_sentences_accepted(make_client):
    admin = _admin(make_client)
    for text in FINE:
        assert admin.put("/admin/banner", json={**GOOD, "text": text}).status_code == 200, text
