"""Holiday snow: setting holiday_snow, window Dec 24..Jan 1 UTC, /api/banner `snow`, {{SNOW}} on the public pages."""
from datetime import datetime, timezone
from pathlib import Path

import pytest

from tests.conftest import register_and_login
from app import config, main, platform_settings

APEX = config.APEX_HOST
TAG = '<script src="/static/snow.js" data-autostart defer></script>'
PUBLIC_DIR = Path(__file__).resolve().parent.parent / "frontend" / "public"


def _at(m, d, y=2026):
    return datetime(y, m, d, 23, 59, 59, tzinfo=timezone.utc)


def _set(db, on):
    assert platform_settings.update(db, {"holiday_snow": on}, "admin@example.com") == []
    platform_settings.invalidate()


class _Clock:
    """Stands in for datetime in platform_settings so the window can be tested at chosen dates."""
    now_value = _at(12, 25)

    @classmethod
    def now(cls, tz=None):
        return cls.now_value


@pytest.fixture
def on_date(monkeypatch):
    monkeypatch.setattr(platform_settings, "datetime", _Clock)

    def _go(m, d, y=2026):
        _Clock.now_value = _at(m, d, y)
    return _go


def test_default_on():
    assert platform_settings.BY_KEY["holiday_snow"].default() is True


@pytest.mark.parametrize("m,d,expected", [(12, 23, False), (12, 24, True), (12, 31, True), (1, 1, True),
                                          (1, 2, False), (6, 15, False)])
def test_window_edges(db_session, m, d, expected):
    assert platform_settings.snow_active(db_session, _at(m, d)) is expected


def test_setting_off_disables(db_session):
    _set(db_session, False)
    assert platform_settings.snow_active(db_session, _at(12, 25)) is False


def test_banner_exposes_snow(make_client, on_date):
    c = make_client()
    on_date(12, 25)
    assert c.get("/api/banner").json()["snow"] is True
    on_date(1, 2, 2027)
    assert c.get("/api/banner").json()["snow"] is False


def test_banner_snow_follows_setting(make_client, db_session, on_date):
    on_date(12, 25)
    _set(db_session, False)
    assert make_client().get("/api/banner").json()["snow"] is False


@pytest.fixture
def real_pages(monkeypatch):
    monkeypatch.setattr(main, "_STATIC_DIR", PUBLIC_DIR)


@pytest.mark.parametrize("path", ["/", "/privacy"])
def test_public_pages_script_only_when_active(make_client, real_pages, on_date, path):
    c = make_client()
    on_date(12, 25)
    html = c.get(path, headers={"host": APEX}, follow_redirects=False).text
    assert TAG in html and "{{" not in html
    on_date(1, 2, 2027)
    assert "snow.js" not in c.get(path, headers={"host": APEX}, follow_redirects=False).text


def test_public_pages_no_script_when_setting_off(make_client, db_session, real_pages, on_date):
    on_date(12, 25)
    _set(db_session, False)
    assert "snow.js" not in make_client().get("/", headers={"host": APEX}, follow_redirects=False).text


def test_banner_put_ignores_snow(make_client, db_session, on_date):
    on_date(1, 2, 2027)
    admin = make_client()
    register_and_login(admin, "admin@example.com")
    body = {"enabled": False, "level": "info", "title": "", "text": "", "snow": True}
    r = admin.put("/admin/banner", json=body)
    assert r.status_code == 200 and r.json()["snow"] is False
    assert platform_settings.get(db_session, "holiday_snow") is True


def test_snow_js_is_static_and_csp_safe():
    js = (PUBLIC_DIR / "snow.js").read_text()
    assert "prefers-reduced-motion" in js and "window.ppSnow" in js and "data-autostart" in js
    assert "eval(" not in js
