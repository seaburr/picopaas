"""Run cli/picopaas.py and the Go binary with the same arguments against the same scripted server, and compare what the
server received, stdout, stderr, the exit code and the files left behind.

    cli-go/parity/run.sh [words that case names must contain]
    cli-go/parity/run.sh --write     also save Python's side in testdata/transcripts.json, which the Go unit tests replay

Where the two differ on purpose, the case says how (`go_err`, `go_code` ...), so this file is also the list of differences.
"""
import json
import os
import pty
import re
import signal
import socket
import ssl
import struct
import subprocess
import sys
import tempfile
import threading
import time
import zlib
from concurrent.futures import ThreadPoolExecutor
from datetime import datetime, timedelta, timezone
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
PYTHON = [str(ROOT / ".venv/bin/python"), str(ROOT / "cli/picopaas.py")]
GO = [str(ROOT / "cli-go/.build/picopaas")]
TRANSCRIPTS = ROOT / "cli-go/testdata/transcripts.json"  # one case per line
TOKEN = "not-the-token"
TRACEBACK = "Traceback .most recent call last"  # a pattern
CASES = []


AGO = re.compile(rb"@(-?\d+)s(\w*)@")


def ago(style="", **kw):
    """A placeholder for a time that long before the answer is sent. Style "Z" ends in Z, "naive" has no offset."""
    return f"@{int(timedelta(**kw).total_seconds())}s{style}@"


def stamp(seconds, style):
    t = (datetime.now(timezone.utc) - timedelta(seconds=seconds)).isoformat(timespec="microseconds")
    return {"": t, "Z": t.replace("+00:00", "Z"), "naive": t[:19]}[style]


class Reply:
    """An answer: `how` is what goes wrong with it, if anything."""

    def __init__(self, status=200, body=b"", headers=(), how="", reason=None):
        self.status, self.headers, self.how, self.reason = status, dict(headers), how, reason
        self.body = body if isinstance(body, bytes) else json.dumps(body).encode()


def case(name, argv, routes=None, **kw):
    """routes: "METHOD /path" -> a Reply, a JSON value (200), or a list of them for successive requests.
    Options: env, stdin, tty ("in" or "both"), files, interrupt_after (requests), tls, slow (seconds it may take), and what the Go
    binary does differently: go_err (text or a compiled pattern), go_out, go_code, go_files, py_err (a pattern that Python's stderr must match)."""
    CASES.append({"name": name, "argv": argv, "routes": routes or {}, **kw})


class Server:
    def __init__(self, routes, tls=None):
        self.routes = {k: list(v) if isinstance(v, list) and v and isinstance(v[0], Reply) else [v] for k, v in routes.items()}
        self.requests, self.times = [], []
        outer = self

        class Handler(BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"

            def log_message(self, *a):
                pass

            def handle_one_request(self):
                try:
                    super().handle_one_request()
                except (ConnectionError, ssl.SSLError):
                    self.close_connection = True

            def answer(self):
                size = int(self.headers.get("Content-Length") or 0)
                body = self.rfile.read(size)
                outer.times.append(time.monotonic())
                outer.requests.append({"method": self.command, "path": self.path, "body": body.decode("latin-1"),
                                       "headers": sorted((k.lower(), v.replace(str(outer.port), "PORT")) for k, v in self.headers.items())})
                path = re.sub(r"^http://[^/]+", "", self.path)
                left = outer.routes.get(f"{self.command} {path}") or outer.routes.get(f"{self.command} {path.split('?')[0]}")
                r = Reply(404, {"detail": "nope"}) if left is None else left.pop(0) if len(left) > 1 else left[0]
                if not isinstance(r, Reply):
                    r = Reply(200, r)
                if r.how == "close":
                    self.close_connection = True
                    return
                if r.how == "reset":
                    self.connection.setsockopt(socket.SOL_SOCKET, socket.SO_LINGER, struct.pack("ii", 1, 0))
                    self.close_connection = True
                    self.connection.close()
                    return
                if r.how == "hang":
                    time.sleep(33)
                    self.close_connection = True
                    return
                if r.how == "garbage":
                    self.wfile.write(b"this is not HTTP\r\n\r\n")
                    self.close_connection = True
                    return
                body = AGO.sub(lambda m: stamp(int(m[1]), m[2].decode()).encode(), r.body.replace(b"{blob}", f"http://127.0.0.1:{outer.port}/blob".encode()))
                self.send_response(r.status, r.reason)
                for k, v in r.headers.items():
                    self.send_header(k, v)
                if r.how == "chunks cut":
                    self.send_header("Transfer-Encoding", "chunked")
                    self.end_headers()
                    self.wfile.write(b"5\r\nhello\r\n")
                    self.close_connection = True
                    return
                if r.status != 204:
                    self.send_header("Content-Length", str(len(body) + (100 if r.how.startswith("cut") else 0)))
                self.end_headers()
                if r.how == "drip":
                    third = len(body) // 3
                    for piece in (body[:third], body[third:2 * third], body[2 * third:]):
                        time.sleep(11)
                        self.wfile.write(piece)
                        self.wfile.flush()
                    return
                self.wfile.write(body)
                if r.how.startswith("cut"):
                    self.wfile.flush()
                    if r.how == "cut by reset":
                        time.sleep(0.3)
                        self.connection.setsockopt(socket.SOL_SOCKET, socket.SO_LINGER, struct.pack("ii", 1, 0))
                        self.connection.close()
                    self.close_connection = True

            do_GET = do_POST = do_PUT = do_PATCH = do_DELETE = do_CONNECT = answer

        class Quiet(ThreadingHTTPServer):
            daemon_threads = True

            def handle_error(self, request, client_address):
                pass

        self.http = Quiet(("127.0.0.1", 0), Handler)
        self.port = self.http.server_address[1]
        if tls:
            ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
            ctx.load_cert_chain(tls)
            self.http.socket = ctx.wrap_socket(self.http.socket, server_side=True, do_handshake_on_connect=False)
        threading.Thread(target=self.http.serve_forever, args=(0.05,), daemon=True).start()


def run(program, c, work, cert):
    tls = c.get("tls")
    server = Server(c["routes"], cert if tls else None)
    with tempfile.TemporaryDirectory(dir=work) as d:
        for name, content in c.get("files", {}).items():
            path = Path(d, name)
            path.parent.mkdir(exist_ok=True)
            path.write_bytes(content)
        url = f"{'https' if tls else 'http'}://127.0.0.1:{server.port}"
        env = {"PATH": os.environ["PATH"], "HOME": d, "COLUMNS": "80", "PYTHONDONTWRITEBYTECODE": "1", "PICOPAAS_TOKEN": TOKEN, "PICOPAAS_URL": url}
        for k, v in c.get("env", {}).items():
            if v is None:
                env.pop(k)
            else:
                env[k] = v.replace("{url}", url).replace("{port}", str(server.port)).replace("{cert}", cert)
        argv = [a.replace("{port}", str(server.port)) if isinstance(a, str) else a for a in c["argv"]]
        stdin, tty, master, slave, seen = c.get("stdin", b""), c.get("tty"), None, None, b""
        if tty:
            master, slave = pty.openpty()
        proc = subprocess.Popen(program + argv, cwd=d, env=env, stdin=slave if tty else subprocess.PIPE,
                                stdout=slave if tty == "both" else subprocess.PIPE, stderr=subprocess.PIPE)
        if tty:
            os.close(slave)
            os.write(master, stdin)
        if "interrupt_after" in c:
            while len(server.requests) < c["interrupt_after"]:
                time.sleep(0.02)
            time.sleep(0.5)
            proc.send_signal(signal.SIGINT)
        try:
            out, err = proc.communicate(None if tty else stdin, timeout=80)
        except subprocess.TimeoutExpired:
            proc.kill()
            out, err = proc.communicate()
            err += b"\nTIMED OUT"
        if tty == "both":
            while True:  # Linux raises at the end, macOS returns nothing
                try:
                    b = os.read(master, 4096)
                except OSError:
                    break
                if not b:
                    break
                seen += b
            out = seen
        if tty:
            os.close(master)
        files = {}
        for f in sorted(Path(d).rglob("*")):
            if f.is_file():
                files[str(f.relative_to(d))] = f.read_bytes()
    server.http.shutdown()
    server.http.server_close()

    def clean(b):
        return b.decode("utf-8", "backslashreplace").replace(str(server.port), "PORT")
    return {"code": proc.returncode, "out": clean(out), "err": clean(err), "files": files, "requests": server.requests, "times": server.times}


def compare(c, py, go):
    bad = []

    def check(what, want, got):
        if want != got:
            bad.append(f"{what}:\n    python {want!r}\n    go     {got!r}")
    check("requests", len(py["requests"]), len(go["requests"]))
    for i, (p, g) in enumerate(zip(py["requests"], go["requests"])):
        for key in ("method", "path", "body"):
            check(f"request {i + 1} {key}", p[key], g[key])
        ph, gh = dict(p["headers"]), dict(g["headers"])
        if p["method"] == "CONNECT":
            check("CONNECT headers", ph, gh)
            continue
        if ph.pop("user-agent", "")[:13] != "python-httpx/" or gh.pop("user-agent", "")[:13] != "picopaas-cli/":
            bad.append(f"request {i + 1}: unexpected User-Agent")
        if "gzip, deflate" not in ph.pop("accept-encoding", "") or gh.pop("accept-encoding", "") != "gzip, deflate":
            bad.append(f"request {i + 1}: unexpected Accept-Encoding")
        check(f"request {i + 1} headers", ph, gh)
        if "/blob" in p["path"] and TOKEN in str(p) + str(g):
            bad.append("the API key went to the storage service")
    for a, b, x, y in zip(py["times"], py["times"][1:], go["times"], go["times"][1:]):
        if abs((b - a) - (y - x)) > 1.2:
            bad.append(f"pause between requests: python {b - a:.1f}s, go {y - x:.1f}s")
    if "py_err" in c:
        if not re.search(c["py_err"], py["err"]):
            bad.append(f"Python's stderr isn't {c['py_err']!r} but {py['err']!r}")
    check("exit code", c.get("go_code", py["code"]), go["code"])
    check("stdout", c.get("go_out", py["out"]), go["out"])
    want = c.get("go_err", py["err"])
    if not (isinstance(want, re.Pattern) and want.fullmatch(go["err"])):
        check("stderr", want, go["err"])
    check("files", c.get("go_files", py["files"]), go["files"])
    if TOKEN in go["out"] + go["err"]:
        bad.append("the Go output has the API key")
    if re.search(TRACEBACK, py["err"]) and "py_err" not in c:
        bad.append("Python crashed: " + py["err"].strip().splitlines()[-1])
    return bad


def record(c, py):
    """What a Go unit test needs to replay the case, or None if it can't: too slow, a terminal, or text that differs per system."""
    odd = {"slow", "tls", "tty", "interrupt_after", "go_files"} & set(c) or isinstance(c.get("go_err"), re.Pattern) or any(isinstance(a, bytes) for a in c["argv"]) or "go_code" in c
    if odd or "_PROXY" in c["name"].upper() or "[Errno" in py["err"] or len(py["out"]) > 9999 or ".invalid" in c.get("go_err", ""):
        return None

    def text(b):
        return b.decode("latin-1")

    def reply(r):
        r = r if isinstance(r, Reply) else Reply(200, r)
        return {"status": r.status, "reason": r.reason or "", "headers": r.headers, "body": text(r.body), "how": r.how}
    requests = [{**r, "headers": {k: v for k, v in r["headers"] if k not in ("user-agent", "accept-encoding")}} for r in py["requests"]]
    return {"name": c["name"], "argv": c["argv"], "env": c.get("env", {}), "stdin": text(c.get("stdin", b"")),
            "files": {k: text(v) for k, v in c.get("files", {}).items()},
            "routes": {k: [reply(r) for r in (v if isinstance(v, list) and v and isinstance(v[0], Reply) else [v])] for k, v in c["routes"].items()},
            "want": {"code": py["code"], "out": py["out"], "err": c.get("go_err", py["err"]), "files": {k: text(v) for k, v in py["files"].items()}, "requests": requests}}


def main():
    signal.signal(signal.SIGINT, signal.default_int_handler)  # started with &, we'd inherit "ignore Ctrl-C" and pass it on
    import cases  # noqa: F401  (fills CASES)
    write = "--write" in sys.argv
    words = [w for w in sys.argv[1:] if w != "--write"]
    chosen = [c for c in CASES if all(w in c["name"] for w in words)]
    with tempfile.TemporaryDirectory() as work:
        cert = f"{work}/cert.pem"
        subprocess.run(["openssl", "req", "-x509", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:prime256v1", "-nodes", "-days", "2", "-subj", "/CN=parity",
                        "-addext", "subjectAltName=IP:127.0.0.1", "-keyout", cert, "-out", f"{work}/c"], check=True, capture_output=True)
        with open(cert, "a") as f:
            f.write(Path(work, "c").read_text())

        def pair(c):
            try:
                with ThreadPoolExecutor(2) as two:
                    py, go = two.submit(run, PYTHON, c, work, cert), two.submit(run, GO, c, work, cert)
                    return c, compare(c, py.result(), go.result()), record(c, py.result())
            except Exception as exc:  # a mistake in the case itself
                return c, [f"{type(exc).__name__}: {exc}"], None
        start = time.monotonic()
        with ThreadPoolExecutor(2) as busy, ThreadPoolExecutor(12) as waiting:  # the slow ones mostly wait
            jobs = [(waiting if c.get("slow") else busy).submit(pair, c) for c in chosen]
            results = [j.result() for j in jobs]
    failed = [(c, bad) for c, bad, _ in results if bad]
    for c, bad in failed:
        print(f"FAIL {c['name']}: picopaas {' '.join(map(str, c['argv']))}")
        for b in bad:
            print("  " + b)
    differs = sum(any(k.startswith("go_") for k in c) for c in chosen)
    print(f"{len(chosen) - len(failed)} of {len(chosen)} cases passed in {time.monotonic() - start:.0f}s; {differs} have a listed difference")
    saved = "".join(line for *_, t in results if t and len(line := json.dumps(t) + "\n") < 50_000)
    if write and not words:
        TRANSCRIPTS.write_text(saved)
    elif not words and not failed and saved != TRANSCRIPTS.read_text():
        print("testdata/transcripts.json is out of date: run cli-go/parity/run.sh --write")
        return 1
    return 1 if failed or not chosen else 0


def gzipped(data, wbits=31):
    """The same bytes on every system: nothing is really compressed, and gzip's header names no operating system."""
    z = zlib.compressobj(0, wbits=wbits)
    out = z.compress(data) + z.flush()
    return out[:9] + b"\xff" + out[10:] if wbits == 31 else out


if __name__ == "__main__":
    sys.modules["parity"] = sys.modules["__main__"]
    sys.exit(main())
