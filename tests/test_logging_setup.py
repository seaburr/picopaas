import importlib.util
import logging
import re
from pathlib import Path

from app import logging_setup


def _fmt(formatter_key: str, record: logging.LogRecord) -> str:
    cfg = logging_setup.config_dict("INFO")["formatters"][formatter_key]
    return cfg["()"](fmt=cfg["fmt"]).format(record)


def test_default_line_has_utc_time_location_and_function():
    rec = logging.LogRecord("app.reconciler", logging.WARNING, "/srv/app/reconciler.py", 123, "app %s failed", ("7",), None,
                            func="reconcile_app")
    line = _fmt("default", rec)
    assert re.match(r"^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{3}Z WARNING app\.reconciler \[\w+\] reconciler\.py:123 "
                    r"reconcile_app\(\) app 7 failed$", line), line


def test_access_line_from_uvicorn_args():
    rec = logging.LogRecord("uvicorn.access", logging.INFO, "h11_impl.py", 1, '%s - "%s %s HTTP/%s" %d',
                            ("10.0.0.1:5000", "GET", "/healthz", "1.1", 200), None)
    assert _fmt("access", rec).endswith('INFO    access 10.0.0.1:5000 "GET /healthz HTTP/1.1" 200')


def test_access_line_other_shape_falls_back():
    rec = logging.LogRecord("uvicorn.access", logging.INFO, "x.py", 1, "plain", None, None)
    assert '"plain"' in _fmt("access", rec)


def test_level_from_env(monkeypatch):
    monkeypatch.setenv("LOG_LEVEL", "debug")
    assert logging_setup.config_dict()["root"]["level"] == "DEBUG"


def test_noisy_libraries_stay_at_warning():
    loggers = logging_setup.config_dict("DEBUG")["loggers"]
    assert all(loggers[n]["level"] == "WARNING" for n in ("apscheduler", "httpx", "httpcore"))


def test_access_line_masks_invite_token_and_secret_query_values():
    tok = "A" * 43
    rec = logging.LogRecord("uvicorn.access", logging.INFO, "h11_impl.py", 1, '%s - "%s %s HTTP/%s" %d',
                            ("10.0.0.1:5000", "POST", f"/invites/{tok}/accept", "1.1", 200), None)
    line = _fmt("access", rec)
    assert tok not in line and "/invites/<redacted>/accept" in line
    rec = logging.LogRecord("uvicorn.access", logging.INFO, "h11_impl.py", 1, '%s - "%s %s HTTP/%s" %d',
                            ("10.0.0.1:5000", "GET", "/x?tail=5&api_key=not-the-key&token=not-a-token", "1.1", 200), None)
    line = _fmt("access", rec)
    assert "not-the-key" not in line and "not-a-token" not in line and "tail=5" in line


def test_access_line_masks_kaisen_bundle_token():
    tok = "B" * 43
    rec = logging.LogRecord("uvicorn.access", logging.INFO, "h11_impl.py", 1, '%s - "%s %s HTTP/%s" %d',
                            ("10.0.0.1:5000", "GET", f"/kaisen/bundles/{tok}.tar.gz", "1.1", 200), None)
    line = _fmt("access", rec)
    assert tok not in line and "/kaisen/bundles/<redacted>.tar.gz" in line


# --- one format everywhere: the copies in images/kaisen-runtime/boot.py and images/backup/picopaas-backup.sh ---------------

ROOT = Path(__file__).resolve().parent.parent


def _load_boot():
    spec = importlib.util.spec_from_file_location("kaisen_boot_logging", ROOT / "images" / "kaisen-runtime" / "boot.py")
    m = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(m)
    return m


def test_runtime_boot_formats_are_copies_of_the_platform_formats():
    boot = _load_boot()
    assert boot.FORMAT == logging_setup.FORMAT and boot.ACCESS_FORMAT == logging_setup.ACCESS_FORMAT


def test_runtime_boot_line_has_the_platform_shape_and_leaks_no_token(capsys, monkeypatch):
    boot = _load_boot()
    monkeypatch.setenv("KAISEN_BROWSER_ERRORS_TOKEN", "not-the-errors-token-0123456789")
    monkeypatch.setenv("KAISEN_BUNDLE_URL", "http://platform/kaisen/bundles/not-the-bundle-token-0123456789abcdefgh.tar.gz")
    boot.log("bundle sha=abcdef123456")
    boot.log("failed not-the-errors-token-0123456789 http://platform/kaisen/bundles/not-the-bundle-token-0123456789abcdefgh.tar.gz?token=x")
    out = capsys.readouterr().out.splitlines()
    assert re.match(r"^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{3}Z INFO    kaisen-runtime \[\w+\] test_logging_setup\.py:\d+ "
                    r"test_runtime_boot_line_has_the_platform_shape_and_leaks_no_token\(\) bundle sha=abcdef123456$", out[0]), out[0]
    assert "not-the-errors-token" not in out[1] and "not-the-bundle-token" not in out[1] and "token=x" not in out[1]


def test_runtime_boot_access_line_matches_the_platform_access_line(capsys):
    boot = _load_boot()

    class H(boot.StaticHandler):
        def __init__(self):  # no socket: only what log_request reads
            self.requestline, self.client_address = "GET /a?token=not-a-token HTTP/1.1", ("10.0.0.1", 5000)

    H().log_request(200, 12)
    line = capsys.readouterr().out.strip()
    assert re.match(r'^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{3}Z INFO    access 10\.0\.0\.1 "GET /a\?token=<redacted> HTTP/1\.1" 200$', line), line


def test_imgproc_main_configures_the_platform_format(monkeypatch):
    from app.imgproc import server

    seen = []

    class Srv:
        server_address = ("0.0.0.0", 8080)

        def serve_forever(self):
            seen.append("serving")

    monkeypatch.setattr(server.logging_setup, "configure", lambda *a: seen.append("configured"))
    monkeypatch.setattr(server, "apply_memory_limit", lambda: None)
    monkeypatch.setattr(server.signal, "signal", lambda *a: None)
    monkeypatch.setattr(server, "make_server", lambda: Srv())
    server.main()
    assert seen == ["configured", "serving"]


def test_scrub_is_bounded_on_hostile_query():
    """K176: the query regex is quadratic on long keyword-repeating input with no '='; scrubbing caps the length."""
    import time
    hostile = "/x?" + "tokenkeysecret" * 5000  # ~70 KB, no '='
    t = time.perf_counter()
    out = logging_setup.scrub_request_path(hostile)
    assert time.perf_counter() - t < 0.5
    assert len(out) <= logging_setup.LOG_SCRUB_MAX
    assert logging_setup.scrub_request_path("/a?token=abc&x=1") == "/a?token=<redacted>&x=1"
