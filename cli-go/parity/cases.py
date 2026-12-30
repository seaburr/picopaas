"""The command lines that parity.py compares."""
import re

from parity import TRACEBACK, Reply, ago, case, gzipped

APP = {"id": 5, "name": "demo", "hostname": "a.x.y", "status": "running", "image": "ghcr.io/e/d:1", "port": 8080, "replicas": 1, "env": []}
FULL = {**APP, "want_db": True, "db_engine": "pg", "want_storage": True, "health_check_enabled": True, "health_check_path": "/up", "replicas": 2,
        "status_detail": "It's fine.\x1b[31m", "retry_at": ago(minutes=-7, seconds=-30), "last_event": {"at": ago(hours=3, minutes=5), "message": "Ran out of memory.", "kind": "oom"},
        "volume": {"size_gi": 1, "mount_path": "/data", "phase": "Bound"},
        "quota": {"db": {"size_bytes": 1572864, "limit_bytes": 52428800, "over_quota": False}, "storage": {"size_bytes": 209715200, "limit_bytes": 104857600, "over_quota": True}},
        "env": [{"key": "LOG_LEVEL", "value": "in\"fo\né\u2028😀", "is_secret": False}, {"key": "DATABASE_URL", "value": "${{ db.url }}"}, {"key": "API_TOKEN", "value": "****", "is_secret": True}]}
PROJECTS = [{"id": 1, "slug": "me", "name": "Me", "is_personal": True, "role": "owner", "app_count": 1, "app_limit_effective": 3, "member_count": 1},
            {"id": 7, "slug": "team", "name": "Teäm", "is_personal": False, "role": "member", "app_count": 0, "app_limit_effective": 10, "member_count": 12},
            {"id": 8, "slug": "twin-a", "name": "Twin", "is_personal": False, "role": "member", "app_count": 0, "app_limit_effective": 10, "member_count": 2},
            {"id": 9, "slug": "twin-b", "name": "twin", "is_personal": False, "role": "member", "app_count": 0, "app_limit_effective": 10, "member_count": 2}]
APPS = {"GET /apps": [APP]}
FULLS = {"GET /apps": [FULL]}
UNREADABLE = "error: PicoPaaS sent an answer that this command can't read. Check PICOPAAS_URL.\n"


def app(name, argv, routes=None, **kw):
    case(name, argv, {**APPS, **(routes or {})}, **kw)


def crash(name, argv, routes, go_err, py_err=TRACEBACK, **kw):
    """Python ends with a traceback; Go with a message. Both exit with 1."""
    case(name, argv, routes, py_err=py_err, go_err=go_err, **kw)


# --- arguments
for argv in ([], ["-h"], ["--help"], ["kaisen", "status", "-h"], ["admin", "backup", "restore", "--help"], ["nope"], ["statsu", "x"], ["status"], ["status", "a", "b"], ["apps", "-v"],
             ["rotate", "demo"], ["rotate", "demo", "--db", "--storage"], ["run", "demo", "--timeout", "x"], ["run", "--timeout", "x", "demo"], ["logs", "demo", "--tail", "x"],
             ["kaisen", "new", "n", "--no", "--brief-file", "x"], ["backup"], ["cron", "add", "a"]):
    case("arguments " + " ".join(argv), argv)
case("arguments narrow help", ["backup", "download", "--help"], env={"COLUMNS": "50"})
case("arguments bad COLUMNS", ["nope"], env={"COLUMNS": "wide"})

case("arguments --version (only Go has it)", ["--version"], env={"PICOPAAS_TOKEN": None}, py_err="the following arguments are required: command|unrecognized arguments", go_code=0, go_out="picopaas dev\n", go_err="")

# --- the token, the URL and the connection
case("setup no token", ["apps"], env={"PICOPAAS_TOKEN": None})
case("setup empty token, default URL", ["apps"], env={"PICOPAAS_TOKEN": "", "PICOPAAS_URL": None})
for what, token in (("a line break", "bad-token\n"), ("a trailing space", "bad-token "), ("a character that isn't ASCII", "bäd-token"), ("only a space", " ")):
    case(f"setup token with {what}", ["apps"], env={"PICOPAAS_TOKEN": token})
case("setup bad token and no file", ["apply", "-f", "nope.yaml"], env={"PICOPAAS_TOKEN": "bad-token\n"})
case("setup token with a space inside", ["apps"], {"GET /apps": []}, env={"PICOPAAS_TOKEN": "odd token"})
case("setup trailing slashes", ["apps"], {"GET /apps": []}, env={"PICOPAAS_URL": "{url}///"})
case("setup path in the URL", ["apps"], {"GET /base/apps": []}, env={"PICOPAAS_URL": "{url}/base/"})
case("setup user in the URL", ["apps"], {"GET /apps": []}, env={"PICOPAAS_URL": "http://me:not-the-password@127.0.0.1:{port}"})
case("setup URL without a scheme", ["apps"], env={"PICOPAAS_URL": "picopaas.invalid"})
case("setup empty URL", ["apps"], env={"PICOPAAS_URL": ""})
case("setup other scheme", ["apps"], env={"PICOPAAS_URL": "ftp://picopaas.invalid"}, py_err="UnsupportedProtocol: Request URL has an unsupported",
     go_err="error: Can't reach ftp://picopaas.invalid (UnsupportedProtocol: Request URL is missing an 'http://' or 'https://' protocol.). Check your network and PICOPAAS_URL.\n")
crash("setup URL that can't be parsed", ["apps"], {}, "error: Can't reach http://a:b (InvalidURL: invalid port \":b\" after host). Check your network and PICOPAAS_URL.\n",
      env={"PICOPAAS_URL": "http://a:b"})
case("connection refused", ["apps"], env={"PICOPAAS_URL": "http://127.0.0.1:1"})
case("connection unknown host", ["apps"], env={"PICOPAAS_URL": "http://picopaas.invalid"}, py_err=r"ConnectError: \[Errno",
     go_err=re.compile(r"error: Can't reach http://picopaas\.invalid \(ConnectError: dial tcp: lookup picopaas\.invalid( on \S+)?: no such host\)\. "
                       r"Check your network and PICOPAAS_URL\.\n"))  # Linux names the DNS server
case("connection closed", ["apps"], {"GET /apps": Reply(how="close")})
case("connection reset", ["apps"], {"GET /apps": Reply(how="reset")})
case("connection cut", ["apps"], {"GET /apps": Reply(200, [APP], how="cut")})
case("connection chunks cut", ["apps"], {"GET /apps": Reply(how="chunks cut")})
case("connection garbage", ["apps"], {"GET /apps": Reply(how="garbage")}, py_err="RemoteProtocolError: illegal status line",
     go_err=re.compile(r"error: Can't reach http://127.0.0.1:PORT \(RemoteProtocolError: .*malformed HTTP.*\)\. Check your network and PICOPAAS_URL\.\n"))
case("connection timeout", ["apps"], {"GET /apps": Reply(how="hang")}, slow=30)
app("connection timeout of a write", ["restart", "demo"], {"POST /apps/5/restart": Reply(how="hang")}, slow=30)
case("connection slow but alive", ["apps"], {"GET /apps": Reply(200, [APP], how="drip")}, slow=33)
app("connection closed during a write", ["restart", "demo"], {"POST /apps/5/restart": Reply(how="close")})
case("connection TLS", ["apps"], {"GET /apps": [APP]}, tls=True, env={"SSL_CERT_FILE": "{cert}"})
case("connection TLS untrusted", ["apps"], {"GET /apps": [APP]}, tls=True, py_err="ConnectError: .SSL: CERTIFICATE_VERIFY_FAILED",
     go_err=re.compile(r"error: Can't reach https://127.0.0.1:PORT \(ConnectError: tls: failed to verify certificate: x509: .*\)\. Check your network and PICOPAAS_URL\.\n"))
case("connection HTTP_PROXY", ["apps"], {"GET /apps": [APP]}, env={"PICOPAAS_URL": "http://picopaas.invalid", "http_proxy": "{url}"})
case("connection ALL_PROXY", ["apps"], {"GET /apps": [APP]}, env={"PICOPAAS_URL": "http://picopaas.invalid", "ALL_PROXY": "{url}"})
case("connection NO_PROXY", ["apps"], {"GET /apps": [APP]}, env={"HTTP_PROXY": "http://127.0.0.1:1", "NO_PROXY": "127.0.0.1"})
case("connection HTTPS_PROXY refuses", ["apps"], {}, env={"PICOPAAS_URL": "https://picopaas.invalid", "HTTPS_PROXY": "{url}"})

# --- answers
for status in (400, 401, 403, 404, 409, 422, 429, 500, 503):
    for v in ([], ["-v"]):
        case(f"answer {status} {' '.join(v)}", [*v, "apps"], {"GET /apps": Reply(status, {"detail": "Because é."})})
case("answer validation errors", ["apps"], {"GET /apps": Reply(422, {"detail": [{"loc": ["body", "env", 0, "key"], "msg": "Value error, bad key"}, {"loc": ["body"], "msg": "oops"}, "plain", {"x": 1.5}]})})
case("answer detail object", ["apps"], {"GET /apps": Reply(400, {"detail": {"code": "it's", "n": [1, None, True, 2.0]}})})
case("answer without detail", ["apps"], {"GET /apps": Reply(400, {"error": "x"})})
case("answer null detail", ["apps"], {"GET /apps": Reply(400, {"detail": None})})
case("answer list", ["apps"], {"GET /apps": Reply(400, ["x"])})
case("answer text", ["apps"], {"GET /apps": Reply(502, b"<h1>Bad gateway</h1>\n", {"Content-Type": "text/html"})})
case("answer empty", ["apps"], {"GET /apps": Reply(502)})
case("answer own reason", ["apps"], {"GET /apps": Reply(404, reason="Gone Fishing")})
case("answer gzip", ["apps"], {"GET /apps": Reply(200, gzipped(b'[{"name": "z", "hostname": "h", "status": "error"}]'), {"Content-Encoding": "gzip"})})
case("answer deflate", ["apps"], {"GET /apps": Reply(200, gzipped(b"[]", 15), {"Content-Encoding": "deflate"})})
case("answer raw deflate", ["apps"], {"GET /apps": Reply(200, gzipped(b"[]", -15), {"Content-Encoding": "deflate"})})
case("answer bad gzip", ["apps"], {"GET /apps": Reply(200, b"[]", {"Content-Encoding": "gzip"})}, py_err="DecodingError: Error -3 while decompressing",
     go_err="error: Can't reach http://127.0.0.1:PORT (DecodingError: unexpected EOF). Check your network and PICOPAAS_URL.\n")
case("answer BOM", ["apps"], {"GET /apps": Reply(200, b"\xef\xbb\xbf[]")})
crash("answer not JSON", ["apps"], {"GET /apps": Reply(200, b"<html>")}, UNREADABLE)
crash("answer redirect", ["apps"], {"GET /apps": Reply(301, b"", {"Location": "https://example.invalid/"})}, UNREADABLE)
crash("answer other type", ["apps"], {"GET /apps": {"apps": 1}}, UNREADABLE)
crash("answer missing key", ["apps"], {"GET /apps": [{"name": "x"}]}, "error: PicoPaaS sent an answer that this command can't read (it has no \"hostname\"). Check PICOPAAS_URL.\n", py_err="KeyError: 'hostname'")

# --- apply
SPEC = "apiVersion: picopaas/v1\r\nname: é\rx: \"<&>\"\n\u2028".encode()
MADE = {"created": True, "name": "demo", "hostname": "h.x.y", "status": "pending"}
for status in ("pending", "running", "error", "deploying"):
    for made in (True, False):
        case(f"apply {status} {made}", ["apply", "-f", "app.yaml", "--secret", "A=b=c", "--secret", "B=", "--secret", "A=2"],
             {"POST /apps/spec": {**MADE, "status": status, "created": made, "status_detail": "No such image." if made else None}}, files={"app.yaml": SPEC})
case("apply in a project", ["--project", "TEÄM", "apply", "-fapp.yaml"], {"GET /projects": PROJECTS, "POST /apps/spec": MADE}, files={"app.yaml": SPEC})
case("apply project from the environment", ["apply", "--file=app.yaml"], {"GET /projects": PROJECTS, "POST /apps/spec": MADE}, files={"app.yaml": b""}, env={"PICOPAAS_PROJECT": "7"})
case("apply rejected", ["apply", "-f", "app.yaml"], {"POST /apps/spec": Reply(422, {"detail": "resources: too much"})}, files={"app.yaml": SPEC})
case("apply no file", ["apply", "-f", "nope.yaml"])
case("apply directory", ["apply", "-f", "."])
case("apply bad secret", ["apply", "-f", "app.yaml", "--secret", "novalue"], files={"app.yaml": SPEC})
crash("apply not UTF-8", ["apply", "-f", "app.yaml"], {}, "error: Can't read app.yaml: it isn't UTF-8 text. Check the path passed to -f.\n", files={"app.yaml": b"\xff\xfe"})
crash("apply secret not UTF-8", ["apply", "-f", "app.yaml", "--secret", b"A=\xff"], {}, "error: One of the arguments isn't valid UTF-8 text.\n", files={"app.yaml": SPEC})
case("apply unknown project", ["--project", "ghost", "apply", "-f", "app.yaml"], {"GET /projects": PROJECTS}, files={"app.yaml": SPEC})
case("apply ambiguous project", ["--project", "TWIN", "apply", "-f", "app.yaml"], {"GET /projects": PROJECTS}, files={"app.yaml": SPEC})

# --- lists and status
case("projects", ["projects"], {"GET /projects": PROJECTS})
case("apps none", ["apps"], {"GET /apps": []})
case("apps", ["apps"], {"GET /apps": [FULL, {**APP, "name": "日本語-long-name", "status": "error"}, {**APP, "status": "pending"}]})
case("apps in personal project", ["apps", "--project", "personal"], {"GET /projects": PROJECTS, "GET /apps?project_id=1": [APP]})
case("apps in project, twice given", ["--project", "ghost", "apps", "--project", "team"], {"GET /projects": PROJECTS, "GET /apps?project_id=7": [APP]})
case("find in project", ["status", "demo", "--project", "team"], {"GET /projects": PROJECTS, "GET /apps?project_id=7": [APP]})
case("find two", ["status", "demo"], {"GET /apps": [APP, {**APP, "id": 6}]})
for argv in (["status"], ["logs"], ["restart"], ["check-image"], ["export"], ["delete", "--yes"], ["events"], ["versions"], ["usage"], ["domain"], ["rotate", "--db"], ["storage-delete", "--all"],
             ["rollback", "sha256:a"], ["sleep"], ["wake"], ["wiring"], ["run", "--", "ls"]):
    case("find none " + argv[0], [argv[0], "ghost", *argv[1:]], APPS)
app("status", ["status", "demo"])
case("status full", ["status", "demo"], FULLS)
for i, extra in enumerate(({"status": "pending", "want_db": True, "health_check_enabled": True, "health_check_path": None, "retry_at": ago(minutes=5), "replicas": None},
                           {"status": "error", "status_detail": "x", "retry_at": "soonish", "last_event": {"at": "never", "message": "m"}},
                           {"retry_at": ago(seconds=-40), "volume": {"size_gi": 2, "mount_path": "/d"}, "last_event": {"at": ago("Z", seconds=20), "message": "m"}},
                           {"quota": None, "last_event": {"at": ago("naive", minutes=30, seconds=9), "message": None}, "volume": {"size_gi": 2, "mount_path": "/d", "phase": ""}})):
    case(f"status variant {i}", ["status", "demo"], {"GET /apps": [{**APP, **extra}]})

# --- one-shot commands
app("rotate db", ["rotate", "demo", "--db"], {"POST /apps/5/rotate-credentials": {}})
app("rotate storage", ["rotate", "demo", "--storage"], {"POST /apps/5/rotate-credentials": Reply(409, {"detail": "Still being created."})})
LOGS = {"lines": ["a", "\x1b[2J\x1b]0;title\x07escape\rx", "日本 " + "x" * 200, "", None, 5], "pods": ["p1", "p2"], "note": None}
app("logs", ["logs", "demo"], {"GET /apps/5/logs": LOGS})
app("logs one pod", ["logs", "demo", "--tail", "0_5", "--pod", "p 1&é/+~"], {"GET /apps/5/logs": LOGS})
app("logs negative tail, empty pod", ["logs", "demo", "--tail", "-5", "--pod", ""], {"GET /apps/5/logs": LOGS})
app("logs note", ["logs", "demo"], {"GET /apps/5/logs": {"lines": None, "note": "No pod is running yet."}})
app("logs many", ["logs", "demo"], {"GET /apps/5/logs": {"lines": [f"line {i}" for i in range(20000)]}})
app("restart", ["restart", "demo"], {"POST /apps/5/restart": APP})
app("restart suspended", ["-v", "restart", "demo"], {"POST /apps/5/restart": Reply(409, {"detail": "This app is suspended."})})
for name, answer in (("rolling", {"status": "pending"}), ("current", {"status": "running"}), ("skipped", {"status": "pending", "image_update_error": "runs as root"})):
    app("check-image " + name, ["check-image", "demo"], {"POST /apps/5/check-image": answer})
app("sleep", ["sleep", "demo"], {"POST /apps/5/sleep": {}})
app("wake", ["wake", "demo"], {"POST /apps/5/wake": {}})
app("delete without --yes", ["delete", "demo"])
app("delete", ["delete", "demo", "--yes"], {"DELETE /apps/5": Reply(204)})
app("events none", ["events", "demo"], {"GET /apps/5/events": []})
app("events", ["events", "demo"], {"GET /apps/5/events": [{"at": ago(minutes=9, seconds=9), "kind": "oom", "message": "m"}, {"at": ago("Z", hours=61335, minutes=30), "kind": "a-long-kind", "message": "é"}]})
app("versions none", ["versions", "demo"], {"GET /apps/5/image-history": []})
app("versions", ["versions", "demo"], {"GET /apps/5/image-history": [{"digest": "sha256:a", "created_at": ago(hours=2, minutes=2), "image_ref": "r:1", "current": True}, {"digest": "sha256:b", "created_at": "x", "image_ref": "r:0"}]})
app("rollback", ["rollback", "demo", "sha256:é\"<"], {"POST /apps/5/rollback": APP})
USE = {"size_bytes": 1234567, "limit_bytes": 52428800, "over_quota": False}
app("usage none", ["usage", "demo"])
case("usage", ["usage", "demo"], {**FULLS, "GET /apps/5/database/usage": USE, "GET /apps/5/storage/usage": {**USE, "over_quota": True, "top_prefixes": [{"prefix": "img/", "size_bytes": 1e6, "objects": 3}]}})
app("storage-delete all", ["storage-delete", "demo", "--all"], {"POST /apps/5/storage/delete": {"deleted": 5000, "size_bytes": 99999999, "truncated": True, "over_quota": True}})
app("storage-delete prefix", ["storage-delete", "demo", "--prefix", ""], {"POST /apps/5/storage/delete": {"deleted": 0, "size_bytes": 0}})

# --- export
case("export", ["export", "demo"], FULLS)
app("export small", ["export", "demo"])
case("export file", ["export", "demo", "-o", "out.yaml"], FULLS, files={"out.yaml": b"old " * 500})
case("export no directory", ["export", "demo", "-o", "no/out.yaml"], FULLS)
case("export volume only", ["export", "demo"], {"GET /apps": [{**APP, "volume": {"size_gi": 1, "mount_path": "/d"}, "health_check_enabled": True, "env": None, "want_db": True}]})

# --- domain
DOMAIN = {"host": "www.example.com", "status": "pending", "challenge_host": "_pp.www", "challenge_token": "abc", "cname_target": "cname.x.y", "error": "No TXT record."}
app("domain none", ["domain", "demo"])
app("domain set", ["domain", "demo", "--set", "www.example.com"], {"PUT /apps/5/domain": {"custom_domain": DOMAIN}})
app("domain verify", ["domain", "demo", "--verify"], {"POST /apps/5/domain/verify": {"custom_domain": {**DOMAIN, "status": "active", "error": None}}})
app("domain remove", ["domain", "demo", "--remove"], {"DELETE /apps/5/domain": Reply(204)})
case("domain show", ["domain", "demo"], {"GET /apps": [{**APP, "custom_domain": DOMAIN}]})

# --- storage transfers
BLOB = bytes(range(256)) * 9000
SMALL = {"up.bin": b"0123456789"}
PUT = {"POST /apps/5/storage/presign": {"url": "{blob}/k%20ey?X-Sig=a%2Fb&e=1", "key": "up.bin", "headers": {"Content-Type": "application/x-test", "x-amz-acl": "private"}}, "PUT /blob/k%20ey": Reply()}
app("storage upload", ["storage", "upload", "demo", "up.bin"], PUT, files={"up.bin": BLOB})
app("storage upload key", ["storage", "upload", "demo", "sub/up.bin", "--key", "a/é"], {**PUT, "POST /apps/5/storage/presign": {"url": "{blob}/x"}, "PUT /blob/x": Reply(200, b"ok")}, files={"sub/up.bin": b"x"})
app("storage upload refused", ["storage", "upload", "demo", "up.bin"], {**PUT, "PUT /blob/k%20ey": Reply(403, b"<Error/>")}, files=SMALL)
app("storage upload redirected", ["storage", "upload", "demo", "up.bin"], {**PUT, "PUT /blob/k%20ey": Reply(307, b"", {"Location": "/elsewhere"})}, files=SMALL)
app("storage upload closed", ["storage", "upload", "demo", "up.bin"], {**PUT, "PUT /blob/k%20ey": Reply(how="close")}, files=SMALL)
app("storage upload over quota", ["storage", "upload", "demo", "up.bin"], {"POST /apps/5/storage/presign": Reply(409, {"detail": "Over its cap."})}, files=SMALL)
app("storage upload no file", ["storage", "upload", "demo", "nope"])
app("storage upload empty", ["storage", "upload", "demo", "e"], files={"e": b""})
crash("storage upload directory", ["storage", "upload", "demo", "sub"], {**APPS, **PUT}, "error: Can't read sub: It's a directory\n", files={"sub/x": b"x"}, py_err="IsADirectoryError")


def get(reply, path="k"):
    return {"POST /apps/5/storage/presign": {"url": "{blob}/" + path}, "GET /blob/" + path: reply}


app("storage download", ["storage", "download", "demo", "a/b.bin"], get(Reply(200, BLOB)))
app("storage download to a file", ["storage", "download", "demo", "a/b.bin", "-o", "x"], get(Reply(200, b"")), files={"x": b"old"})
app("storage download ../ key", ["storage", "download", "demo", "../../etc/passwd/"], get(Reply(200, b"data")))
app("storage download / key", ["storage", "download", "demo", "/"], get(Reply(200, b"data")))
app("storage download gzip", ["storage", "download", "demo", "x.gz"], get(Reply(200, gzipped(b"hello") + b"junk", {"Content-Encoding": "gzip"})))
app("storage download br", ["storage", "download", "demo", "x"], get(Reply(200, b"\x0b\x02\x80hello\x03", {"Content-Encoding": "br"})),
    go_files={"x": b"\x0b\x02\x80hello\x03"})  # Python decodes it if the brotli package is installed
app("storage download missing", ["storage", "download", "demo", "x"], get(Reply(404, b"<Error/>")))
app("storage download redirected", ["storage", "download", "demo", "x"], get(Reply(302, b"", {"Location": "/other"})))
app("storage download cut", ["storage", "download", "demo", "x"], get(Reply(200, b"abc" * 99, how="cut")))
app("storage download cut by reset", ["storage", "download", "demo", "x"], get(Reply(200, b"abc", how="cut by reset")))
app("storage download chunks cut", ["storage", "download", "demo", "x"], get(Reply(how="chunks cut")))
app("storage download closed", ["storage", "download", "demo", "x"], get(Reply(how="close")))
app("storage download refused", ["storage", "download", "demo", "x"], {"POST /apps/5/storage/presign": {"url": "http://127.0.0.1:1/x"}})
app("storage download file link", ["storage", "download", "demo", "x"], {"POST /apps/5/storage/presign": {"url": "file:///etc/hosts"}})
app("storage download slow", ["storage", "download", "demo", "x"], get(Reply(200, b"abcdef", how="drip")), slow=33)
crash("storage download .. key", ["storage", "download", "demo", ".."], {**APPS, **get(Reply(200, b"x"))}, "error: Can't write ..: is a directory.\n", py_err="IsADirectoryError")
crash("storage download no directory", ["storage", "download", "demo", "x", "-o", "no/x"], {**APPS, **get(Reply(200, b"x"))}, "error: Can't write no/x: no such file or directory.\n", py_err="FileNotFoundError")

# --- run and cron
RUN = {"id": 3, "status": "succeeded", "timeout_seconds": 300, "exit_code": 0}
OUTPUT = {"GET /apps/5/runs/3/logs": {"lines": ["out", "put"], "note": "unused"}}
app("run", ["run", "demo", "--", "sh", "-c", "echo $HOME", "--", "-x"], {"POST /apps/5/runs": RUN, **OUTPUT})
app("run with a time limit", ["run", "--timeout", "9", "demo", "ls"], {"POST /apps/5/runs": RUN, **OUTPUT})
TEAM = {"GET /projects": PROJECTS, "GET /apps?project_id=7": [APP]}
for argv in (["--timeout", "9", "demo", "--", "ls"], ["demo", "--timeout", "9", "--", "ls"], ["demo", "--timeout=9", "ls", "-la"], ["demo", "--project", "team", "--timeout", "9", "--", "ls"],
             ["--project", "team", "demo", "--time", "9", "ls"], ["--timeout", "8", "demo", "--timeout", "9", "--", "ls"], ["demo", "ls", "-la"], ["demo", "ls", "--timeout", "9", "--project", "x", "-h"],
             ["demo", "ls", "--", "-x"], ["demo", "--", "--timeout", "9"], ["demo", "--", "ls", "--timeout", "9", "--project", "x", "-h", "--"], ["demo", "--timeout", "9", "--", "--timeout", "8"],
             ["demo", "--timeout"], ["demo", "--timeout", "--", "ls"], ["demo", "--timeout", "x", "--", "ls"], ["--timeout", "x", "demo", "--", "ls"], ["demo", "--timout", "9", "--", "ls"],
             ["demo", "-h"], ["demo", "--timeout", "9"], ["demo", "--timeout", "9", "--"], ["demo"]):
    app("run options " + " ".join(argv), ["run", *argv], {"POST /apps/5/runs": RUN, **OUTPUT, **TEAM})
app("run waits", ["run", "demo", "--", "ls"], {"POST /apps/5/runs": {**RUN, "status": "pending"}, **OUTPUT,
                                              "GET /apps/5/runs/3": [Reply(200, {**RUN, "status": "running"}), Reply(200, {**RUN, "status": "error", "exit_code": 7, "reason": "Error"})]}, slow=6)
for i, (extra, log) in enumerate((({"status": "error", "exit_code": None, "reason": "DeadlineExceeded"}, {"lines": [], "note": "No output."}), ({"status": "failed", "exit_code": 256}, {"truncated": True, "lines": ["x"]}),
                                  ({"status": "failed", "exit_code": True}, {}), ({"status": "failed", "exit_code": 255}, {"lines": []}))):
    app(f"run failed {i}", ["run", "demo", "--", "ls"], {"POST /apps/5/runs": {**RUN, **extra}, "GET /apps/5/runs/3/logs": log})
app("run no command", ["run", "demo", "--"])
app("run busy", ["run", "demo", "--", "ls"], {"POST /apps/5/runs": Reply(409, {"detail": "One run at a time."})})
JOB = {"id": 2, "name": "nightly", "schedule": "0 3 * * *", "state": "active", "command": ["python", "x.py"], "last_run": {"status": "succeeded"}}
JOBS = {"GET /apps/5/jobs": [JOB, {**JOB, "id": 4, "name": "é", "last_run": None}]}
app("cron ls", ["cron", "ls", "demo"], JOBS)
app("cron ls none", ["cron", "ls", "demo"], {"GET /apps/5/jobs": []})
app("cron add", ["cron", "add", "demo", "nightly", "0 3 * * *", "--", "python", "x.py"], {"POST /apps/5/jobs": Reply(201, JOB)})
for argv in (["--project", "team", "demo", "nightly", "0 3 * * *", "--", "ls"], ["demo", "--project", "team", "nightly", "0 3 * * *", "ls", "-la"], ["demo", "nightly", "0 3 * * *", "--project", "team", "--", "ls"],
             ["demo", "nightly", "0 3 * * *", "--", "ls", "--project", "x"], ["demo", "nightly", "0 3 * * *", "ls", "--project", "x"], ["demo", "nightly", "0 3 * * *", "--project"],
             ["demo", "nightly", "0 3 * * *", "--timeout", "5", "--", "ls"]):
    app("cron add options " + " ".join(argv), ["cron", "add", *argv], {"POST /apps/5/jobs": Reply(201, JOB), **TEAM})
app("cron add no command", ["cron", "add", "demo", "nightly", "0 3 * * *"])
app("cron rm", ["cron", "rm", "demo", "nightly"], {**JOBS, "DELETE /apps/5/jobs/2": Reply(204)})
app("cron rm none", ["cron", "rm", "demo", "nope"], JOBS)
app("cron logs", ["cron", "logs", "demo", "nightly"], {**JOBS, "GET /apps/5/jobs/2/logs": {"lines": ["x"]}})
app("cron logs note", ["cron", "logs", "demo", "é", "--tail=3"], {**JOBS, "GET /apps/5/jobs/4/logs": {"lines": [], "note": "It hasn't run."}})

# --- backups
OFF = {"feature_enabled": False}


def part(kind, status="succeeded", **kw):
    return {"kind": kind, "status": status, "run_id": 31, **kw}


SETS = [{"id": 12, "trigger": "scheduled", "status": "partial", "size_bytes": 5000000, "created_at": ago(hours=5), "parts": [part("db"), part("bucket", "failed", error="No access."), part("volume")]},
        {"id": 11, "trigger": "manual", "status": "succeeded", "size_bytes": None, "created_at": ago(hours=50), "parts": [part("db", snapshot_expired_at="2020-01-01")]},
        {"id": 10, "trigger": "manual", "status": "running", "created_at": ago(minutes=2), "parts": [part("db", "running")]}]
RUNS = [{"id": 31, "kind": "db", "trigger": "manual", "status": "succeeded", "bytes_added": 1048576, "created_at": ago(hours=5)},
        {"id": 32, "kind": "bucket", "trigger": "manual", "status": "error", "bytes_added": None, "created_at": ago(hours=5), "error": "No access."},
        {"id": 33, "kind": "db", "trigger": "manual", "status": "succeeded", "bytes_added": 0, "created_at": ago(hours=5), "snapshot_expired_at": "x"},
        {"id": 34, "kind": "db", "trigger": "restore", "status": "pending", "source_run_id": 31, "created_at": ago(hours=1)},
        {"id": 35, "kind": "bucket", "trigger": "restore", "status": "error", "created_at": ago(hours=1), "error": "boom"}]
BACKUPS = {"feature_enabled": True, "enabled": True, "schedule": "daily", "state": "ok", "last_success_at": ago(hours=5), "next_backup_at": "2030-01-01T00:00:00Z",
           "volume_backups": {"note": "It needs a key."}, "backups": SETS, "runs": RUNS}
ODD = [{**APP, "name": "it's"}]
for name, b in (("off", OFF), ("full", BACKUPS), ("none", {**BACKUPS, "enabled": False, "backups": [], "last_success_at": None}), ("none at all", {**BACKUPS, "backups": [], "runs": []}),
                ("old server", {**BACKUPS, "backups": None}), ("old server, none", {**BACKUPS, "backups": None, "runs": None})):
    app("backup list " + name, ["backup", "list", "demo"], {"GET /apps/5/backups": b})
case("backup list quoted name", ["backup", "list", "it's"], {"GET /apps": ODD, "GET /apps/5/backups": BACKUPS})
app("backup run", ["backup", "run", "demo"], {"POST /apps/5/backups": Reply(202, [{"kind": "db", "set_id": None}, {"kind": "bucket", "set_id": 13}])})
app("backup run without a set", ["backup", "run", "demo"], {"POST /apps/5/backups": [{"kind": "db"}]})
app("backup run too soon", ["backup", "run", "demo"], {"POST /apps/5/backups": Reply(429, {"detail": "Wait 20 minutes."})})
app("backup enable", ["backup", "enable", "demo"], {"PATCH /apps/5/backups": BACKUPS})
app("backup disable", ["backup", "disable", "demo"], {"PATCH /apps/5/backups": BACKUPS})
QUEUED = {"POST /apps/5/backups/31/restore": {"id": 40, "safety_run_id": 41}}
app("backup restore", ["backup", "restore", "demo", "31", "--confirm", "demo"], QUEUED)
app("backup restore wrong name", ["backup", "restore", "demo", "31", "--confirm", "Demo"], QUEUED)
app("backup restore no terminal", ["backup", "restore", "demo", "31"], QUEUED, stdin=b"demo\n")
app("backup restore typed", ["backup", "restore", "demo", "31"], QUEUED, stdin=b"  demo \n", tty="in")
app("backup restore typed, all on a terminal", ["backup", "restore", "demo", "31"], QUEUED, stdin=b"demo\n", tty="both")
app("backup restore typed wrong", ["backup", "restore", "demo", "31"], QUEUED, stdin=b"other\n", tty="in")
crash("backup restore Ctrl-D", ["backup", "restore", "demo", "31"], {**APPS, **QUEUED}, "error: No name was typed; nothing was restored.\n", stdin=b"\x04", tty="in", py_err="EOFError")
app("backup restore expired", ["backup", "restore", "demo", "31", "--confirm", "demo"], {"POST /apps/5/backups/31/restore": Reply(409, {"detail": "Expired."})})


def export(*states, start="POST /apps/5/backups/sets/12/download", **ready):
    done = {"status": "ready", "url": "{blob}/pkg", "filename": "demo.tar.gz", **ready}
    return {"GET /apps/5/backups": BACKUPS, start: {"export_id": 9}, "GET /apps/5/backups/exports/9": [*(Reply(200, s) for s in states), Reply(200, done)], "GET /blob/pkg": Reply(200, b"package")}


app("backup download", ["backup", "download", "demo"], export({"status": "pending"}, {"status": "pending"}, {"status": "running"}), slow=9)
app("backup download by id", ["backup", "download", "demo", "11", "-o", "mine"], export(start="POST /apps/5/backups/sets/11/download"))
app("backup download id after the flag", ["backup", "download", "demo", "-o", "mine", "11"], export(start="POST /apps/5/backups/sets/11/download"))
app("backup download name with a path", ["backup", "download", "demo"], export(filename="../../.ssh/authorized_keys"))
app("backup download no name", ["backup", "download", "demo"], export(filename=None))
app("backup download unfinished", ["backup", "download", "demo", "10"], export())
app("backup download unknown", ["backup", "download", "demo", "99"], export())
app("backup download none", ["backup", "download", "demo"], {"GET /apps/5/backups": {**BACKUPS, "backups": SETS[2:]}})
app("backup download failed", ["backup", "download", "demo"], export({"status": "failed", "error": "disk"}))
app("backup download expired", ["backup", "download", "demo"], export({"status": "expired"}))
app("backup download storage refuses", ["backup", "download", "demo"], {**export(), "GET /blob/pkg": Reply(403)})
app("backup download cut", ["backup", "download", "demo"], {**export(), "GET /blob/pkg": Reply(200, b"package", how="cut")})
app("backup download one part", ["backup", "download", "demo", "--run", "31"], export(start="POST /apps/5/backups/31/download", filename=""))
app("backup download part and id", ["backup", "download", "demo", "12", "--run", "31"], export())
app("backup download part that is a restore", ["backup", "download", "demo", "--run", "34"], export())
app("backup download off", ["backup", "download", "demo"], {"GET /apps/5/backups": OFF})
case("admin restore", ["admin", "backup", "restore", "31", "--to", "demo", "--overwrite-source"], {"GET /admin/apps": [APP], "POST /admin/backups/31/restore": {"id": 40}})
case("admin restore by id", ["admin", "backup", "restore", "31", "--to", "5"], {"GET /admin/apps": [APP], "POST /admin/backups/31/restore": {"id": 40}})
case("admin restore none", ["admin", "backup", "restore", "31", "--to", "x"], {"GET /admin/apps": [APP]})
case("admin restore two", ["admin", "backup", "restore", "31", "--to", "demo"], {"GET /admin/apps": [{**APP, "owner_email": "a@example.com"}, {**APP, "id": 6, "owner_email": "b@example.com"}]})

# --- wiring
WIRING = {"app": {"name": "demo", "health": "healthy", "replicas": 2, "latest_cpu_m_per_pod": 12.5, "cpu_m_limit": 250, "latest_memory_mb_per_pod": None, "memory_mb_limit": 384, "restarts": 3},
          "nodes": [{"id": "d1", "kind": "domain", "label": "a.x.y", "status": "active"}, {"id": "service", "detail": {"port": 80, "target_port": 8080, "ready": 1, "desired": 2}},
                    {"id": "db", "kind": "database", "label": "MySQL", "status": "ready", "detail": {"used_bytes": 1e6, "cap_bytes": 52428800}},
                    {"id": "vol", "kind": "volume", "label": "Volume", "status": "bound", "detail": {"size_gi": 1, "mount_path": "/data"}},
                    {"id": "bk", "kind": "backups", "status": "on", "detail": {"last_success_at": ago(hours=2, minutes=1)}}, {"id": "o", "label": "other", "detail": {"url": "https://o.x.y"}}],
          "edges": [{"kind": "references", "from": "app", "to": "o", "label": "API_URL"}, {"kind": "new_kind", "from": "app", "to": "missing"}, {"kind": "backed_up_to", "from": "db", "to": "bk"}, {"kind": "uses", "from": "app", "to": "vol"},
                    {"kind": "uses", "from": "app", "to": "db"}, {"kind": "routes", "from": "service", "to": "app"}, {"kind": "routes", "from": "d1", "to": "service"}]}
app("wiring", ["wiring", "demo"], {"GET /apps/5/wiring": WIRING})
app("wiring json", ["wiring", "demo", "--json"], {"GET /apps/5/wiring": {"b": [], "a": {}, **WIRING, "nodes": [], "é😀": [1.0, 1e30, "\x7f\x1b", None, True]}})
app("wiring alone", ["wiring", "demo"], {"GET /apps/5/wiring": {"app": {"name": "demo", "health": "h", "replicas": 0, "latest_cpu_m": 4, "cpu_m_limit": 1, "memory_mb_limit": 2}}})
app("wiring no samples", ["wiring", "demo"], {"GET /apps/5/wiring": {**WIRING, "nodes": [{"id": "service", "detail": {"desired": 2}}, {"id": "bk", "detail": {}}, {"id": "db", "detail": {"cap_bytes": 10}}]}})

# --- kaisen
RUNNING = [{"id": 1, "status": "succeeded"}, {"id": 2, "status": "running", "step": 4, "last_tool": "write_file"}]
WAITING = [{"id": 2, "status": "waiting", "step": 5}]


def question(n, text="Which color?"):
    return {"id": n, "kind": "question", "status": "open", "text": text}


def build(status="done", n=11, name="Notes", **kw):
    return {"id": n, "name": name, "slug": name.lower(), "status": status, "cost_usd": 0.125, "runs": [], "inbox": [], "app": None, **kw}


def one(b, **more):
    return {"GET /kaisen/builds/11": b, **more}


LIST = {"GET /kaisen/builds": [build(), build("error", 12, "Dup", app_hostname="d.x.y", open_questions=2), build("running", 13, "dup", cost_usd=3), {"id": 14, "name": "bare", "slug": "bare", "status": "idle"}]}
case("kaisen ls", ["kaisen", "ls"], LIST)
case("kaisen ls none", ["kaisen", "ls"], {"GET /kaisen/builds": []})
case("kaisen ls off", ["kaisen", "ls"], {"GET /kaisen/builds": Reply(404, {"detail": "Not Found"})})
case("kaisen ls project", ["kaisen", "ls", "--project", "team"], {"GET /projects": PROJECTS, "GET /kaisen/builds?project_id=7": []})
MADE_BUILD = {"POST /kaisen/builds": Reply(201, build("queued"))}
case("kaisen new", ["kaisen", "new", "Notes", "--brief-file", "b.md", "--plan-first"], MADE_BUILD, files={"b.md": "a tiny\r\napp é".encode()})
case("kaisen new stdin", ["kaisen", "new", "Notes", "--brief-file", "-", "--no-plan-first", "--no-start", "--project", "8"], {"GET /projects": PROJECTS, **MADE_BUILD}, stdin="from\r\nstdin é\r".encode())
case("kaisen new no file", ["kaisen", "new", "Notes", "--brief-file", "nope"])
case("kaisen new can't start", ["kaisen", "new", "Notes", "--brief-file", "-"], {"POST /kaisen/builds": Reply(201, {**build("idle"), "start_error": "No key."})})
crash("kaisen new not UTF-8", ["kaisen", "new", "Notes", "--brief-file", "b.md"], {}, "error: Can't read the brief file b.md: It isn't UTF-8 text.\n", files={"b.md": b"\xff"})
case("kaisen status", ["kaisen", "status", "011"], one(build("waiting", runs=WAITING, inbox=[question(6), question(5, "Size?"), {"id": 4, "kind": "deploy", "status": "open"}], last_error="boom",
                                                       app={"hostname": "n.x.y", "status": "pending"})))
case("kaisen status one question", ["kaisen", "status", "11"], one(build("waiting", inbox=[question(6)])))
case("kaisen status bare", ["kaisen", "status", "11"], one({"id": 11, "name": "n", "status": "idle"}))
case("kaisen status by name", ["kaisen", "status", "notes"], {**LIST, **one(build())})
case("kaisen status by name, other case", ["kaisen", "status", "NOTES"], {**LIST, **one(build())})
case("kaisen status two builds", ["kaisen", "status", "DUP"], LIST)
case("kaisen status no build", ["kaisen", "status", "ghost", "--project", "me"], {**LIST, "GET /projects": PROJECTS})
for status in ("done", "error", "stopped", "idle", "waiting"):
    case(f"kaisen watch {status}", ["kaisen", "status", "11", "--watch"], one(build(status)))
STEPS = [Reply(200, b) for b in (build("queued", runs=[{"id": 2, "status": "queued"}]), build("running", runs=RUNNING), build("running", runs=RUNNING), build("running", runs=WAITING, inbox=[question(6)]))]
case("kaisen watch until a question", ["kaisen", "status", "11", "--watch"], {"GET /kaisen/builds/11": STEPS}, slow=15)
case("kaisen watch until done", ["kaisen", "status", "11", "--watch"], {"GET /kaisen/builds/11": [STEPS[1], Reply(200, build(app={"hostname": "h", "status": "running"}))]}, slow=5)
case("kaisen watch, server fails", ["kaisen", "status", "11", "--watch"], {"GET /kaisen/builds/11": [STEPS[1], Reply(500, {"detail": "x"})]}, slow=5)
case("kaisen watch Ctrl-C", ["kaisen", "status", "11", "--watch"], {"GET /kaisen/builds/11": STEPS[1]}, interrupt_after=1, slow=1)
case("kaisen watch Ctrl-C while asking", ["kaisen", "status", "11", "--watch"], {"GET /kaisen/builds/11": [STEPS[1], Reply(how="hang")]}, interrupt_after=2, slow=6)
app("interrupt elsewhere", ["restart", "demo"], {"POST /apps/5/restart": Reply(how="hang")}, interrupt_after=2, slow=1, py_err="KeyboardInterrupt", go_err="")
ANSWER = {"POST /kaisen/builds/11/inbox/5/answer": {}, "POST /kaisen/builds/11/inbox/6/answer": {}}
TWO = build("waiting", inbox=[question(6, "é" * 80), question(5)])
case("kaisen answer", ["kaisen", "answer", "11", "Blue"], one(build("waiting", inbox=[question(6)]), **ANSWER))
case("kaisen answer several", ["kaisen", "answer", "11", "Blue"], one(TWO, **ANSWER))
case("kaisen answer item", ["kaisen", "answer", "11", "Blue \"é\"", "--item", "5"], one(TWO, **ANSWER))
case("kaisen answer wrong item", ["kaisen", "answer", "11", "Blue", "--item", "7"], one(TWO, **ANSWER))
case("kaisen answer nothing", ["kaisen", "answer", "11", "Blue"], one(build()))
case("kaisen change", ["kaisen", "change", "11", "Bigger"], one(build(), **{"POST /kaisen/builds/11/feedback": build("queued")}))
case("kaisen deploy", ["kaisen", "deploy", "11"], one(build(), **{"POST /kaisen/builds/11/deploy": {}}))
case("kaisen stop", ["kaisen", "stop", "11"], one(build("waiting", runs=WAITING), **{"POST /kaisen/builds/11/runs/2/stop": {}}))
case("kaisen stop running", ["kaisen", "stop", "11"], one(build("running", runs=RUNNING)))
case("kaisen stop nothing", ["kaisen", "stop", "11"], one(build("error")))
case("kaisen resume", ["kaisen", "resume", "11"], one(build("stopped"), **{"POST /kaisen/builds/11/run": build("pending")}))
