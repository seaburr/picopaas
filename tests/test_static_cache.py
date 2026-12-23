"""Static caching + gzip (app/static_cache.py). Uses a temporary static dir so no frontend build is needed."""
import pytest

from app import config, main

BIG = "console.log('x');\n" * 200


@pytest.fixture()
def static_client(client, tmp_path, monkeypatch):
    (tmp_path / "assets").mkdir()
    (tmp_path / "assets" / "index-ABC123.js").write_text(BIG)
    (tmp_path / "theme-init.js").write_text(BIG)
    (tmp_path / "index.html").write_text("<html>" + "<p>hi</p>" * 300 + "</html>")
    monkeypatch.setattr(main, "_INDEX_HTML", tmp_path / "index.html")
    monkeypatch.setattr(main, "_STATIC_DIR", tmp_path)
    from starlette.staticfiles import StaticFiles
    from starlette.routing import Mount
    monkeypatch.setattr(main.app.router, "routes", [
        Mount("/static", StaticFiles(directory=tmp_path), name="static"), *main.app.router.routes])
    return client


GZ = {"Accept-Encoding": "gzip"}


def test_hashed_asset_immutable_and_gzip(static_client):
    r = static_client.get("/static/assets/index-ABC123.js", headers=GZ)
    assert r.status_code == 200
    assert r.headers["cache-control"] == f"public, max-age={config.STATIC_ASSET_MAX_AGE_S}, immutable"
    assert r.headers["content-encoding"] == "gzip"
    assert "Accept-Encoding" in r.headers["vary"]
    assert r.headers["x-content-type-options"] == "nosniff"
    assert "content-security-policy" in r.headers
    assert r.text == BIG


def test_asset_not_compressed_without_accept_encoding(static_client):
    r = static_client.get("/static/assets/index-ABC123.js", headers={"Accept-Encoding": "identity"})
    assert "content-encoding" not in r.headers


def test_unhashed_static_short_cache_not_immutable(static_client):
    r = static_client.get("/static/theme-init.js", headers=GZ)
    assert r.headers["cache-control"] == f"public, max-age={config.STATIC_OTHER_MAX_AGE_S}"
    assert "immutable" not in r.headers["cache-control"]


def test_missing_asset_404_not_immutable(static_client):
    r = static_client.get("/static/assets/nope-XYZ.js", headers=GZ)
    assert r.status_code == 404
    assert "immutable" not in r.headers.get("cache-control", "")


def test_conditional_request_gets_304_with_cache_header(static_client):
    first = static_client.get("/static/assets/index-ABC123.js")
    r = static_client.get("/static/assets/index-ABC123.js", headers={"If-None-Match": first.headers["etag"]})
    assert r.status_code == 304
    assert "immutable" in r.headers["cache-control"]


def test_json_api_not_compressed_and_no_store(static_client):
    r = static_client.get("/healthz", headers={**GZ, "Accept": "application/json"})
    assert "content-encoding" not in r.headers
    r = static_client.get("/api/banner", headers={**GZ, "Accept": "application/json"})
    assert r.headers["content-type"].startswith("application/json")
    assert "content-encoding" not in r.headers
    assert r.headers["cache-control"] == "no-store"


def test_index_html_no_cache_vary_merged_and_gzip(static_client):
    r = static_client.get("/some/spa/route", headers={**GZ, "Accept": "text/html", "Sec-Fetch-Mode": "navigate"})
    assert r.status_code == 200
    assert r.headers["cache-control"] == "no-cache"
    assert r.headers["content-encoding"] == "gzip"
    vary = [v.strip() for v in r.headers["vary"].split(",")]
    assert {"Sec-Fetch-Mode", "Accept", "Accept-Encoding"} <= set(vary)
    assert "content-security-policy" in r.headers


def test_brotli_preferred_when_accepted_and_cached(static_client):
    import brotli
    from app import static_cache
    r = static_client.get("/static/assets/index-ABC123.js", headers={"Accept-Encoding": "gzip, br"})
    assert r.headers["content-encoding"] == "br" and r.text == BIG
    assert "Accept-Encoding" in r.headers["vary"] and r.headers["cache-control"].endswith("immutable")
    assert int(r.headers["content-length"]) < len(BIG) // 5
    calls = []
    orig = brotli.compress
    brotli.compress = lambda *a, **k: (calls.append(1), orig(*a, **k))[1]
    try:
        for _ in range(3):
            assert static_client.get("/static/assets/index-ABC123.js", headers={"Accept-Encoding": "br"}).text == BIG
    finally:
        brotli.compress = orig
    assert calls == []  # the compressed body was reused, not recomputed
    assert static_cache.config.STATIC_BROTLI_CACHE_ENTRIES >= 1


def test_brotli_falls_back_to_gzip_and_respects_q0(static_client):
    r = static_client.get("/static/assets/index-ABC123.js", headers={"Accept-Encoding": "gzip"})
    assert r.headers["content-encoding"] == "gzip"
    r = static_client.get("/static/assets/index-ABC123.js", headers={"Accept-Encoding": "br;q=0, gzip"})
    assert r.headers["content-encoding"] == "gzip"


def test_brotli_never_for_json_and_small_bodies_stay_plain(static_client, tmp_path):
    r = static_client.get("/api/banner", headers={"Accept-Encoding": "br", "Accept": "application/json"})
    assert "content-encoding" not in r.headers and r.headers["cache-control"] == "no-store"
    (tmp_path / "tiny.js").write_text("x=1")
    r = static_client.get("/static/tiny.js", headers={"Accept-Encoding": "br"})
    assert "content-encoding" not in r.headers and r.text == "x=1"


def test_brotli_cache_is_bounded(monkeypatch):
    from app import static_cache
    monkeypatch.setattr(config, "STATIC_BROTLI_CACHE_ENTRIES", 2)
    mw = static_cache.BrotliMiddleware(None, 10)
    for i in range(5):
        mw._compress((f"body {i} " * 50).encode())
    assert len(mw._cache) == 2 and mw._cache_bytes == sum(len(v) for v in mw._cache.values())


def test_brotli_cache_key_is_sha256_digest():
    import hashlib
    from app import static_cache
    mw = static_cache.BrotliMiddleware(None, 10)
    body = b"x" * 200
    mw._compress(body)
    assert list(mw._cache) == [hashlib.sha256(body).digest()]
