"""Kaisen runtime boot script (stdlib only).

Env: KAISEN_BUNDLE_URL, KAISEN_BUNDLE_SHA256. Downloads the bundle, verifies it, safely extracts it to
/home/app/src, reads kaisen.json, installs dependencies and starts the app on $PORT (8080).
Every phase logs a line in the platform log format (logger kaisen-runtime, see LOG below); any failure exits non-zero.

Optional kaisen.json "test": a shell command run after the install and before the app starts (all runtimes; a static site can use `node --test`, which finds *.test.js files; a bare directory argument fails on Node 22+).
Its output (capped) is framed by marker lines the platform parses from the log:
    KAISEN_TESTS_BEGIN
    ...output tail...
    KAISEN_TESTS_RESULT <pass|fail|timeout> exit=<N> sha=<first 12 of KAISEN_BUNDLE_SHA256>
The app starts whatever the result, so the preview stays reachable. Old manifests without "test" behave as before.
"""
import functools
import hashlib
import hmac
import http.server
import io
import json
import logging
import os
import re
import shutil
import subprocess
import sys
import tarfile
import threading
import time
import urllib.parse
import urllib.request

HOME = os.environ.get("HOME", "/home/app")
SRC = os.path.join(HOME, "src")
RUNTIMES = ("static", "python", "node")
MAX_BUNDLE_BYTES = 20 * 1024 * 1024
MAX_EXTRACT_BYTES = 50 * 1024 * 1024
# Defaults only: the platform sets both from app/config.py through the app's env.
DEFAULT_TEST_TIMEOUT = 120
DEFAULT_TEST_BYTES = 4096
TEST_MAX_LINES = 40
TEST_COMMAND_MAX = 300
TESTS_BEGIN = "KAISEN_TESTS_BEGIN"
TESTS_RESULT = "KAISEN_TESTS_RESULT"
# Never handed to the generated tests: platform credentials and the bundle capability.
TEST_ENV_DROP_PREFIXES = ("KAISEN_", "DB_", "S3_")
TEST_ENV_DROP_NAMES = ("DATABASE_URL",)


class BootError(Exception):
    pass


# Log format: a copy of the platform standard (docs/OPERATIONS.md "Log format"; canonical app/logging_setup.py FORMAT and
# ACCESS_FORMAT, kept identical by tests/test_logging_setup.py). This file ships alone in the runtime image, so it cannot
# import app.*. Boot lines go to stdout (ordering with the KAISEN_TESTS_* marker lines, which stay raw: the platform parses
# them), the static server's access lines too. Never log the bundle URL, the bundle token or the browser-errors token.
FORMAT = "%(asctime)s %(levelname)-7s %(name)s [%(threadName)s] %(filename)s:%(lineno)d %(funcName)s() %(message)s"
ACCESS_FORMAT = '%(asctime)s %(levelname)-7s access %(client_addr)s "%(request_line)s" %(status_code)s'
_QUERY_SECRETS = re.compile(r"(?i)([?&][^=&\s]*(?:token|key|secret|password|code|sig)[^=&\s]*=)[^&\s]*")  # as scrub_request_path
LOG_SCRUB_MAX = 4096  # K176: the query regex is quadratic on hostile input; scrub (and log) at most this many chars


class UTCFormatter(logging.Formatter):
    converter = time.gmtime
    default_time_format = "%Y-%m-%dT%H:%M:%S"
    default_msec_format = "%s.%03dZ"


class _StdoutHandler(logging.StreamHandler):
    """Looks sys.stdout up on every record (so a redirect or a test capture is honoured) and flushes each line."""

    def __init__(self):
        super().__init__()

    @property
    def stream(self):
        return sys.stdout

    @stream.setter
    def stream(self, value):  # StreamHandler.__init__ assigns it; the property ignores it
        pass


def _make_logger(name: str, fmt: str) -> logging.Logger:
    lg = logging.getLogger(name)
    lg.setLevel(logging.INFO)
    lg.propagate = False
    if not lg.handlers:
        h = _StdoutHandler()
        h.setFormatter(UTCFormatter(fmt))
        lg.addHandler(h)
    return lg


LOG = _make_logger("kaisen-runtime", FORMAT)
ACCESS_LOG = _make_logger("access", ACCESS_FORMAT)


_BUNDLE_PATH = re.compile(r"(/kaisen/bundles/)[^/\s?]+?(?=\.tar\.gz|[/\s?]|$)")  # as app.logging_setup._PATH_SECRETS


def scrub(msg: str) -> str:
    """Belt and braces for the one place a capability could leak: the bundle path and the browser-errors token."""
    msg = _BUNDLE_PATH.sub(r"\1<redacted>", _QUERY_SECRETS.sub(r"\1<redacted>", str(msg)[:LOG_SCRUB_MAX]))
    for name in ("KAISEN_BROWSER_ERRORS_TOKEN", "KAISEN_BUNDLE_URL"):
        v = os.environ.get(name, "")
        if len(v) >= 8:
            msg = msg.replace(v, "<redacted>")
    return msg


def log(msg: str, level: int = logging.INFO) -> None:
    LOG.log(level, "%s", scrub(msg), stacklevel=2)  # stacklevel: file:line function() name the caller of log()


def parse_manifest(text: str | None) -> dict:
    """kaisen.json -> {"runtime", "start", "health"}. Missing file means a static site."""
    if text is None:
        return {"runtime": "static", "start": "", "health": "/", "test": ""}
    try:
        data = json.loads(text)
    except ValueError as e:
        raise BootError(f"kaisen.json is not valid JSON: {e}")
    if not isinstance(data, dict):
        raise BootError("kaisen.json must be a JSON object")
    runtime = data.get("runtime", "static")
    if runtime not in RUNTIMES:
        raise BootError(f"kaisen.json runtime must be one of {', '.join(RUNTIMES)} (got {runtime!r})")
    start = data.get("start", "")
    health = data.get("health", "/")
    if not isinstance(start, str) or not isinstance(health, str):
        raise BootError("kaisen.json 'start' and 'health' must be strings")
    if runtime == "python" and not start.strip():
        raise BootError("kaisen.json runtime 'python' needs a 'start' command")
    if runtime == "node" and not start.strip():
        start = "npm start"
    test = data.get("test", "")
    if test is None:
        test = ""
    if not isinstance(test, str):
        raise BootError("kaisen.json 'test' must be a string (a shell command)")
    if len(test) > TEST_COMMAND_MAX:
        raise BootError(f"kaisen.json 'test' is longer than {TEST_COMMAND_MAX} characters")
    return {"runtime": runtime, "start": start.strip(), "health": health or "/", "test": test.strip()}


def sha256_file(path: str) -> str:
    h = hashlib.sha256()
    with open(path, "rb") as f:
        for chunk in iter(lambda: f.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def verify_sha(path: str, expected: str) -> None:
    got = sha256_file(path)
    if got != expected.strip().lower():
        raise BootError(f"sha256 mismatch: expected {expected[:12]}..., got {got[:12]}...")


def _inside(dest: str, target: str) -> bool:
    dest, target = os.path.realpath(dest), os.path.realpath(target)
    return target == dest or target.startswith(dest + os.sep)


def safe_extract(tar_path: str, dest: str) -> int:
    """Extract regular files and directories only. Rejects absolute paths, '..', links and devices."""
    os.makedirs(dest, exist_ok=True)
    total = count = 0
    with tarfile.open(tar_path, "r:gz") as tar:
        members = tar.getmembers()
        for m in members:
            name = m.name
            if name.startswith("/") or "\\" in name or "\x00" in name or ".." in name.split("/"):
                raise BootError(f"unsafe path in bundle: {name!r}")
            if not (m.isfile() or m.isdir()):
                raise BootError(f"unsupported entry in bundle (links/devices are not allowed): {name!r}")
            if not _inside(dest, os.path.join(dest, name)):
                raise BootError(f"path escapes the target directory: {name!r}")
            total += m.size
            if total > MAX_EXTRACT_BYTES:
                raise BootError("bundle is too large when extracted")
        for m in members:
            target = os.path.join(dest, m.name)
            if m.isdir():
                os.makedirs(target, exist_ok=True)
                continue
            os.makedirs(os.path.dirname(target), exist_ok=True)
            src = tar.extractfile(m)
            with open(target, "wb") as out:
                shutil.copyfileobj(src, out)
            os.chmod(target, 0o644)
            count += 1
    return count


def project_root(dest: str) -> str:
    """Bundles hold one top-level <slug>/ directory; use it as the project root."""
    entries = os.listdir(dest)
    if len(entries) == 1 and os.path.isdir(os.path.join(dest, entries[0])):
        return os.path.join(dest, entries[0])
    return dest


DOWNLOAD_BUDGET_S = 300  # keep retrying this long: rides out a platform restart or node replacement
DOWNLOAD_MAX_DELAY_S = 15


def download(url: str, dest: str, budget_s: float = DOWNLOAD_BUDGET_S, sleep=time.sleep, clock=time.monotonic) -> None:
    # The bundle comes from the platform itself, so a platform deploy or a node replacement makes it briefly
    # unreachable. Retry for a time budget, not a fixed count: a few seconds of retries would exit the container
    # (a "crashed" restart alert) for what is only maintenance. Kaisen apps run without a liveness probe, so the
    # wait never gets the container killed; it just stays not-ready.
    start = clock()
    delay = 2.0
    n = 0
    while True:
        n += 1
        try:
            with urllib.request.urlopen(url, timeout=30) as r, open(dest, "wb") as out:
                size = 0
                while True:
                    chunk = r.read(1 << 20)
                    if not chunk:
                        break
                    size += len(chunk)
                    if size > MAX_BUNDLE_BYTES:
                        raise BootError("bundle is larger than 20 MB")
                    out.write(chunk)
            return
        except BootError:
            raise
        except Exception as e:  # network errors, HTTP errors
            waited = clock() - start
            log(f"download attempt {n} failed after {waited:.0f}s of {budget_s:.0f}s: {type(e).__name__}: {e}", logging.WARNING)
            if waited + delay > budget_s:
                raise BootError(f"could not download the bundle in {budget_s:.0f}s (is KAISEN_BUNDLE_URL reachable from this app?)")
            sleep(delay)
            delay = min(delay * 2, DOWNLOAD_MAX_DELAY_S)


def run(cmd: list[str] | str, cwd: str, env: dict, shell: bool = False, timeout: int = 900) -> None:
    try:
        r = subprocess.run(cmd, cwd=cwd, env=env, shell=shell, timeout=timeout)
    except subprocess.TimeoutExpired:
        raise BootError(f"command timed out after {timeout}s: {cmd}")
    if r.returncode != 0:
        raise BootError(f"command failed with exit code {r.returncode}: {cmd}")


def _int_env(name: str, default: int) -> int:
    try:
        v = int(os.environ.get(name, ""))
        return v if v > 0 else default
    except ValueError:
        return default


def test_env(env: dict) -> dict:
    return {k: v for k, v in env.items()
            if not k.startswith(TEST_ENV_DROP_PREFIXES) and k not in TEST_ENV_DROP_NAMES}


def clip_output(data: bytes, max_bytes: int, max_lines: int = TEST_MAX_LINES) -> str:
    """Last max_lines lines / max_bytes bytes of the output as text. Marker words are defanged so test output can never
    pass for a platform marker."""
    text = data.decode("utf-8", errors="replace").replace("\r", "\n")
    lines = [ln for ln in text.split("\n")]
    while lines and not lines[-1].strip():
        lines.pop()
    text = "\n".join(lines[-max_lines:])
    raw = text.encode()
    if len(raw) > max_bytes:
        text = raw[-max_bytes:].decode("utf-8", errors="ignore")
    return text.replace("KAISEN_TESTS_", "KAISEN_TESTS-")


def run_tests(command: str, cwd: str, env: dict, timeout: int | None = None, max_bytes: int | None = None) -> tuple[str, int]:
    """Run the manifest's test command; print the framed result. Returns (status, exit code); never raises."""
    timeout = timeout or _int_env("KAISEN_TEST_TIMEOUT_SECONDS", DEFAULT_TEST_TIMEOUT)
    max_bytes = max_bytes or _int_env("KAISEN_TEST_OUTPUT_BYTES", DEFAULT_TEST_BYTES)
    sha = os.environ.get("KAISEN_BUNDLE_SHA256", "").strip().lower()[:12]
    print(TESTS_BEGIN, flush=True)
    status, code, out = "fail", -1, b""
    try:
        # own session so a timeout can kill the whole tree; output goes to a pipe we bound, never to the log directly
        p = subprocess.Popen(["sh", "-c", command], cwd=cwd, env=test_env(env), stdin=subprocess.DEVNULL,
                             stdout=subprocess.PIPE, stderr=subprocess.STDOUT, start_new_session=True)
        # bounded reader: drain the pipe in a thread, keep only a rolling tail (clip_output needs just the end), so a
        # noisy test cannot grow this process's memory while the child never blocks on a full pipe
        keep = max_bytes * 4 + 8192
        tail = bytearray()

        def drain() -> None:
            try:
                while True:
                    chunk = os.read(p.stdout.fileno(), 65536)
                    if not chunk:
                        return
                    tail.extend(chunk)
                    if len(tail) > keep * 2:
                        del tail[:len(tail) - keep]
            except OSError:
                return

        reader = threading.Thread(target=drain, daemon=True)
        reader.start()
        try:
            code = p.wait(timeout=timeout)
            try:
                os.killpg(p.pid, 9)  # a test that left a background process must not outlive the run (or hold the pipe)
            except OSError:
                pass
            reader.join(5)
            status = "pass" if code == 0 else "fail"
        except subprocess.TimeoutExpired:
            try:
                os.killpg(p.pid, 9)
            except OSError:
                p.kill()
            try:
                p.wait(timeout=5)
            except Exception:  # noqa: BLE001
                pass
            reader.join(5)
            status, code = "timeout", -1
        out = bytes(tail[-keep:])
    except Exception as e:  # noqa: BLE001 - e.g. cwd vanished; the app must still start
        out = f"could not run the test command: {type(e).__name__}".encode()
    if out:
        print(clip_output(out, max_bytes), flush=True)
    print(f"{TESTS_RESULT} {status} exit={code} sha={sha}", flush=True)
    return status, code


UPLOADS_MANIFEST = ".kaisen-uploads.json"
UPLOAD_TYPES = {".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".webp": "image/webp",
                ".svg": "image/svg+xml"}
CSP_SVG = "default-src 'none'; style-src 'unsafe-inline'; img-src data:; sandbox"
CSP_UPLOAD = "default-src 'none'; sandbox"


def verify_uploads(root: str) -> int:
    """P1b: when the bundle carries a .kaisen-uploads.json manifest, every file under uploads/ must be listed, match its
    sha256 and size, and have an allowed extension (defense in depth against a platform bug). Returns the files checked."""
    mf = os.path.join(root, UPLOADS_MANIFEST)
    if not os.path.isfile(mf):
        return 0
    try:
        with open(mf) as f:
            listed = json.load(f)
        if not isinstance(listed, dict):
            raise ValueError("not an object")
    except ValueError as e:
        raise BootError(f"{UPLOADS_MANIFEST} is not a valid manifest: {e}")
    seen = set()
    base = os.path.join(root, "uploads")
    for dirpath, _dirs, files in os.walk(base):
        for name in files:
            full = os.path.join(dirpath, name)
            rel = os.path.relpath(full, root).replace(os.sep, "/")
            seen.add(rel)
            entry = listed.get(rel)
            if not isinstance(entry, dict):
                raise BootError(f"{rel} is not listed in {UPLOADS_MANIFEST}")
            if os.path.splitext(name)[1] not in UPLOAD_TYPES:
                raise BootError(f"{rel} has a file type that uploads may not have")
            h = hashlib.sha256()
            with open(full, "rb") as f:
                for chunk in iter(lambda: f.read(1 << 20), b""):
                    h.update(chunk)
            if h.hexdigest() != entry.get("sha256") or ("size" in entry and entry["size"] != os.path.getsize(full)):
                raise BootError(f"{rel} does not match {UPLOADS_MANIFEST}")
    missing = [k for k in listed if k not in seen]
    if missing:
        raise BootError(f"{missing[0]} is listed in {UPLOADS_MANIFEST} but missing from the bundle")
    return len(seen)


FOUNDATION_LOCK = ".kaisen-foundation.json"


def verify_foundation(root: str, want: str | None) -> int:
    """F3: the app foundation must be exactly what the platform wrote. `want` is KAISEN_FOUNDATION_SHA256, the sha256 of
    the lock the platform generated from its own copy. Unset + lock present = older platform: warn and go on. Returns files checked."""
    lock = os.path.join(root, FOUNDATION_LOCK)
    if not want:
        if os.path.lexists(lock):
            log(f"warning: {FOUNDATION_LOCK} is present but the platform sent no KAISEN_FOUNDATION_SHA256; foundation not verified")
        return 0
    if not os.path.isfile(lock) or os.path.islink(lock):
        raise BootError(f"{FOUNDATION_LOCK} is missing from the bundle")
    with open(lock, "rb") as f:
        raw = f.read()
    if hashlib.sha256(raw).hexdigest() != want.strip().lower():
        raise BootError(f"{FOUNDATION_LOCK} does not match the platform's hash")
    try:
        listed = json.loads(raw)["files"]
        if not isinstance(listed, dict):
            raise ValueError("files is not an object")
    except (ValueError, KeyError, TypeError) as e:
        raise BootError(f"{FOUNDATION_LOCK} is not a valid lock: {type(e).__name__}")
    for rel, sha in listed.items():
        full = os.path.join(root, *str(rel).split("/"))
        if os.path.islink(full) or not os.path.isfile(full):
            raise BootError(f"{rel} is listed in {FOUNDATION_LOCK} but missing from the bundle")
        h = hashlib.sha256()
        with open(full, "rb") as f:
            for chunk in iter(lambda: f.read(1 << 20), b""):
                h.update(chunk)
        if h.hexdigest() != sha:
            raise BootError(f"{rel} does not match {FOUNDATION_LOCK}")
    for name in os.listdir(root):
        low = name.lower()  # K214: any importable module named foundation (.py/.pyc/.pyw/.pyd, foundation*.so) shadows it
        if low in ("foundation.py", "foundation.pyc", "foundation.pyw", "foundation.pyd") or (
                low.startswith("foundation.") and low.endswith((".so", ".pyd"))):
            raise BootError(f"{name} would shadow the foundation package")
        if name.lower() == "foundation" and name != "foundation":
            raise BootError(f"{name}/ is a case variant of the foundation directory")
    base = os.path.join(root, "foundation")
    if os.path.lexists(base) and (os.path.islink(base) or not os.path.isdir(base)):
        raise BootError("foundation is not a plain directory")
    for dirpath, dirs, files in os.walk(base):
        for name in files + [d for d in dirs if os.path.islink(os.path.join(dirpath, d))]:
            rel = os.path.relpath(os.path.join(dirpath, name), root).replace(os.sep, "/")
            if rel not in listed:
                raise BootError(f"{rel} is not listed in {FOUNDATION_LOCK}")
    return len(listed)


# ---- sensitive-path guard (docs/design/kaisen.md 16.10). Scanners probe /.env, /.git/config, /backup.zip, /wp-config.php ...
# and users drop such files into their repo by accident. These names are never served, whatever the app is.
BLOCK_EXT = {  # keys, certificates stores, databases, dumps, editor/backup leftovers, logs, server-side source
    "pem", "key", "p12", "pfx", "jks", "keystore", "ppk", "gpg", "kdbx", "env", "tfstate", "tfvars",
    "sqlite", "sqlite3", "db", "sql", "dump", "bak", "swp", "swo", "orig", "old", "log",
    "php", "py", "pyc", "rb", "pl", "sh", "cgi", "asp", "aspx", "jsp",
}
BLOCK_ARCHIVE_EXT = {"zip", "tar", "gz", "tgz", "bz2", "xz", "7z", "rar"}  # only blocked when the whole repo is served
BLOCK_PREFIX = ("id_rsa", "id_dsa", "id_ecdsa", "id_ed25519", "wp-config.php", "secrets.", "secret.", "credentials",
                "docker-compose", "service-account")
BLOCK_NAMES = {"kaisen.json", "dockerfile", "thumbs.db", "node_modules", "__pycache__", "composer.json", "composer.lock"}
BLOCK_ROOT_ONLY_PREFIX = ("config.", "settings.", "application.", "appsettings")  # config.json etc. are legit in public/
BLOCK_ROOT_ONLY_EXT = {"json", "yml", "yaml", "toml", "ini", "conf", "cfg", "properties", "xml"}  # config.js / settings.html stay served


def is_sensitive(rel_parts: list[str], public_mode: bool) -> bool:
    """True when a path (already decoded and normalized, relative to the served directory) must answer 404."""
    for i, seg in enumerate(rel_parts):
        n = seg.lower()
        if not n or n == ".":
            continue
        if n.startswith("."):
            if i == 0 and n == ".well-known":
                continue
            return True
        if n.endswith("~") or n in BLOCK_NAMES or n.startswith(BLOCK_PREFIX):
            return True
        ext = n.rsplit(".", 1)[-1] if "." in n else ""
        if ext in BLOCK_EXT:
            return True
        if not public_mode and (ext in BLOCK_ARCHIVE_EXT or (n.startswith(BLOCK_ROOT_ONLY_PREFIX) and ext in BLOCK_ROOT_ONLY_EXT)):
            return True
    return False


# ---- browser error reporting (static runtime only; docs/design/kaisen.md "Browser errors"). Active only when the deploy
# sets KAISEN_BROWSER_ERRORS=1 and a per-deploy KAISEN_BROWSER_ERRORS_TOKEN. Paths under /__kaisen/ are then reserved
# (a tenant file with that path is shadowed); when it is off they are ordinary paths.
REPORT_PREFIX = "/__kaisen/"
REPORT_SCRIPT_TAG = b'<script src="/__kaisen/report.js" defer></script>'
RING_MAX = 50  # events kept
REPORT_BODY_MAX = 4096  # bytes accepted by POST /__kaisen/report
REPORT_EVENTS_MAX = 20  # events read from one report
FIELD_MAX = 1024  # message
SHORT_MAX = 300  # url / source / type
RATE_WINDOW_S = 60
RATE_MAX = 30  # report requests per client per window
RATE_CLIENTS_MAX = 500
HTML_INJECT_MAX = 2 * 1024 * 1024  # bigger pages are served untouched
EVENT_TYPES = ("error", "rejection", "console", "http", "network", "resource", "other")

REPORT_JS = r"""(function(){
'use strict';
var MAX=20,sent=0,seen={},queue=[],timer=null;
function s(v,n){try{v=String(v==null?'':v)}catch(e){v='?'}return v.length>n?v.slice(0,n):v}
function skip(u){return String(u||'').indexOf('/__kaisen/')>-1}
function flush(){timer=null;if(!queue.length)return;var body=JSON.stringify({events:queue.splice(0,MAX)});
try{if(navigator.sendBeacon&&navigator.sendBeacon('/__kaisen/report',new Blob([body],{type:'application/json'})))return}catch(e){}
try{fetch('/__kaisen/report',{method:'POST',headers:{'Content-Type':'application/json'},body:body,keepalive:true}).catch(function(){})}catch(e){}}
function add(t,m,u,x){try{if(sent>=MAX)return;var k=t+'|'+s(m,200)+'|'+s(u,200);if(seen[k])return;seen[k]=1;sent++;
var e={type:t,message:s(m,1024),url:s(u,300),page:s(location.pathname,300)};if(x)for(var i in x)e[i]=x[i];queue.push(e);if(!timer)timer=setTimeout(flush,400)}catch(e){}}
window.addEventListener('error',function(ev){try{var t=ev.target;
if(t&&t!==window&&(t.src||t.href)){if(!skip(t.src||t.href))add('resource',(t.tagName||'resource')+' failed to load',t.src||t.href);return}
add('error',ev.message||'error',ev.filename,{line:ev.lineno|0,col:ev.colno|0})}catch(e){}},true);
window.addEventListener('unhandledrejection',function(ev){try{var r=ev.reason;add('rejection',r&&r.message?r.message:r,'')}catch(e){}});
var ce=console.error;console.error=function(){try{add('console',Array.prototype.slice.call(arguments).map(function(a){return a&&a.message?a.message:a}).join(' '),'')}catch(e){}
return ce.apply(console,arguments)};
if(window.fetch){var of=window.fetch;window.fetch=function(i,o){var u=(i&&i.url)||i,m=(o&&o.method)||(i&&i.method)||'GET';
return of.apply(this,arguments).then(function(r){if(r&&r.status>=400&&!skip(u))add('http',m+' '+r.status,u,{status:r.status});return r},
function(e){if(!skip(u))add('network',m+' failed: '+(e&&e.message),u);throw e})}}
if(window.XMLHttpRequest){var P=XMLHttpRequest.prototype,oo=P.open;P.open=function(m,u){this.__k=[m,u];return oo.apply(this,arguments)};
var os=P.send;P.send=function(){var x=this;x.addEventListener('loadend',function(){try{var k=x.__k||['GET',''];
if((x.status>=400||x.status===0)&&!skip(k[1]))add(x.status?'http':'network',k[0]+' '+(x.status||'failed'),k[1],{status:x.status|0})}catch(e){}});return os.apply(this,arguments)}}
window.addEventListener('pagehide',flush);
})();
"""


def inject_reporter(html: bytes) -> bytes:
    """Put the reporter script tag right before </head>, else just after the opening <body ...>; else unchanged."""
    m = re.search(rb"</head\s*>", html, re.IGNORECASE)
    if m:
        return html[:m.start()] + REPORT_SCRIPT_TAG + html[m.start():]
    m = re.search(rb"<body(?:\s[^>]*)?>", html, re.IGNORECASE)
    if m:
        return html[:m.end()] + REPORT_SCRIPT_TAG + html[m.end():]
    return html


def _clip(v, n: int) -> str:
    v = v if isinstance(v, str) else ("" if v is None else str(v))
    return "".join(c for c in v if c >= " " and c != "\x7f" or c in "\n\t")[:n]


class ErrorCollector:
    """Bounded ring buffer of browser events, per-client rate limit, and the bearer-token check. Thread-safe."""

    def __init__(self, token: str, clock=time.monotonic):
        self._token = token.encode()
        self._clock = clock
        self._lock = threading.Lock()
        self._events: list[dict] = []
        self._hits: dict[str, list[float]] = {}

    def token_ok(self, header: str | None) -> bool:
        if not header or not header.startswith("Bearer "):
            return False
        return hmac.compare_digest(header[7:].strip().encode(), self._token)

    def allow(self, client: str) -> bool:
        now = self._clock()
        with self._lock:
            if client not in self._hits and len(self._hits) >= RATE_CLIENTS_MAX:
                self._hits = {k: v for k, v in self._hits.items() if v and now - v[-1] < RATE_WINDOW_S}
                if len(self._hits) >= RATE_CLIENTS_MAX:
                    return False
            hits = [t for t in self._hits.get(client, []) if now - t < RATE_WINDOW_S]
            if len(hits) >= RATE_MAX:
                self._hits[client] = hits
                return False
            hits.append(now)
            self._hits[client] = hits
            return True

    def add(self, raw_events) -> int:
        """Store the events of one report (a list of dicts); returns how many were kept. Never raises."""
        if not isinstance(raw_events, list):
            return 0
        kept = 0
        with self._lock:
            for raw in raw_events[:REPORT_EVENTS_MAX]:
                if not isinstance(raw, dict):
                    continue
                typ = raw.get("type") if raw.get("type") in EVENT_TYPES else "other"
                ev = {"type": typ, "message": _clip(raw.get("message"), FIELD_MAX), "url": _clip(raw.get("url"), SHORT_MAX),
                      "page": _clip(raw.get("page"), SHORT_MAX)}
                for k in ("status", "line", "col"):
                    if isinstance(raw.get(k), int) and not isinstance(raw.get(k), bool):
                        ev[k] = max(0, min(raw[k], 10 ** 9))
                same = next((e for e in self._events if all(e.get(k) == ev.get(k) for k in ("type", "message", "url", "page"))), None)
                if same is not None:
                    same["count"] = min(same["count"] + 1, 10 ** 6)
                else:
                    ev["count"] = 1
                    self._events.append(ev)
                    del self._events[:-RING_MAX]
                kept += 1
        return kept

    def drain(self, max_bytes: int = 24000) -> list[dict]:
        """Hand out the oldest events that fit in max_bytes of JSON (so the reader's fetch cap never cuts the body in half);
        the rest stay buffered for the next read."""
        with self._lock:
            out, used = [], 0
            for ev in self._events:
                size = len(json.dumps(ev)) + 2
                if out and used + size > max_bytes:
                    break
                out.append(ev)
                used += size
            del self._events[:len(out)]
        return out


class StaticHandler(http.server.SimpleHTTPRequestHandler):
    """Plain static serving plus, for every response, nosniff; files under uploads/ also get a fixed image Content-Type
    for known extensions, a strict CSP (with sandbox, so an SVG opened directly cannot run anything) and no directory listing."""

    def __init__(self, *args, uploads_root=None, public_mode=False, collector=None, **kwargs):
        self.collector = collector  # ErrorCollector when browser error reporting is on for this deploy
        # public_mode: the site is served from public/, so archives and config.* there are deliberate; when the whole
        # repo is served (no public/) they are blocked as well.
        self.public_mode = public_mode
        # uploads_root: the verified <project root>/uploads when the site is served from public/. It wins over any
        # public/uploads/ tree (which is agent-written and unverified, but still gets the CSP).
        self.uploads_root = uploads_root
        super().__init__(*args, **kwargs)

    def log_request(self, code="-", size="-"):
        ACCESS_LOG.info("", extra={"client_addr": self.address_string(), "status_code": code,
                                   "request_line": _QUERY_SECRETS.sub(r"\1<redacted>", self.requestline[:LOG_SCRUB_MAX])})

    def log_message(self, format, *args):  # errors (send_error) and anything else http.server reports
        LOG.warning("%s %s", self.address_string(), format % args)

    def translate_path(self, path):
        full = super().translate_path(path)  # normalized: dot segments, encodings and query already handled
        if self.uploads_root:
            parts = os.path.relpath(full, self.directory).split(os.sep)
            if parts[0] == "uploads":
                mapped = os.path.join(self.uploads_root, *parts[1:])
                if os.path.lexists(mapped):  # names only in public/uploads/ (agent files) still resolve, with the CSP
                    return mapped
        return full

    def _blocked(self) -> bool:
        try:
            full = os.path.realpath(self.translate_path(getattr(self, "path", "/")))
        except (ValueError, OSError):  # e.g. %00 in the path: answer 404 instead of a traceback and a dropped connection
            return True
        for base in [self.directory] + ([self.uploads_root] if self.uploads_root else []):
            b = os.path.realpath(base)
            try:
                if os.path.commonpath([b, full]) == b:
                    return is_sensitive(os.path.relpath(full, b).split(os.sep), self.public_mode)
            except ValueError:
                continue
        return True  # resolves outside the served tree (a symlink): never serve

    def _reserved(self) -> str | None:
        """The /__kaisen/ endpoint a request addresses (only while reporting is on), else None."""
        if self.collector is None:
            return None
        path = urllib.parse.urlsplit(getattr(self, "path", "/")).path
        return path if path.startswith(REPORT_PREFIX) else None

    def _json(self, code: int, obj=None) -> None:
        body = b"" if obj is None else json.dumps(obj).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.send_header("Cache-Control", "no-store")
        self.end_headers()
        if body and self.command != "HEAD":
            self.wfile.write(body)

    def _client(self) -> str:
        fwd = self.headers.get("X-Forwarded-For", "")
        return (fwd.split(",")[-1].strip() if fwd else self.client_address[0])[:64]

    def _serve_reserved(self, path: str) -> bool:
        """Handle /__kaisen/*; True when the request was answered here."""
        c = self.collector
        if path == "/__kaisen/report.js" and self.command in ("GET", "HEAD"):
            body = REPORT_JS.encode()
            self.send_response(200)
            self.send_header("Content-Type", "application/javascript; charset=utf-8")
            self.send_header("Content-Length", str(len(body)))
            self.send_header("Cache-Control", "no-store")
            self.end_headers()
            if self.command == "GET":
                self.wfile.write(body)
            return True
        if path == "/__kaisen/errors" and self.command == "GET":
            if not c.token_ok(self.headers.get("Authorization")):
                self.send_error(404, "File not found")  # same answer as any missing file: the endpoint is not advertised
            else:
                self._json(200, {"events": c.drain()})
            return True
        if path == "/__kaisen/report" and self.command == "POST":
            origin = self.headers.get("Origin")
            if origin and urllib.parse.urlsplit(origin).netloc != self.headers.get("Host", ""):
                self._json(403, {})
            elif not c.allow(self._client()):
                self._json(429, {})
            elif (self.headers.get("Content-Type", "").split(";")[0].strip().lower() != "application/json"):
                self._json(415, {})
            else:
                try:
                    n = int(self.headers.get("Content-Length", ""))
                except ValueError:
                    n = -1
                if n < 0:
                    self._json(411, {})
                elif n > REPORT_BODY_MAX:
                    self._json(413, {})
                else:
                    try:
                        data = json.loads(self.rfile.read(n) or b"null")
                    except ValueError:
                        data = None
                    if isinstance(data, dict) and isinstance(data.get("events"), list):
                        c.add(data["events"])
                        self._json(204)
                    else:
                        self._json(400, {})
            return True
        self.send_error(404, "File not found")
        return True

    def do_GET(self):
        path = self._reserved()
        if path is not None and self._serve_reserved(path):
            return
        super().do_GET()

    def do_HEAD(self):
        path = self._reserved()
        if path is not None and self._serve_reserved(path):
            return
        super().do_HEAD()

    def do_POST(self):
        path = self._reserved()
        if path is not None and self._serve_reserved(path):
            return
        self.send_error(501, "Unsupported method ('POST')")

    def _html_target(self) -> str | None:
        """The HTML file a GET would serve (the request path, or index.html of a directory path ending in '/')."""
        path = urllib.parse.urlsplit(getattr(self, "path", "/")).path
        full = self.translate_path(self.path)
        if os.path.isdir(full):
            if not path.endswith("/"):
                return None  # the parent class redirects to the slash form
            for index in ("index.html", "index.htm"):
                if os.path.isfile(os.path.join(full, index)):
                    return os.path.join(full, index)
            return None
        return full if os.path.isfile(full) and self.guess_type(full).startswith("text/html") else None

    def _send_injected(self, target: str):
        try:
            if os.path.getsize(target) > HTML_INJECT_MAX:
                return None
            with open(target, "rb") as f:
                body = inject_reporter(f.read())
        except OSError:
            return None
        self.send_response(200)
        self.send_header("Content-Type", self.guess_type(target))
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        return io.BytesIO(body)

    def send_head(self):
        if self._blocked():
            self.send_error(404, "File not found")
            return None
        if self.collector is not None:
            target = self._html_target()
            if target is not None:
                f = self._send_injected(target)
                if f is not None:
                    return f
        return super().send_head()

    def _in_uploads(self) -> bool:
        bases = [os.path.realpath(os.path.join(self.directory, "uploads"))]
        if self.uploads_root:
            bases.append(os.path.realpath(self.uploads_root))
        try:
            target = os.path.realpath(self.translate_path(getattr(self, "path", "/")))
            return any(os.path.commonpath([b, target]) == b for b in bases)
        except ValueError:
            return False

    def guess_type(self, path):
        ext = os.path.splitext(path)[1].lower()
        if ext in UPLOAD_TYPES and self._in_uploads():
            return UPLOAD_TYPES[ext]
        return super().guess_type(path)

    def list_directory(self, path):
        self.send_error(404, "No permission to list directory")  # listings would reveal the names of files we refuse to serve
        return None

    def end_headers(self):
        self.send_header("X-Content-Type-Options", "nosniff")
        if self._in_uploads():
            svg = os.path.splitext(urllib.parse.urlsplit(getattr(self, "path", "/")).path)[1].lower() == ".svg"
            self.send_header("Content-Security-Policy", CSP_SVG if svg else CSP_UPLOAD)
        super().end_headers()


def collector_from_env(env) -> "ErrorCollector | None":
    """Browser error reporting needs both the flag and a per-deploy token of a sane length; anything else means off."""
    token = env.get("KAISEN_BROWSER_ERRORS_TOKEN", "")
    if env.get("KAISEN_BROWSER_ERRORS") == "1" and len(token) >= 16:
        log("browser error reporting is on (static site)")
        return ErrorCollector(token)
    return None


def serve_static(root: str, port: int) -> None:
    directory = os.path.join(root, "public")
    if not os.path.isdir(directory):
        directory = root
    log(f"serving static files from {directory} on 0.0.0.0:{port}")
    up = os.path.join(root, "uploads")
    handler = functools.partial(StaticHandler, directory=directory,
                                uploads_root=up if directory != root and os.path.isdir(up) else None,
                                public_mode=directory != root, collector=collector_from_env(os.environ))
    http.server.ThreadingHTTPServer(("0.0.0.0", port), handler).serve_forever()


def main() -> int:
    url = os.environ.get("KAISEN_BUNDLE_URL", "")
    want = os.environ.get("KAISEN_BUNDLE_SHA256", "")
    if not url or not want:
        raise BootError("KAISEN_BUNDLE_URL and KAISEN_BUNDLE_SHA256 must be set")
    port = int(os.environ.get("PORT", "8080"))
    os.makedirs(HOME, exist_ok=True)
    archive = os.path.join(HOME, "bundle.tar.gz")

    log("phase 1/4: downloading the project bundle")
    download(url, archive)
    log("phase 2/4: verifying and extracting")
    verify_sha(archive, want)
    shutil.rmtree(SRC, ignore_errors=True)
    n = safe_extract(archive, SRC)
    root = project_root(SRC)
    log(f"extracted {n} files")
    n_up = verify_uploads(project_root(SRC))
    if n_up:
        log(f"verified {n_up} uploaded files against {UPLOADS_MANIFEST}")
    n_fd = verify_foundation(root, os.environ.get("KAISEN_FOUNDATION_SHA256"))
    if n_fd:
        log(f"verified {n_fd} foundation files against the platform's hash")
    log(f"bundle sha={want.strip().lower()[:12]}")  # lets the platform tell this pod's logs from a previous pod's

    mf_path = os.path.join(root, "kaisen.json")
    manifest = parse_manifest(open(mf_path).read() if os.path.isfile(mf_path) else None)
    if not os.path.isfile(mf_path):
        log("no kaisen.json found: treating the project as a static site")
    log(f"runtime={manifest['runtime']} start={manifest['start']!r}")

    env = dict(os.environ, PORT="8080")
    if manifest["runtime"] == "static":
        log("phase 3/4: nothing to install")
        if manifest.get("test"):
            log("running the project's tests (the site is served afterwards whatever the result)")
            run_tests(manifest["test"], root, env)
        log("phase 4/4: starting")
        serve_static(root, port)
        return 0

    log("phase 3/4: installing dependencies")
    if manifest["runtime"] == "python":
        venv = os.path.join(HOME, "venv")
        run([sys.executable, "-m", "venv", venv], root, env)
        env["PATH"] = os.path.join(venv, "bin") + os.pathsep + env.get("PATH", "")
        env["VIRTUAL_ENV"] = venv
        if os.path.isfile(os.path.join(root, "requirements.txt")):
            run(["pip", "install", "--no-cache-dir", "-r", "requirements.txt"], root, env)
    else:
        if os.path.isfile(os.path.join(root, "package.json")):
            run(["npm", "install", "--omit=dev"], root, env)
    if manifest.get("test"):
        log("running the project's tests (the app starts afterwards whatever the result)")
        run_tests(manifest["test"], root, env)
    log("phase 4/4: starting the app")
    sys.stdout.flush()
    os.chdir(root)
    os.execvpe("sh", ["sh", "-c", manifest["start"]], env)  # nosemgrep: python.lang.security.audit.dangerous-os-exec-tainted-env-args.dangerous-os-exec-tainted-env-args  # by design: this runtime runs the tenant's own start command inside its own sandbox pod
    return 0  # unreachable


if __name__ == "__main__":
    try:
        sys.exit(main())
    except BootError as e:
        log(f"FAILED: {e}", logging.ERROR)
        sys.exit(1)
    except Exception as e:
        log(f"FAILED: unexpected {type(e).__name__}: {e}", logging.ERROR)
        sys.exit(1)
