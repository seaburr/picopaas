"""Search-engine plumbing for the public apex pages (decision 2026-12-23, docs/ARCHITECTURE.md "Abuse & moderation").

Everything here is inert unless the admin setting `public_pages_indexable` is on. Then the apex host (config.APEX_HOST)
publishes robots.txt, sitemap.xml and llms.txt and lets only the landing page and /privacy be indexed; every other path
and the platform host stay noindex. Text is built from config and settings so a self-hosted platform needs no edits.
"""
from datetime import date
from html import escape as html_escape
from pathlib import Path
from typing import Optional
from xml.sax.saxutils import escape as xml_escape

from app import config

NOINDEX_META = '<meta name="robots" content="noindex, nofollow">'
# Paths on the apex that may be indexed or fetched by allowed bots. "/$" is the landing page only (a bare "Allow: /"
# would tie with "Disallow: /" and open the whole host). /static/ lets crawlers render the pages (CSS, theme script);
# those responses still carry X-Robots-Tag: noindex.
INDEXABLE_PAGES = ("/", "/privacy")
SEO_FILES = ("/sitemap.xml", "/llms.txt")
_ALLOW_LINES = ("Allow: /$", "Allow: /privacy", "Allow: /llms.txt", "Allow: /sitemap.xml", "Allow: /static/")

# Tokens checked 2026-12-23. Verified against the vendors' own pages: OAI-SearchBot, GPTBot, ChatGPT-User
# (developers.openai.com/api/docs/bots); ClaudeBot, Claude-User, Claude-SearchBot (Anthropic support article on
# crawlers); PerplexityBot, Perplexity-User (docs.perplexity.ai/guides/bots); Googlebot (Google crawler overview).
# From general knowledge, NOT re-verified that day: Bingbot, DuckDuckBot, Applebot, Applebot-Extended, Google-Extended,
# anthropic-ai (legacy token, not on Anthropic's page; blocking it is harmless), CCBot, Bytespider, meta-externalagent.
# Note ChatGPT-User and Perplexity-User are user-initiated fetches and may ignore robots.txt; listing them is harmless.
SEARCH_BOTS = ("Googlebot", "Bingbot", "DuckDuckBot", "Applebot", "OAI-SearchBot", "ChatGPT-User", "Claude-SearchBot",
               "Claude-User", "PerplexityBot", "Perplexity-User")
TRAINING_BOTS = ("GPTBot", "ClaudeBot", "anthropic-ai", "Google-Extended", "CCBot", "Applebot-Extended", "Bytespider",
                 "meta-externalagent")

BLOCK_ALL_ROBOTS = "User-agent: *\nDisallow: /\n"


def apex_url(path: str = "/") -> str:
    return f"https://{config.APEX_HOST}{path}"


def robots_meta(path: Optional[str]) -> str:
    """The {{ROBOTS_META}} replacement: index+canonical for an indexable apex page, noindex otherwise (path None)."""
    if path is None:
        return NOINDEX_META
    return (f'<meta name="robots" content="index, follow">\n'
            f'<link rel="canonical" href="{html_escape(apex_url(path), quote=True)}">')


def robots_txt() -> str:
    """Apex robots.txt when indexing is on. Search/answer bots and generic crawlers may fetch the public paths, the
    training bots get nothing. Choice for `*`: generic crawlers (Brave, Yandex, Baidu, Qwant, ...) get the same public
    paths as the named search bots, so traditional SEO isn't limited to the list; the rest of the host is Disallow."""
    groups = [
        "\n".join([*(f"User-agent: {b}" for b in SEARCH_BOTS), *_ALLOW_LINES, "Disallow: /"]),
        "\n".join([*(f"User-agent: {b}" for b in TRAINING_BOTS), "Disallow: /"]),
        "\n".join(["User-agent: *", *_ALLOW_LINES, "Disallow: /"]),
    ]
    return "\n\n".join(groups) + f"\n\nSitemap: {apex_url('/sitemap.xml')}\n"


def _lastmod(name: str) -> str:
    f = Path(__file__).resolve().parent.parent / "static" / name
    try:
        from datetime import datetime, timezone
        return datetime.fromtimestamp(f.stat().st_mtime, tz=timezone.utc).date().isoformat()
    except OSError:
        return date.today().isoformat()


def sitemap_xml() -> str:
    """Landing + privacy with lastmod (the built file's mtime). Blog sitemap is listed as a second <url> only
    when BLOG_URL is set (a plain page entry; the blog publishes its own sitemap at BLOG_URL/sitemap.xml)."""
    entries = [(apex_url("/"), _lastmod("landing.html")), (apex_url("/privacy"), _lastmod("privacy.html"))]
    if config.BLOG_URL:
        entries.append((config.BLOG_URL + "/", ""))
    urls = "".join(
        f"<url><loc>{xml_escape(loc)}</loc>" + (f"<lastmod>{lm}</lastmod>" if lm else "") + "</url>" for loc, lm in entries)
    return ('<?xml version="1.0" encoding="UTF-8"?>\n'
            f'<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">{urls}</urlset>\n')


def _mb(b: int) -> int:
    return b // (1024 * 1024)


def json_in_script(value: str) -> str:
    """Escape a string for use inside a JSON string literal that sits in a <script>: quotes, backslashes, control
    characters, and < > & so a value can never close the script tag."""
    import json
    return json.dumps(value)[1:-1].replace("<", "\\u003c").replace(">", "\\u003e").replace("&", "\\u0026")


def llms_txt(abuse_email: str) -> str:
    """llmstxt.org markdown: title, one-paragraph summary, link list. Public facts only; caps come from config."""
    name = config.PLATFORM_NAME
    summary = (
        f"{name} is a simple platform for running your apps. You bring one container image per app, or have Kaisen, an AI "
        f"app builder in preview, build one, and get an HTTPS address, environment variables and secrets, an optional MySQL database and an optional file-storage (Spaces) "
        f"bucket, plus scheduled backups. By default an app gets {config.DEFAULT_MEM_LIMIT_MI} MiB of memory and an "
        f"image of up to {_mb(config.MAX_IMAGE_SIZE_BYTES)} MB, with {_mb(config.DB_QUOTA_BYTES)} MB of database and "
        f"{_mb(config.STORAGE_QUOTA_BYTES)} MB of storage. "
        "Sign-ups are approval-only."
    )
    links = [f"- [{name} home]({apex_url('/')}): what the platform is and how to get started",
             f"- [Privacy, terms of use and acceptable use]({apex_url('/privacy')}): data handling and rules"]
    if config.BLOG_URL:
        links.append(f"- [Blog]({config.BLOG_URL}/): release notes and write-ups")
    if abuse_email:
        links.append(f"- [Report abuse](mailto:{abuse_email}): abuse and security reports "
                     f"([security.txt](https://{config.PLATFORM_HOST}/.well-known/security.txt))")
    return f"# {name}\n\n> {summary}\n\n## Links\n\n" + "\n".join(links) + "\n"
