"""Browser error reporting in the preview runtime (images/kaisen-runtime/boot.py): injection, report endpoint, token."""
import functools
import http.client
import http.server
import importlib.util
import json
import threading
from pathlib import Path

import pytest

BOOT = Path(__file__).resolve().parent.parent / "images" / "kaisen-runtime" / "boot.py"
TOKEN = "not-the-token-0123456789abcdef"


@pytest.fixture(scope="module")
def boot():
    spec = importlib.util.spec_from_file_location("kaisen_boot_be", BOOT)
    m = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(m)
    return m


def _serve(boot, directory, collector):
    srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), functools.partial(
        boot.StaticHandler, directory=str(directory), collector=collector))
    threading.Thread(target=srv.serve_forever, daemon=True).start()
    return srv


@pytest.fixture
def world(boot, tmp_path):
    (tmp_path / "index.html").write_text("<html><head><title>x</title></head><body>hi</body></html>")
    (tmp_path / "nohead.html").write_text("<html><BODY class='a'>hi</BODY></html>")
    (tmp_path / "neither.html").write_text("just text")
    (tmp_path / "app.js").write_text("console.log(1)")
    col = boot.ErrorCollector(TOKEN)
    srv = _serve(boot, tmp_path, col)
    yield srv.server_address[1], col, tmp_path
    srv.shutdown()


def req(port, method, path, body=None, headers=None):
    c = http.client.HTTPConnection("127.0.0.1", port, timeout=5)
    c.request(method, path, body=body, headers=headers or {})
    r = c.getresponse()
    return r.status, dict(r.getheaders()), r.read()


def post(port, events, ctype="application/json", extra=None):
    body = json.dumps({"events": events}).encode()
    return req(port, "POST", "/__kaisen/report", body, {"Content-Type": ctype, **(extra or {})})


def errors(port, token=TOKEN):
    return req(port, "GET", "/__kaisen/errors", headers={"Authorization": f"Bearer {token}"} if token else {})


def test_inject_before_head_then_body_then_skip(boot):
    tag = boot.REPORT_SCRIPT_TAG
    assert boot.inject_reporter(b"<html><HEAD></Head ></html>") == b"<html><HEAD>" + tag + b"</Head ></html>"
    assert boot.inject_reporter(b"<body class='a'>x") == b"<body class='a'>" + tag + b"x"
    assert boot.inject_reporter(b"plain") == b"plain"


def test_html_served_with_script_and_correct_length(world):
    port, _, _ = world
    status, headers, body = req(port, "GET", "/")
    assert status == 200 and b'<script src="/__kaisen/report.js" defer></script></head>' in body
    assert int(headers["Content-Length"]) == len(body)
    assert b"report.js" in req(port, "GET", "/nohead.html")[2]
    assert b"report.js" not in req(port, "GET", "/neither.html")[2]
    assert b"report.js" not in req(port, "GET", "/app.js")[2]
    assert req(port, "HEAD", "/")[0] == 200


def test_no_injection_when_off(boot, tmp_path):
    (tmp_path / "index.html").write_text("<head></head>")
    srv = _serve(boot, tmp_path, None)
    try:
        port = srv.server_address[1]
        assert b"__kaisen" not in req(port, "GET", "/")[2]
        assert req(port, "GET", "/__kaisen/report.js")[0] == 404
        assert req(port, "GET", "/__kaisen/errors", headers={"Authorization": f"Bearer {TOKEN}"})[0] == 404
    finally:
        srv.shutdown()


def test_report_js_served_from_runtime_not_tenant(world):
    port, _, root = world
    (root / "__kaisen").mkdir()
    (root / "__kaisen" / "report.js").write_text("alert('tenant')")
    status, headers, body = req(port, "GET", "/__kaisen/report.js")
    assert status == 200 and b"alert('tenant')" not in body and b"unhandledrejection" in body
    assert headers["Content-Type"].startswith("application/javascript")
    assert req(port, "GET", "/__kaisen/other.txt")[0] == 404


def test_report_then_errors_drains_buffer(world):
    port, _, _ = world
    assert post(port, [{"type": "error", "message": "boom", "url": "/app.js", "line": 3}])[0] == 204
    status, _, body = errors(port)
    ev = json.loads(body)["events"]
    assert status == 200 and ev[0]["message"] == "boom" and ev[0]["line"] == 3 and ev[0]["count"] == 1
    assert json.loads(errors(port)[2])["events"] == []


def test_errors_needs_exact_token_else_404(world):
    port, _, _ = world
    post(port, [{"type": "error", "message": "x"}])
    assert errors(port, None)[0] == 404
    assert errors(port, "wrong")[0] == 404
    assert errors(port, TOKEN + "x")[0] == 404
    assert req(port, "GET", "/__kaisen/errors", headers={"Authorization": TOKEN})[0] == 404
    assert len(json.loads(errors(port)[2])["events"]) == 1  # the failed attempts did not drain it


def test_token_compare_is_constant_time(boot):
    src = BOOT.read_text()
    assert "hmac.compare_digest" in src
    col = boot.ErrorCollector(TOKEN)
    assert col.token_ok(f"Bearer {TOKEN}") and not col.token_ok("Bearer ") and not col.token_ok(None)


def test_report_validation(world):
    port, _, _ = world
    assert post(port, [], ctype="text/plain")[0] == 415
    assert req(port, "POST", "/__kaisen/report", b"not json", {"Content-Type": "application/json"})[0] == 400
    assert req(port, "POST", "/__kaisen/report", b"[]", {"Content-Type": "application/json"})[0] == 400
    big = json.dumps({"events": [{"message": "a" * 5000}]}).encode()
    assert req(port, "POST", "/__kaisen/report", big, {"Content-Type": "application/json"})[0] == 413
    assert post(port, [{"message": "x"}], extra={"Origin": "http://evil.example"})[0] == 403
    assert json.loads(errors(port)[2])["events"] == []


def test_fields_truncated_and_types_whitelisted(world, boot):
    port, _, _ = world
    post(port, [{"type": "weird", "message": "m" * 3000, "url": "u" * 900, "status": True, "line": 7}, "junk", {"message": "\x1b[31mred\x00"}])
    ev = json.loads(errors(port)[2])["events"]
    assert ev[0]["type"] == "other" and len(ev[0]["message"]) == boot.FIELD_MAX and len(ev[0]["url"]) == boot.SHORT_MAX
    assert "status" not in ev[0] and ev[0]["line"] == 7
    assert "\x1b" not in ev[1]["message"] and "\x00" not in ev[1]["message"]


def test_dedupe_counts_and_ring_bound(boot):
    col = boot.ErrorCollector(TOKEN)
    col.add([{"message": "same"}, {"message": "same"}])
    assert col.drain() == [{"type": "other", "message": "same", "url": "", "page": "", "count": 2}]
    for i in range(boot.RING_MAX + 10):
        col.add([{"message": f"m{i}"}])
    kept = col.drain()
    assert len(kept) == boot.RING_MAX and kept[-1]["message"] == f"m{boot.RING_MAX + 9}"


def test_events_per_report_capped(boot):
    col = boot.ErrorCollector(TOKEN)
    assert col.add([{"message": str(i)} for i in range(100)]) == boot.REPORT_EVENTS_MAX


def test_rate_limit_per_client(boot):
    now = [0.0]
    col = boot.ErrorCollector(TOKEN, clock=lambda: now[0])
    assert all(col.allow("a") for _ in range(boot.RATE_MAX))
    assert not col.allow("a") and col.allow("b")
    now[0] += boot.RATE_WINDOW_S + 1
    assert col.allow("a")


def test_rate_limit_over_http(world, boot):
    port, _, _ = world
    codes = [post(port, [{"message": str(i)}])[0] for i in range(boot.RATE_MAX + 1)]
    assert codes[:-1] == [204] * boot.RATE_MAX and codes[-1] == 429


def test_collector_from_env(boot):
    assert boot.collector_from_env({"KAISEN_BROWSER_ERRORS": "1", "KAISEN_BROWSER_ERRORS_TOKEN": TOKEN}) is not None
    assert boot.collector_from_env({"KAISEN_BROWSER_ERRORS": "1"}) is None
    assert boot.collector_from_env({"KAISEN_BROWSER_ERRORS": "1", "KAISEN_BROWSER_ERRORS_TOKEN": "short"}) is None
    assert boot.collector_from_env({"KAISEN_BROWSER_ERRORS_TOKEN": TOKEN}) is None


def test_sensitive_paths_still_blocked_with_reporting_on(world):
    port, _, root = world
    (root / ".env").write_text("x")
    assert req(port, "GET", "/.env")[0] == 404
    assert req(port, "GET", "/index.html")[1].get("X-Content-Type-Options") == "nosniff"
