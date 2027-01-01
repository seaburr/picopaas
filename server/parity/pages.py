"""Compare what both servers send to browsers and search engines: the web app's files, the public pages, the guides, the API's
description, compression and metrics.

    .venv/bin/python server/parity/pages.py http://127.0.0.1:PY http://127.0.0.1:GO PY_DATABASE_URL GO_DATABASE_URL

server/parity/run.sh starts both with PARITY_STATIC, a folder like the built frontend, on empty databases.
"""
import gzip
import http.client
import itertools
import json
import re
import sys
from pathlib import Path
from urllib.parse import urlsplit

import brotli
import sqlalchemy as sa

from app import config
from app.models import User
from app.security import create_access_token

HEADERS = ("content-type", "content-length", "content-encoding", "cache-control", "vary", "x-robots-tag", "strict-transport-security",
           "x-content-type-options", "x-frame-options", "content-security-policy", "retry-after", "allow", "location", "accept-ranges", "content-range",
           "last-modified", "x-pp-indexable")
PLATFORM, APEX, APP = config.PLATFORM_HOST, config.APEX_HOST, "nothing." + config.APP_DOMAIN
BROWSER = {"Accept": "text/html,application/xhtml+xml", "Sec-Fetch-Mode": "navigate"}
PACK = [{}, {"Accept-Encoding": "gzip"}, {"Accept-Encoding": "gzip, deflate, br"}, {"Accept-Encoding": "br;q=0, gzip"}, {"Accept-Encoding": "br;q=0.5"}, {"Accept-Encoding": "zstd"}]


class Side:
    def __init__(self, name, url, db):
        self.name, self.at, self.db = name, urlsplit(url).netloc, sa.create_engine(db)
        self.who = {None: {}}
        with self.db.begin() as c:
            for i, (who, role, status) in enumerate((("admin", "platform_admin", "active"), ("other", "user", "active"), ("idle", "user", "pending")), 1):
                c.execute(sa.insert(User).values(id=i, email=f"{who}@example.com", password_hash="x", role=role, status=status))
                self.who[who] = {"Cookie": f"{config.SESSION_COOKIE_NAME}={create_access_token(i, 'x')}"}

    def send(self, who, host, method, path, headers, body=None):
        c = http.client.HTTPConnection(self.at, timeout=30)
        c.request(method, path, body=body, headers={"Host": host, "Connection": "close", **self.who[who], **headers})
        r = c.getresponse()
        raw = r.read()
        c.close()
        got = {k.lower(): v.replace("image/x-icon", "image/vnd.microsoft.icon") for k, v in r.getheaders() if k.lower() in HEADERS}  # macOS has its own names
        got["etag"] = r.getheader("etag") is not None
        how = got.get("content-encoding")
        size = len(raw)
        raw = {"br": brotli.decompress, "gzip": gzip.decompress}.get(how, bytes)(raw)
        # Python also compresses pictures and a few bytes, which makes them longer. Go doesn't. And Python says that an answer
        # depends on Accept-Encoding in fewer cases. All else has to be the same.
        vary = [v.strip() for v in got.get("vary", "").split(",")]
        got["vary"] = ", ".join(v for v in vary if v != "Accept-Encoding")
        got.pop("content-length", None)
        worth = method == "GET" and len(raw) >= config.STATIC_GZIP_MIN_BYTES and not got.get("content-type", "").startswith("image/")
        if not worth or r.status != 200:
            got.pop("content-encoding", None)
        if r.status not in (200, 206):  # nobody continues or keeps the page of an error
            for k in ("accept-ranges", "last-modified", "etag"):
                got.pop(k, None)
        if r.status == 206:
            got.pop("cache-control", None)  # Go says the same as for the whole file
        raw = re.sub(rb'"\d{4}-\d\d-\d\dT[\d:.]+"', b'"<time>"', raw)
        got["complete"] = (how is None or "Accept-Encoding" in vary) and (not (how and worth) or size < len(raw))
        return r.status, got, raw


def around(one, other):
    """The part of a text that differs."""
    i = next((i for i, (x, y) in enumerate(zip(one, other)) if x != y), min(len(one), len(other)))
    return b"" if one == other else one[max(i - 60, 0):i + 100]


def requests():
    pages = [(APEX, p) for p in ("/", "/privacy", "/robots.txt", "/sitemap.xml", "/llms.txt", "/login?x=1", "/healthz", "/static/icon-32.png", "/static/nope.png", "//x", "/privacy/")] + \
        [(PLATFORM, p) for p in ("/", "/privacy", "/robots.txt", "/sitemap.xml", "/llms.txt", "/login", "/healthz", "/apps", "/apps/1", "/admin/users", "/.well-known/security.txt",
                                 "/static/assets/app-abc123.js", "/static/assets/nope.js", "/static/index.html", "/static/small.css", "/static/icon-512.png", "/static/snow.js", "/static/site.webmanifest", "/static/favicon.ico", "/static", "/static/")] + \
        [(APP, p) for p in ("/", "/robots.txt", "/static/icon-32.png", "/static/icon-512.png")] + [("old.example.com", "/x?y=%2F&z"), (PLATFORM + ":443", "/healthz"), ("other.example.org", "/privacy")]
    for (host, path), pack, kind in itertools.product(pages, PACK, ({}, BROWSER, {"Accept": "application/json", "Sec-Fetch-Mode": "navigate"})):
        yield None, host, "GET", path, {**pack, **kind}
    for host, path in pages:
        yield None, host, "HEAD", path, BROWSER | PACK[2]
        yield None, host, "HEAD", path, {}
        yield None, host, "POST", path, {}
    for who, key in itertools.product((None, "idle", "other", "admin"), ("/docs-content/start", "/docs-content/user", "/docs-content/api", "/docs-content/cli", "/docs-content/recipes", "/docs-content/admin",
                                                                      "/docs-content/..%2FADMIN_GUIDE.md", "/docs-content/", "/admin/docs/admin-guide", "/openapi.json", "/docs", "/redoc", "/metrics")):
        for kind in ({}, BROWSER | PACK[2]):
            if key != "/metrics" or who != "admin":  # that has times in it
                yield who, PLATFORM, "GET", key, kind
    for value in ("Bearer", "Bearer ", "Bearer x", "not-the-token", "bearer not-the-token"):
        yield None, PLATFORM, "GET", "/metrics", {"Authorization": value}
    for value in ("bytes=0-9", "bytes=5-", "bytes=-4"):
        yield None, PLATFORM, "GET", "/static/assets/app-abc123.js", {"Range": value}


def metrics(text):
    """All but the durations and times."""
    text = re.sub(r'(_bucket\{le="(?!\+Inf).*\}|_sum\{.*\}|_created\{.*\}) .*', r"\1", text)
    return sorted(text.splitlines())


def main():
    py, go = Side("python", sys.argv[1], sys.argv[3]), Side("go", sys.argv[2], sys.argv[4])
    total = bad = 0

    def compare(who, host, method, path, headers, body=None):
        nonlocal total, bad
        a, b = (s.send(who, host, method, path, headers, body) for s in (py, go))
        total += 1
        if a != b:
            bad += 1
            print(f"DIFF {who} {method} {host}{path} {headers}")
            for x, y in ((a[0], b[0]), (sorted(a[1].items() - b[1].items()), sorted(b[1].items() - a[1].items())), (around(a[2], b[2]), around(b[2], a[2]))):
                if x != y:
                    print(f"     python {x!r}\n     go     {y!r}")
        return a[0]

    for settings in ({"public_pages_indexable": False, "holiday_snow": False}, {"public_pages_indexable": True, "abuse_contact_email": "abuse+x@example.com"}):
        if compare("admin", PLATFORM, "PUT", "/admin/settings", {"Content-Type": "application/json", "Origin": f"http://{PLATFORM}"}, json.dumps({"settings": settings})) != 200:
            sys.exit("the settings weren't saved")
        for q in requests():
            compare(*q)
    with open(Path(__file__).parents[1] / "testdata" / "routes.json", encoding="utf-8") as f:
        paths = sorted({re.sub(r"\{\w+\}", "1", r["path"]) for r in json.load(f)} - {"/{full_path:path}"})
    for path in [*paths, "/", "/static/icon-32.png", "/nope"]:  # which method the answer names
        for m in ("PROPFIND", "OPTIONS"):
            compare(None, PLATFORM, m, path, {})
    a, b = (s.send(None, PLATFORM, "GET", "/metrics", {"Authorization": "Bearer not-the-token-of-prometheus"}) for s in (py, go))
    total += 1
    x, y = metrics(a[2].decode()), metrics(b[2].decode())
    if a[:2] != b[:2] and {k: v for k, v in a[1].items() if k != "content-length"} != {k: v for k, v in b[1].items() if k != "content-length"} or x != y:
        bad += 1
        print("DIFF metrics", a[:2], b[:2])
        print("\n".join([f"     python {n}" for n in x if n not in y][:20] + [f"     go     {n}" for n in y if n not in x][:20]))
    print(f"pages: {total - bad} of {total} match")
    return 1 if bad else 0


if __name__ == "__main__":
    sys.exit(main())
