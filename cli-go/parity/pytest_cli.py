"""Run Python's own CLI tests against the Go binary: cli-go/parity/pytest.sh

A pytest plugin that replaces cli.picopaas.main. The tests hand main() an httpx.MockTransport; here a small server passes
each request of the Go binary on to that transport, with the address the test expects, so the tests stay unchanged.
"""
import os
import subprocess
import sys
import tempfile
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

import httpx
import pytest

from cli import picopaas

BINARY = Path(__file__).resolve().parents[1] / ".build/picopaas"
PATCHES = {  # these patch Python code or raise its exceptions; the named cases of parity.py cover the same
    "test_cli_errors": "connection refused, connection timeout, setup no token",
    "test_restore_interactive_confirm": "backup restore typed",
    "test_restore_interactive_mismatch_sends_nothing": "backup restore typed wrong",
    "test_watch_already_terminal_and_ctrl_c": "kaisen watch Ctrl-C",
}


def main(argv=None, transport=None):
    """https://host/path is served as http://127.0.0.1:PORT/https/host/path."""

    class Handler(BaseHTTPRequestHandler):
        protocol_version = "HTTP/1.1"

        def log_message(self, *a):
            pass

        def answer(self):
            scheme, host, path = self.path[1:].split("/", 2)
            headers = [(k, v) for k, v in self.headers.items() if k.lower() != "host"]
            body = self.rfile.read(int(self.headers.get("Content-Length") or 0))
            request = httpx.Request(self.command, f"{scheme}://{host}/{path}", headers=headers, content=body)
            try:
                r = transport.handle_request(request)
                content = r.read()
            except httpx.TimeoutException:
                time.sleep(31)
                self.close_connection = True
                return
            except httpx.HTTPError:  # the test simulates a broken connection
                self.close_connection = True
                return
            content = content.replace(b'"https://', b'"' + local.encode() + b"/https/")
            self.send_response(r.status_code, r.reason_phrase)
            for k, v in r.headers.items():
                if k not in ("content-length", "transfer-encoding"):
                    self.send_header(k, v)
            if r.status_code != 204:
                self.send_header("Content-Length", str(len(content)))
            self.end_headers()
            self.wfile.write(content)

        do_GET = do_POST = do_PUT = do_PATCH = do_DELETE = answer

    server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
    local = f"http://127.0.0.1:{server.server_address[1]}"
    threading.Thread(target=server.serve_forever, args=(0.02,), daemon=True).start()
    env = dict(os.environ)
    if transport is not None:
        env["PICOPAAS_URL"] = local + "/" + picopaas._base_url().replace("://", "/", 1)
    try:
        with tempfile.TemporaryFile() as stdin:
            if not hasattr(sys.stdin, "buffer"):  # a StringIO of the test
                stdin.write(sys.stdin.read().encode())
                stdin.seek(0)
            p = subprocess.run([str(BINARY), *(sys.argv[1:] if argv is None else argv)], env=env, stdin=stdin, capture_output=True, timeout=60)
    finally:
        server.shutdown()
        server.server_close()

    def text(b):
        return b.decode().replace(local + "/https/", "https://").replace(local + "/http/", "http://")
    sys.stdout.write(text(p.stdout))
    sys.stderr.write(text(p.stderr))
    if p.returncode == 2 and b"usage: " in p.stderr or p.stdout.startswith(b"usage: "):
        raise SystemExit(p.returncode)
    return p.returncode


@pytest.fixture(autouse=True)
def _go_cli(monkeypatch):
    monkeypatch.setattr(picopaas, "main", main)


def pytest_collection_modifyitems(config, items):
    """Keep the tests that run the command line, directly or through a function of their module."""
    def runs_it(f):
        names = set(getattr(getattr(f, "__code__", None), "co_names", ()))
        return {"picopaas", "main"} <= names or "tests.test_cli_commands" in names
    keep = []
    for item in items:
        helpers = {n for n, f in vars(item.module).items() if runs_it(f)}
        if runs_it(item.function) or helpers & set(item.function.__code__.co_names):
            keep.append(item)
            if case := PATCHES.get(item.name):
                item.add_marker(pytest.mark.skip(reason=f"patches Python code or raises its exceptions; see the parity case '{case}'"))
    config.hook.pytest_deselected(items=[i for i in items if i not in keep])
    items[:] = keep
