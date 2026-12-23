"""Public-page indexing (app/seo.py): the setting public_pages_indexable, robots.txt, sitemap.xml, llms.txt, JSON-LD."""
import json
import re
from pathlib import Path
from xml.etree import ElementTree

import pytest

from app import config, main, platform_settings, seo

PLATFORM, APEX = config.PLATFORM_HOST, config.APEX_HOST
NOINDEX = "noindex, nofollow"
PUBLIC_DIR = Path(__file__).resolve().parent.parent / "frontend" / "public"


@pytest.fixture
def pages(tmp_path, monkeypatch):
    head = "<head>{{ROBOTS_META}}<title>%s</title></head>"
    (tmp_path / "landing.html").write_text(head % "LANDING")
    (tmp_path / "privacy.html").write_text(head % "PRIVACY")
    monkeypatch.setattr(main, "_STATIC_DIR", tmp_path)
    return tmp_path


@pytest.fixture
def indexable(db_session):
    def _set(on):
        assert platform_settings.update(db_session, {"public_pages_indexable": on}, "admin@example.com") == []
        platform_settings.invalidate()
    return _set


def get(make_client, host, path, method="get"):
    return getattr(make_client(), method)(path, headers={"host": host}, follow_redirects=False)


def test_default_is_off():
    assert platform_settings.BY_KEY["public_pages_indexable"].default() is False


def test_off_is_todays_behaviour(make_client, pages):
    for path in ("/", "/privacy"):
        r = get(make_client, APEX, path)
        assert r.headers["x-robots-tag"] == NOINDEX
        assert '<meta name="robots" content="noindex, nofollow">' in r.text and "canonical" not in r.text
    for host in (APEX, PLATFORM):
        r = get(make_client, host, "/robots.txt")
        assert r.text == "User-agent: *\nDisallow: /\n" and r.headers["x-robots-tag"] == NOINDEX
    for path in ("/sitemap.xml", "/llms.txt"):
        r = get(make_client, APEX, path)
        assert r.status_code == 301 and r.headers["location"] == f"https://{PLATFORM}{path}"
        r = make_client().get(path, headers={"host": PLATFORM})  # today: the SPA shell or a 404, never the SEO file
        assert r.headers["x-robots-tag"] == NOINDEX and "<urlset" not in r.text and "## Links" not in r.text


def test_on_landing_and_privacy_are_indexable_with_canonical(make_client, pages, indexable):
    indexable(True)
    for path in ("/", "/privacy"):
        r = get(make_client, APEX, path)
        assert r.status_code == 200 and "x-robots-tag" not in r.headers and "x-pp-indexable" not in r.headers
        assert '<meta name="robots" content="index, follow">' in r.text
        assert f'<link rel="canonical" href="https://{APEX}{path}">' in r.text
        assert "frame-ancestors" in r.headers["content-security-policy"]  # security headers still applied


def test_on_everything_else_stays_noindex(make_client, pages, indexable):
    indexable(True)
    assert get(make_client, PLATFORM, "/privacy").headers["x-robots-tag"] == NOINDEX
    assert NOINDEX in get(make_client, PLATFORM, "/privacy").text
    for host, path in ((PLATFORM, "/healthz"), (PLATFORM, "/login"), (PLATFORM, "/api/banner"), (PLATFORM, "/admin"),
                       (PLATFORM, "/docs"), (APEX, "/healthz"), (APEX, "/login"), (APEX, "/static/missing.css")):
        assert get(make_client, host, path).headers["x-robots-tag"] == NOINDEX, (host, path)
    assert get(make_client, PLATFORM, "/robots.txt").text == "User-agent: *\nDisallow: /\n"
    for path in ("/sitemap.xml", "/llms.txt"):  # the platform host never serves them
        r = get(make_client, PLATFORM, path)
        assert r.headers["x-robots-tag"] == NOINDEX and "<urlset" not in r.text and "## Links" not in r.text


def test_on_robots_txt(make_client, pages, indexable):
    indexable(True)
    r = get(make_client, APEX, "/robots.txt")
    assert r.status_code == 200 and r.headers["content-type"].startswith("text/plain")
    assert "x-robots-tag" not in r.headers and "max-age" in r.headers["cache-control"]
    groups = {}
    for block in r.text.strip().split("\n\n")[:-1]:
        lines = block.split("\n")
        agents = [x.split(": ")[1] for x in lines if x.startswith("User-agent")]
        groups.update({a: lines for a in agents})
    for bot in ("Googlebot", "Bingbot", "DuckDuckBot", "Applebot", "OAI-SearchBot", "ChatGPT-User", "Claude-SearchBot",
                "Claude-User", "PerplexityBot", "Perplexity-User", "*"):
        assert {"Allow: /$", "Allow: /privacy", "Allow: /llms.txt", "Allow: /sitemap.xml", "Disallow: /"} <= set(groups[bot]), bot
    for bot in ("GPTBot", "ClaudeBot", "anthropic-ai", "Google-Extended", "CCBot", "Applebot-Extended", "Bytespider",
                "meta-externalagent"):
        assert [x for x in groups[bot] if not x.startswith("User-agent")] == ["Disallow: /"], bot
    assert r.text.rstrip().endswith(f"Sitemap: https://{APEX}/sitemap.xml")


def test_on_sitemap_and_llms(make_client, pages, indexable, monkeypatch):
    indexable(True)
    r = get(make_client, APEX, "/sitemap.xml")
    assert r.status_code == 200 and r.headers["content-type"].startswith("application/xml")
    assert "x-robots-tag" not in r.headers
    ns = {"s": "http://www.sitemaps.org/schemas/sitemap/0.9"}
    locs = [e.text for e in ElementTree.fromstring(r.content).findall("s:url/s:loc", ns)]
    assert locs == [f"https://{APEX}/", f"https://{APEX}/privacy"]
    r = get(make_client, APEX, "/llms.txt")
    assert r.status_code == 200 and r.headers["content-type"].startswith("text/plain")
    assert r.text.startswith(f"# {config.PLATFORM_NAME}\n\n> ") and "## Links" in r.text
    assert f"{config.DEFAULT_MEM_LIMIT_MI} MiB" in r.text and "blog" not in r.text.lower()
    assert "mailto" not in r.text  # no abuse contact set
    monkeypatch.setattr(config, "BLOG_URL", "https://blog.example.com")
    assert "https://blog.example.com/" in get(make_client, APEX, "/llms.txt").text
    assert "https://blog.example.com/" in get(make_client, APEX, "/sitemap.xml").text


def test_llms_lists_abuse_contact(make_client, pages, indexable, db_session):
    platform_settings.update(db_session, {"abuse_contact_email": "abuse@example.com"}, "admin@example.com")
    platform_settings.invalidate()
    indexable(True)
    assert "mailto:abuse@example.com" in get(make_client, APEX, "/llms.txt").text


def test_head_on_seo_files(make_client, pages, indexable):
    indexable(True)
    assert get(make_client, APEX, "/llms.txt", "head").status_code == 200


def test_landing_json_ld_parses_after_templating(make_client, monkeypatch, indexable):
    monkeypatch.setattr(main, "_STATIC_DIR", PUBLIC_DIR)
    for on in (False, True):
        indexable(on)
        html = get(make_client, APEX, "/").text
        assert "{{" not in html
        block = re.search(r'<script type="application/ld\+json">(.*?)</script>', html, re.S).group(1)
        data = json.loads(block)
        assert {d["@type"] for d in data} >= {"Organization", "WebApplication", "FAQPage"}
        assert data[0]["url"] == f"https://{APEX}/" and data[0]["logo"] == f"https://{APEX}/static/icon-512.png"
        assert f'<meta property="og:url" content="https://{APEX}/">' in html
        assert f'<meta property="og:image" content="https://{APEX}/static/icon-512.png">' in html


def test_json_ld_value_cannot_close_the_script():
    out = seo.json_in_script('x"</script><b>&')
    assert "<" not in out and ">" not in out and "&" not in out
    assert json.loads(f'"{out}"') == 'x"</script><b>&'


def test_privacy_on_apex_templated_from_real_file(make_client, monkeypatch, indexable):
    monkeypatch.setattr(main, "_STATIC_DIR", PUBLIC_DIR)
    assert "{{" not in get(make_client, APEX, "/privacy").text
    indexable(True)
    assert 'rel="canonical"' in get(make_client, APEX, "/privacy").text
