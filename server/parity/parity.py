"""Send the same scripted requests to the Python and the Go server and compare the answers.

    .venv/bin/python server/parity/parity.py http://127.0.0.1:PY http://127.0.0.1:GO PY_DATABASE_URL GO_DATABASE_URL

Both must run with ENVIRONMENT=dev and the default dev keys, each on its own empty, migrated database
(server/parity/run.sh sets that up). Status, headers and bodies must match once ids, times, tokens and keys are masked.
With PARITY_RECORD=<file> the script and Python's masked answers are also written there; `go test` replays them
(internal/httpapi/replay_test.go), so the Go tests don't need the Python server.
Afterwards every table of the two databases is compared, and each server's session is tried on the other one.
"""
import http.client
import itertools
import json
import os
import re
import sys
from concurrent.futures import ThreadPoolExecutor
from urllib.parse import quote, urlsplit

import sqlalchemy as sa

HEADERS = ("content-type", "cache-control", "vary", "x-robots-tag", "strict-transport-security", "x-content-type-options",
           "x-frame-options", "content-security-policy", "clear-site-data", "retry-after", "allow", "location",
           "www-authenticate", "content-encoding", "x-total-count", "content-disposition")
MASKS = [
    (re.compile(r"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d{6})?"), "<time>"),
    (re.compile(r"pp_sk_[0-9a-f]{64}"), "<key>"),
    (re.compile(r"pp_sk_[0-9a-f]{8}"), "<prefix>"),
    (re.compile(r"eyJ[\w-]+\.[\w-]+\.[\w-]+"), "<jwt>"),
    (re.compile(r"expires=[^;]+"), "expires=<time>"),
    (re.compile(r'"(token|temporary_password)":"[\w-]{16,}"'), r'"\1":"<random>"'),
    (re.compile(r"/invite/[\w-]{43}"), "/invite/<random>"),
    (re.compile(r'("slug":"[a-z0-9-]*-)[0-9a-f]{4}"'), r'\1<random>"'),
]


class Side:
    def __init__(self, name, url, db):
        self.name, self.host = name, urlsplit(url).netloc
        self.vars = {"host": self.host, "root": os.environ["ROOT_MANAGEMENT_KEY"]}
        self.db = sa.create_engine(db)

    def fill(self, s):
        return re.sub(r"\{\{(\w+)\}\}", lambda m: self.vars[m[1]], s)

    def send(self, method, path, body=None, headers=None, save=None):
        if method == "SQL":  # sets up what no ported route can do yet
            with self.db.begin() as c:
                c.execute(sa.text(self.fill(path)))
            return {"status": 0, "headers": {}, "body": ""}
        c = http.client.HTTPConnection(self.host, timeout=30)
        h = {k: self.fill(v) for k, v in (headers or {}).items()}
        if isinstance(body, (dict, list)):
            body = json.dumps(body)
        if isinstance(body, str):
            body = self.fill(body).encode()
        if body is not None:
            h.setdefault("Content-Type", "application/json")
        c.request(method, self.fill(path), body=body, headers=h)
        r = c.getresponse()
        raw = r.read()
        c.close()
        got = {k: v for k, v in ((k.lower(), v) for k, v in r.getheaders()) if k in HEADERS}
        cookie = r.getheader("set-cookie")
        if save:
            if save.startswith("cookie:") and cookie:
                self.vars[save[7:]] = cookie.split(";")[0]
            elif save.startswith("etag:"):
                self.vars[save[5:]] = r.getheader("etag") or "none"
            elif save.startswith("json:") and r.status < 300:  # json:<variable>:<field>
                _, var, field = save.split(":")
                self.vars[var] = str(json.loads(raw)[field])
            elif save.startswith("first:") and r.status < 300:  # first:<variable>: the id of a list's first entry
                self.vars[save[6:]] = str(json.loads(raw)[0]["id"])
            elif save.startswith("key:") and r.status == 201:
                self.vars[save[4:]] = json.loads(raw)["key"]
                self.vars[save[4:] + "_id"] = str(json.loads(raw)["id"])
        if path == "/admin/suspensions" and r.status == 200 and self.db.dialect.name == "mysql":
            # newest first, and MySQL keeps whole seconds: the order within one is a coin toss on both servers
            raw = json.dumps(sorted(json.loads(raw), key=lambda e: (e["type"], e["id"])), ensure_ascii=False).encode()
        text = raw.decode("utf-8", "backslashreplace")
        if cookie:
            got["set-cookie"] = "; ".join(sorted(p.strip().lower() if i else p for i, p in enumerate(mask(cookie).split(";"))))
        return {"status": r.status, "headers": got, "body": mask(text)}


def mask(s):
    for rx, to in MASKS:
        s = rx.sub(to, s)
    return s


PW = "not-the-password"
A = {"Cookie": "{{admin}}"}
ADMIN = {"email": "admin@example.com", "password": PW}


def steps():
    """(name, method, path, body, headers, save)"""
    def reg(email, **kw):
        return {"email": email, "password": PW, "accept_terms": True, **kw}

    yield "healthz", "GET", "/healthz", None, None, None
    yield "robots", "GET", "/robots.txt", None, None, None
    yield "me, logged out", "GET", "/auth/me", None, None, None
    # signups are throttled per address, so each case comes from its own
    n = 0

    def ip():
        nonlocal n
        n += 1
        return {"X-Forwarded-For": f"10.0.{n // 250}.{n % 250 + 1}"}
    yield "first signup", "POST", "/auth/register", reg("Admin@Example.com"), ip(), "cookie:admin"
    yield "second signup", "POST", "/auth/register", reg("two@example.com"), ip(), "cookie:two"
    yield "duplicate signup", "POST", "/auth/register", reg("two@example.com"), ip(), "cookie:ghost"
    yield "duplicate's cookie", "GET", "/auth/me", None, {"Cookie": "{{ghost}}"}, None
    for i, body in enumerate([
        {}, [], "null", "", "[1]", '"text"', "12", "{", "{'a':1}", '{"email":"x@example.com",}', '{"a":1} x', "nul", '{"a":NaN}', b"\xff\xfe{", b'{"a":"\xff"}',
        reg("nope"), reg("a@b"), reg("x@localhost"), reg("Bob <bob@example.com>"), reg("x@example.com", extra=1),
        reg("x@example.com", accept_terms=False), reg("x@example.com", accept_terms="no"), reg("x@example.com", accept_terms="maybe"),
        reg("x@example.com", accept_terms=2), reg("x@example.com", accept_terms=None), reg("x@example.com", accept_terms=1.5),
        {"email": 5, "password": "short", "accept_terms": True}, {"email": None, "password": None, "accept_terms": []},
        {"email": "x@example.com", "password": "p" * 257, "accept_terms": True}, {"email": "x@example.com"},
        '{"email":"x@example.com","password":"\\ud800","accept_terms":true,"z":{"b":[1,2.50,1e400]}}',
    ]):
        yield f"register, bad body {i}", "POST", "/auth/register", body, ip(), None
    yield "register, not declared JSON", "POST", "/auth/register", json.dumps(reg("x@example.com")), {"Content-Type": "text/plain", **ip()}, None
    yield "register, vendor JSON", "POST", "/auth/register", json.dumps(reg("vendor@example.com")), {"Content-Type": "application/vnd.x+json", **ip()}, None

    yield "login", "POST", "/auth/login", ADMIN, None, "cookie:admin"
    yield "login, other case", "POST", "/auth/login", {**ADMIN, "email": "ADMIN@EXAMPLE.COM"}, None, None
    yield "login, wrong password", "POST", "/auth/login", {**ADMIN, "password": "x"}, None, None
    yield "login, no account", "POST", "/auth/login", {**ADMIN, "email": "none@example.com"}, None, None
    yield "login, bad body", "POST", "/auth/login", {"email": "x"}, None, None
    yield "me", "GET", "/auth/me", None, A, "etag:tag"
    yield "me, unchanged", "GET", "/auth/me", None, {**A, "If-None-Match": "{{tag}}"}, None
    yield "me, tag in a list", "GET", "/auth/me", None, {**A, "If-None-Match": '"x", {{tag}}'}, None
    yield "me, star", "GET", "/auth/me", None, {**A, "If-None-Match": "*"}, None
    yield "me, other tag", "GET", "/auth/me", None, {**A, "If-None-Match": '"x"'}, None
    yield "me, pending", "GET", "/auth/me", None, {"Cookie": "{{two}}"}, None
    yield "me, broken cookie", "GET", "/auth/me", None, {"Cookie": "session=abc"}, None
    yield "me, last cookie wins", "GET", "/auth/me", None, {"Cookie": "session=abc; {{admin}}"}, None
    yield "me, last cookie broken", "GET", "/auth/me", None, {"Cookie": "{{admin}}; session=abc"}, None

    for body in [{}, {"theme": "light"}, {"theme": "pink"}, {"theme": None}, {"theme": 5}, {"timezone": "America/New_York"}, {"timezone": "Mars/Base"},
                 {"timezone": ""}, {"timezone": None}, {"onboarding_dismissed": True}, {"onboarding_dismissed": None}, {"onboarding_dismissed": "x"},
                 {"timezone": "Mars", "theme": "pink", "b": 1, "a": 2}, {"theme": "dark", "timezone": "UTC", "onboarding_dismissed": 0}, None, "[]"]:
        yield f"patch me {body}", "PATCH", "/auth/me", body, A, None
    yield "patch me, logged out, broken JSON", "PATCH", "/auth/me", "{", None, None
    yield "patch me, logged out, bad field", "PATCH", "/auth/me", {"x": 1}, None, None

    for h in [{"Origin": "https://evil.example"}, {"Origin": "null"}, {"Origin": "http://{{host}}"}, {"Sec-Fetch-Site": "same-site"},
              {"Sec-Fetch-Site": "same-origin"}, {"Sec-Fetch-Site": "none"}, {"Origin": "http://{{host}}", "Sec-Fetch-Site": "cross-site"}]:
        yield f"csrf {h}", "PATCH", "/auth/me", {}, {**A, **h}, None

    for i, body in enumerate([None, {}, {"name": " ci "}, {"name": ""}, {"name": None}, {"name": "x" * 65}, {"name": "a\u200bb"}, {"name": "é☃"}, {"name": 5},
                              {"scope": "read"}, {"scope": "write"}, {"scope": None}, {"name": "x", "expires": 1}, "[]", "null"]):
        save = {1: "key:full", 9: "key:read"}.get(i)
        yield f"create key {i}", "POST", "/api/keys", body, A, save
    K, R = {"Authorization": "Bearer {{full}}"}, {"Authorization": "Bearer {{read}}"}
    yield "create key, pending account", "POST", "/api/keys", {}, {"Cookie": "{{two}}"}, None
    yield "create key with a key", "POST", "/api/keys", {}, K, None
    yield "keys with a key", "GET", "/api/keys", None, K, None
    yield "me with a key", "GET", "/auth/me", None, K, None
    yield "patch me with a read key", "PATCH", "/auth/me", {}, R, None
    yield "me with a read key", "GET", "/auth/me", None, R, None
    yield "lowercase bearer", "GET", "/auth/me", None, {"Authorization": "bearer {{full}}"}, None
    yield "unknown key", "GET", "/auth/me", None, {"Authorization": "Bearer nope"}, None
    yield "keys", "GET", "/api/keys", None, A, None
    for i in ["{{full_id}}", "{{full_id}}", "99999", "x", "1.5", "99999999999999999999999"]:
        yield f"revoke {i}", "DELETE", f"/api/keys/{i}", None, A, None
    yield "revoked key", "GET", "/auth/me", None, K, None
    yield "keys after revoking", "GET", "/api/keys", None, A, None

    for body in [{}, {"current_password": "x", "new_password": "not-the-password-2"}, {"current_password": PW, "new_password": PW},
                 {"current_password": PW, "new_password": "short"}, {"current_password": PW, "new_password": "not-the-password-2"}]:
        yield "change password", "POST", "/auth/change-password", body, A, None
    yield "login, old password", "POST", "/auth/login", ADMIN, None, None
    yield "login, new password", "POST", "/auth/login", {**ADMIN, "password": "not-the-password-2"}, None, "cookie:admin"
    yield "logout", "POST", "/auth/logout", None, A, None
    yield "logout, no session", "POST", "/auth/logout", None, None, None

    for m, p in [("GET", "/auth/nope"), ("GET", "/api/nope"), ("PUT", "/auth/me"), ("DELETE", "/auth/me"), ("GET", "/auth/login"), ("POST", "/healthz"),
                 ("POST", "/nope"), ("PUT", "/api/keys/5"), ("GET", "/api/keys/"), ("GET", "/dashboard"), ("GET", "/"), ("GET", "/static/nope.js"),
                 ("GET", "/static/../app/config.py"), ("GET", "/static/%2e%2e/app/config.py"), ("GET", "/static/icon-32.png"), ("POST", "/static/icon-32.png")]:
        yield f"{m} {p}", m, p, None, None, None
    for h in [{"Accept": "text/html"}, {"Accept": "text/html", "Sec-Fetch-Mode": "cors"}, {"Accept": "*/*", "Sec-Fetch-Mode": "navigate"},
              {"Accept": "application/json, text/html", "Sec-Fetch-Mode": "navigate"}]:
        yield f"navigation {h}", "GET", "/auth/me", None, h, None
    for host in ["nothing.picopaas.xyz", "PLATFORM.picopaas.xyz", "a.b.picopaas.xyz", "picopaas.xyz:8000"]:
        for m, p in [("GET", "/auth/me?x=1&y=%2F"), ("POST", "/auth/login"), ("GET", "/healthz"), ("GET", "/robots.txt"), ("GET", "/static/icon-32.png")]:
            if host.startswith("picopaas") and p == "/robots.txt":
                continue  # the apex's public pages aren't ported yet
            yield f"host {host} {m} {p}", m, p, None, {"Host": host}, None


def team_steps():
    """Projects, members and invites. Users: 1 admin, 2 two (approved here), 3 vendor (approved here)."""
    B, C = {"Cookie": "{{two}}"}, {"Cookie": "{{three}}"}
    yield "login two", "POST", "/auth/login", {"email": "two@example.com", "password": PW}, None, "cookie:two"
    yield "login three", "POST", "/auth/login", {"email": "vendor@example.com", "password": PW}, None, "cookie:three"
    yield "bootstrap, pending", "GET", "/bootstrap", None, B, None
    yield "projects, pending", "GET", "/projects", None, B, None
    yield "approve", "SQL", "UPDATE users SET status = 'active'", None, None, None
    yield "bootstrap", "GET", "/bootstrap", None, A, None
    yield "projects", "GET", "/projects", None, A, "etag:ptag"
    yield "projects, unchanged", "GET", "/projects", None, {**A, "If-None-Match": "{{ptag}}"}, None
    for i, body in enumerate([None, "null", [], {}, {"name": ""}, {"name": "  "}, {"name": 5}, {"name": "x" * 81}, {"name": "x", "y": 1}, "{"]):
        yield f"create project, bad {i}", "POST", "/projects", body, A, None
    yield "create project", "POST", "/projects", {"name": "  Team Ünï #1  "}, A, "json:p:id"
    yield "create project, same name", "POST", "/projects", {"name": "team Ünï #1"}, A, None
    yield "create project, no slug letters", "POST", "/projects", {"name": "☃"}, A, "json:p2:id"
    for i in range(4):
        yield f"create project, up to the cap {i}", "POST", "/projects", {"name": f"More {i}"}, A, "json:last:id"
    yield "create project with a key", "POST", "/projects", {"name": "By key"}, {"Authorization": "Bearer {{read}}"}, None
    for who, h in [("owner", A), ("stranger", B), ("nobody", None)]:
        yield f"get project, {who}", "GET", "/projects/{{p}}", None, h, None
        yield f"rename, {who}", "PATCH", "/projects/{{p}}", {"name": "Renamed"}, h, None
        yield f"members, {who}", "GET", "/projects/{{p}}/members", None, h, None
        yield f"invites, {who}", "GET", "/projects/{{p}}/invites", None, h, None
    yield "rename to itself", "PATCH", "/projects/{{p}}", {"name": "renamed"}, A, None
    yield "rename to a taken name", "PATCH", "/projects/{{p}}", {"name": "MORE 1"}, A, None
    yield "rename, bad id and body", "PATCH", "/projects/x", {"name": ""}, A, None
    yield "rename, bad id, no body", "PATCH", "/projects/x", None, A, None
    for m, p, b in [("PATCH", "/projects/1", {"name": "Mine"}), ("DELETE", "/projects/1", None), ("POST", "/projects/1/leave", None),
                    ("POST", "/projects/1/invites", {}), ("GET", "/projects/1/invites", None), ("PATCH", "/projects/1/members/1", {"role": "member"})]:
        yield f"personal: {m} {p}", m, p, b, A, None

    for i, body in enumerate([None, {"role": "owner"}, {"email": "x"}, {"email": "a b@c.de"}, {"email": "a@b.c@d"}, {"email": "a@.b"}, {"email": "a@b."}, {"email": "a@b.."},
                              {"email": "x" * 250 + "@b.com"}, {"role": "boss"}, {"role": None}, {"email": 5, "role": 5, "z": 1}, {"email": "ADMIN@example.com"}]):
        yield f"invite, bad {i}", "POST", "/projects/{{p}}/invites", body, A, None
    yield "invite, link", "POST", "/projects/{{p}}/invites", {}, A, "json:link:token"
    yield "invite, blank email", "POST", "/projects/{{p}}/invites", {"email": "  "}, A, "json:link2:token"
    yield "invite, bound", "POST", "/projects/{{p}}/invites", {"email": " Two@Example.com ", "role": "owner"}, A, "json:bound:token"
    yield "invite, to revoke", "POST", "/projects/{{p}}/invites", {}, A, "json:gone:token"
    yield "invites", "GET", "/projects/{{p}}/invites", None, A, None
    yield "invite with a key", "POST", "/projects/{{p}}/invites", {}, {"Authorization": "Bearer {{read}}"}, None
    for i in ["4", "4", "999", "x"]:
        yield f"revoke invite {i}", "DELETE", "/projects/{{p}}/invites/" + i, None, A, None
    yield "revoke, two bad ids", "DELETE", "/projects/a/invites/b", None, A, None
    yield "accept, unknown", "POST", "/invites/nope/accept", None, B, None
    yield "accept, revoked", "POST", "/invites/{{gone}}/accept", None, B, None
    yield "accept, someone else's", "POST", "/invites/{{bound}}/accept", None, C, None
    yield "accept, logged out", "POST", "/invites/{{bound}}/accept", None, None, None
    yield "accept, already in", "POST", "/invites/{{link}}/accept", None, A, None
    yield "accept, bound", "POST", "/invites/{{bound}}/accept", None, B, None
    yield "accept, link", "POST", "/invites/{{link}}/accept", None, C, None
    yield "accept, used", "POST", "/invites/{{link}}/accept", None, B, None
    yield "accept, already in 2", "POST", "/invites/{{link2}}/accept", None, B, None
    yield "expire", "SQL", "UPDATE project_invites SET expires_at = '2020-01-01 00:00:00' WHERE accepted_at IS NULL", None, None, None
    yield "accept, expired", "POST", "/invites/{{link2}}/accept", None, C, None
    yield "invites, none open", "GET", "/projects/{{p}}/invites", None, A, None

    yield "members", "GET", "/projects/{{p}}/members", None, C, None
    yield "as a member", "GET", "/projects/{{p}}", None, C, None
    yield "member renames", "PATCH", "/projects/{{p}}", {"name": "No"}, C, None
    yield "member lists invites", "GET", "/projects/{{p}}/invites", None, C, None
    yield "member removes the owner", "DELETE", "/projects/{{p}}/members/1", None, C, None
    for u, body in [("3", {"role": "boss"}), ("3", {}), ("x", {"role": 5}), ("99", {"role": "owner"}), ("3", {"role": "member"}), ("3", {"role": "owner"}),
                    ("3", {"role": "member"}), ("2", {"role": "member"}), ("1", {"role": "member"})]:
        yield f"role of {u}: {body}", "PATCH", "/projects/{{p}}/members/" + u, body, A, None
    yield "last owner leaves", "POST", "/projects/{{p}}/leave", None, A, None
    yield "last owner removes themselves", "DELETE", "/projects/{{p}}/members/1", None, A, None
    yield "suspend", "SQL", "UPDATE projects SET status = 'suspended', suspended_at = '2026-01-02 03:04:05', suspended_reason = ' spam ' WHERE name = 'Renamed' OR name = 'renamed'", None, None, None
    for who, h in [("owner", A), ("member", B)]:
        yield f"suspended, {who} reads", "GET", "/projects/{{p}}", None, h, None
        yield f"suspended, {who} renames", "PATCH", "/projects/{{p}}", {"name": "z"}, h, None
    yield "suspended, member leaves", "POST", "/projects/{{p}}/leave", None, B, None
    yield "suspended, owner removes", "DELETE", "/projects/{{p}}/members/3", None, A, None
    yield "restore", "SQL", "UPDATE projects SET status = 'active', suspended_reason = NULL, suspended_at = NULL", None, None, None
    yield "owner removes", "DELETE", "/projects/{{p}}/members/3", None, A, None
    yield "owner removes again", "DELETE", "/projects/{{p}}/members/3", None, A, None
    yield "members at the end", "GET", "/projects/{{p}}/members", None, A, None
    yield "delete project", "DELETE", "/projects/{{p2}}", None, A, None
    yield "delete project again", "DELETE", "/projects/{{p2}}", None, A, None
    yield "projects at the end", "GET", "/projects", None, A, None
    yield "own limits", "SQL", "UPDATE projects SET app_limit = 50 WHERE is_personal = false", None, None, None
    yield "projects with their own limit", "GET", "/projects", None, A, None


def account_steps():
    """Accounts, the kill switch, project oversight and the audit log. Every person here is new, so the later steps don't notice."""
    KEY, READ, C = {"Authorization": "Bearer {{oversight}}"}, {"Authorization": "Bearer {{read}}"}, {"Cookie": "{{two}}"}
    people = ["ann", "ben", "cat", "dan"]
    yield "a full admin key", "POST", "/api/keys", {}, A, "key:oversight"
    for i, u in enumerate(people):
        yield f"signup {u}", "POST", "/auth/register", {"email": f"{u}@example.com", "password": PW, "accept_terms": True}, {"X-Forwarded-For": f"10.66.0.{i}"}, "cookie:" + u
        yield f"who is {u}", "GET", "/auth/me", None, {"Cookie": "{{" + u + "}}"}, f"json:{u}_id:id"
    yield "users", "GET", "/admin/users", None, A, None

    # who may call what, on every route
    P, U = "/admin/projects/{{p}}", "/admin/users/{{ann_id}}"
    K = U + "/api-keys/1"
    for m, path, body in [("GET", "/admin/users", None), ("PATCH", U, {"app_limit": 2}), ("GET", U + "/api-keys", None), ("DELETE", K, None),
                          ("POST", K + "/disable", {"reason": "x"}), ("POST", K + "/enable", None), ("GET", "/admin/projects", None), ("PATCH", P, {"app_limit": 2}),
                          ("GET", P + "/features", None), ("PUT", P + "/features", {}), ("POST", P + "/unsuspend", None), ("GET", "/admin/suspensions", None),
                          ("GET", "/admin/audit?limit=1", None), ("GET", "/admin/audit/export", None), *(("POST", f"{U}/{a}", None) for a in
                          ("unsuspend", "restore-all", "promote", "demote", "reset-password")), ("POST", U + "/suspend-all?dry_run=1", None)]:
        for who, h in [("nobody", None), ("user", C), ("read key", READ), ("key", KEY)]:
            yield f"{who}: {m} {path}", m, path, body, h, None
    for path in ["/admin/users/999", "/admin/users/x", "/admin/users/99999999999"]:
        for m, tail, body in [("PATCH", "", {"app_limit": -1}), ("PATCH", "", {"app_limit": 1}), ("DELETE", "", None), ("POST", "/approve", None), ("POST", "/suspend", {"reason": "x"}),
                              ("POST", "/suspend", {}), ("POST", "/suspend-all?dry_run=x", {"reason": 5}), ("GET", "/api-keys", None), ("DELETE", "/api-keys/y", None), ("POST", "/api-keys/z/disable", None)]:
            yield f"no such user: {m} {path}{tail} {body}", m, path + tail, body, A, None

    # approve, reject, limits
    yield "suspend before approval", "POST", "/admin/users/{{dan_id}}/suspend", {"reason": "early"}, A, None
    yield "approve a suspended one", "POST", "/admin/users/{{dan_id}}/approve", None, A, None
    yield "unsuspend goes back to pending", "POST", "/admin/users/{{dan_id}}/unsuspend", None, A, None
    yield "promote a pending one", "POST", "/admin/users/{{dan_id}}/promote", None, A, None
    yield "reject", "POST", "/admin/users/{{dan_id}}/reject", None, A, None
    yield "reject again", "POST", "/admin/users/{{dan_id}}/reject", None, A, None
    yield "suspend a rejected one", "POST", "/admin/users/{{dan_id}}/suspend", {"reason": "x"}, A, None
    yield "suspend everything of a rejected one", "POST", "/admin/users/{{dan_id}}/suspend-all?dry_run=true", None, A, None
    yield "a personal project that went", "SQL", "UPDATE projects SET deleted_at = '2026-01-01 00:00:00' WHERE is_personal = true AND created_by = {{dan_id}}", None, None, None
    yield "and its membership", "SQL", "DELETE FROM project_members WHERE user_id = {{dan_id}}", None, None, None
    for u in ["dan", "ann", "ann", "ben", "cat"]:
        yield f"approve {u}", "POST", f"/admin/users/{{{{{u}_id}}}}/approve", None, A, None
    for i, body in enumerate([None, {}, {"app_limit": None}, {"app_limit": "3"}, {"app_limit": "3.0"}, {"app_limit": 3.0}, {"app_limit": 3.5}, {"app_limit": True}, {"app_limit": []}, {"app_limit": "x"},
                              {"app_limit": ""}, {"app_limit": 10**30}, {"app_limit": -10**30}, {"app_limit": 1e300}, {"app_limit": "9" * 5000}, {"app_limit": 6}, {"app_limit": 4, "x": 1}, {"app_limit": 4}, {"app_limit": 0}, "[]"]):
        yield f"user limit {i}", "PATCH", U, body, A, None
        yield f"project limit {i}", "PATCH", P, body, A, None
    yield "admin's limit", "PATCH", "/admin/users/1", {"app_limit": 9}, A, None
    yield "admin's limit, too high", "PATCH", "/admin/users/1", {"app_limit": 11}, A, None
    yield "personal project's limit", "PATCH", "/admin/projects/1", {"app_limit": 1}, A, None
    yield "limits back", "SQL", "UPDATE users SET app_limit = 5 WHERE id = 1 OR id = {{ann_id}}", None, None, None

    # features
    for i, body in enumerate([None, {}, {"kaisen_uploads": True}, {"kaisen_web_search": False, "kaisen_browser_errors": "yes"}, {"kaisen_web_search": None, "kaisen_uploads": None}, {"kaisen_uploads": 2, "x": 1}]):
        yield f"features {i}", "PUT", P + "/features", body, A, None
        yield f"features {i}, read back", "GET", P + "/features", None, KEY, None
    for path in ["/admin/projects/999", "/admin/projects/x"]:
        for m, tail, body in [("GET", "/features", None), ("PUT", "/features", {"x": 1}), ("PUT", "/features", {}), ("PATCH", "", {}), ("POST", "/suspend", {"reason": "x"}), ("POST", "/unsuspend", None)]:
            yield f"no such project: {m} {path}{tail} {body}", m, path + tail, body, A, None

    # ann owns a team with ben, the admin co-owns another one of hers, and there are apps everywhere
    ann, ben = {"Cookie": "{{ann}}"}, {"Cookie": "{{ben}}"}
    yield "ann's projects", "GET", "/projects", None, ann, "first:ann_project"
    yield "ann's team", "POST", "/projects", {"name": "Ann_100%|\\Team"}, ann, "json:team:id"
    yield "ann's shared team", "POST", "/projects", {"name": "With the admin"}, ann, "json:shared:id"
    yield "ben joins", "SQL", "INSERT INTO project_members (project_id, user_id, role, added_at) VALUES ({{team}}, {{ben_id}}, 'member', '2026-01-01 00:00:00')", None, None, None
    yield "the admin co-owns", "SQL", "INSERT INTO project_members (project_id, user_id, role, added_at) VALUES ({{shared}}, 1, 'owner', '2026-01-01 00:00:00')", None, None, None

    def app(name, owner, project, status="'running'"):
        return (f"app {name}", "SQL", "INSERT INTO apps (owner_id, project_id, name, hostname, image, port, want_db, want_storage, status, error_count, created_at) "
                f"VALUES ({owner}, {project}, '{name}', '{name}-parity', 'x', 80, false, false, {status}, 3, '2026-01-01 00:00:00')", None, None, None)

    def personal(u):
        return f"(SELECT id FROM projects WHERE slug = 'personal-{{{{{u}_id}}}}')"
    for a in [("own", "{{ann_id}}", personal("ann")), ("own-stopped", "{{ann_id}}", personal("ann")), ("legacy", "{{ann_id}}", "NULL"), ("team", "{{ben_id}}", "{{team}}"),
              ("shared", "{{ann_id}}", "{{shared}}"), ("bens", "{{ben_id}}", personal("ben"))]:
        yield app(*a)
    yield "one is stopped on its own", "SQL", ("UPDATE apps SET status = 'suspended', suspended_via = 'admin', suspended_reason = 'mining', suspended_by = 1, "
                                               "suspended_at = '2026-02-01 00:00:00' WHERE name = 'own-stopped'"), None, None, None
    for name, events, enabled in [("on", '["app_suspended", "oom"]', "true"), ("off", '["app_suspended"]', "false"), ("other", '["oom"]', "true")]:
        yield f"channel {name}", "SQL", ("INSERT INTO notification_channels (app_id, kind, name, url_encrypted, url_host, events, enabled, created_at) VALUES "
                                         f"((SELECT id FROM apps WHERE name = 'team'), 'webhook', '{name}', 'x', 'example.com', '{events}', {enabled}, '2026-01-01 00:00:00')"), None, None, None
    yield "a build", "SQL", ("INSERT INTO kaisen_builds (project_id, created_by, name, slug, brief, status, created_at) "
                             "VALUES ({{team}}, {{ben_id}}, 'b', 'b-parity', 'x', 'building', '2026-01-01 00:00:00')"), None, None, None
    for st in ["running", "queued", "done"]:
        yield f"a run {st}", "SQL", ("INSERT INTO kaisen_runs (build_id, status, kind, messages, cost_usd, created_at) "
                                     f"VALUES ((SELECT id FROM kaisen_builds WHERE slug = 'b-parity'), '{st}', 'build', '[]', 0, '2026-01-01 00:00:00')"), None, None, None
    yield "ann's key", "POST", "/api/keys", {"name": "ci"}, ann, "key:annkey"
    yield "ann's second key", "POST", "/api/keys", {"scope": "read"}, ann, "key:annread"
    yield "ann's third key", "POST", "/api/keys", {}, ann, "key:anngone"
    ANN = {"Authorization": "Bearer {{annkey}}"}

    # projects, searched and paged
    for q in ["", "?", "?q=", "?q=ann", "?q=ANN@", "?q=%25", "?q=100%25|", "?q=_", "?q=%5C", "?q=team&limit=1", "?limit=2&offset=1", "?limit=0", "?limit=101", "?limit=x&offset=-1", "?limit=&q=" + "x" * 101,
              "?include_personal=true&limit=100", "?include_personal=0", "?include_personal=maybe", "?offset=1000", "?q=a&q=with", "?q=+with%20the+", "?other=1", "?q=%ff%zz", "?limit=1_0"]:
        yield f"projects{q[:40]}", "GET", "/admin/projects" + q, None, A, None

    # suspending with a session
    for i, body in enumerate([None, "null", {}, {"reason": ""}, {"reason": "   "}, {"reason": None}, {"reason": 5}, {"reason": "x" * 501}, {"reason": "a\u202eb"}, {"reason": "a\u0000b"}, {"reason": "x", "y": 1}, "[]"]):
        yield f"suspend, bad reason {i}", "POST", U + "/suspend", body, A, None
        yield f"suspend all, bad reason {i}", "POST", U + "/suspend-all", body, A, None
    yield "suspend the main admin", "POST", "/admin/users/1/suspend", {"reason": "x"}, A, None
    yield "delete the main admin", "DELETE", "/admin/users/1", None, A, None
    yield "demote the last admin", "POST", "/admin/users/1/demote", None, A, None
    yield "promote cat", "POST", "/admin/users/{{cat_id}}/promote", None, A, None
    yield "promote cat again", "POST", "/admin/users/{{cat_id}}/promote", None, A, None
    yield "suspend yourself, not the last", "POST", "/admin/users/1/suspend", {"reason": "x"}, A, None
    yield "delete another admin", "DELETE", "/admin/users/{{cat_id}}", None, A, None
    yield "key: suspend another admin", "POST", "/admin/users/{{cat_id}}/suspend", {"reason": "x"}, KEY, None
    yield "key: suspend yourself", "POST", "/admin/users/1/suspend", {"reason": "x"}, KEY, None
    yield "key: suspend an admin's project", "POST", "/admin/projects/1/suspend", {"reason": "x"}, KEY, None
    yield "key: suspend a co-owned project", "POST", "/admin/projects/{{shared}}/suspend", {"reason": "x"}, KEY, None
    yield "key: disable an admin's key", "POST", "/admin/users/1/api-keys/1/disable", {"reason": "x"}, KEY, None
    yield "demote cat", "POST", "/admin/users/{{cat_id}}/demote", None, A, None
    yield "demote cat again", "POST", "/admin/users/{{cat_id}}/demote", None, A, None
    yield "nothing suspended by us yet", "GET", "/admin/suspensions", None, A, None
    yield "suspend ann", "POST", U + "/suspend", {"reason": "  too \n much\ttraffic  "}, A, None
    yield "suspend ann again", "POST", U + "/suspend", {"reason": "new reason"}, A, None
    yield "ann is out", "GET", "/projects", None, ann, None
    yield "suspensions, ann", "GET", "/admin/suspensions", None, A, None
    yield "unsuspend ann", "POST", U + "/unsuspend", None, A, None
    yield "unsuspend ann again", "POST", U + "/unsuspend", None, A, None
    yield "restore nothing", "POST", U + "/restore-all", None, A, None

    # projects
    T = "/admin/projects/{{team}}"
    yield "unsuspend a live project", "POST", T + "/unsuspend", None, A, None
    yield "suspend team, no reason", "POST", T + "/suspend", None, A, None
    yield "suspend team", "POST", T + "/suspend", {"reason": "abuse"}, A, None
    yield "suspend team again", "POST", T + "/suspend", {"reason": "abuse"}, A, None
    yield "ben's view", "GET", "/projects/{{team}}", None, ben, None
    yield "suspensions, team", "GET", "/admin/suspensions", None, A, None
    yield "unsuspend team", "POST", T + "/unsuspend", None, A, None
    yield "suspend team again, throttled notice", "POST", T + "/suspend", {"reason": "abuse"}, A, None
    yield "unsuspend team again", "POST", T + "/unsuspend", None, A, None

    # keys
    KA = U + "/api-keys/{{annkey_id}}"
    yield "ann's keys", "GET", U + "/api-keys", None, KEY, None
    yield "enable a live key", "POST", KA + "/enable", None, A, None
    yield "disable, no reason", "POST", KA + "/disable", {}, A, None
    yield "disable", "POST", KA + "/disable", {"reason": "leaked"}, A, None
    yield "disable again", "POST", KA + "/disable", {"reason": "leaked"}, A, None
    yield "the disabled key", "GET", "/auth/me", None, ANN, None
    yield "suspensions, key", "GET", "/admin/suspensions", None, A, None
    yield "enable", "POST", KA + "/enable", None, A, None
    yield "the enabled key", "GET", "/projects", None, ANN, None
    yield "revoke", "DELETE", U + "/api-keys/{{anngone_id}}", None, A, None
    yield "revoke again", "DELETE", U + "/api-keys/{{anngone_id}}", None, A, None
    yield "disable a revoked key", "POST", U + "/api-keys/{{anngone_id}}/disable", {"reason": "x"}, A, None
    yield "someone else's key", "DELETE", "/admin/users/{{ben_id}}/api-keys/{{annkey_id}}", None, A, None

    # the kill switch
    yield "dry run", "POST", U + "/suspend-all?dry_run=true", None, A, None
    yield "dry run with a key", "POST", U + "/suspend-all?dry_run=1", {}, KEY, None
    yield "kill", "POST", U + "/suspend-all", {"reason": "compromised"}, A, None
    yield "kill again", "POST", U + "/suspend-all", {"reason": "again"}, A, None
    yield "suspensions, kill", "GET", "/admin/suspensions", None, A, None
    yield "users, kill", "GET", "/admin/users", None, A, None
    yield "ann's key is off", "GET", "/projects", None, ANN, None
    yield "restore", "POST", U + "/restore-all", None, A, None
    yield "restore again", "POST", U + "/restore-all", None, A, None
    yield "ann's key is on", "GET", "/projects", None, ANN, None
    yield "suspensions, restored", "GET", "/admin/suspensions", None, A, None

    # ann's account and then her project; the project's own suspension wins until it is lifted
    yield "ann's own project", "GET", "/projects/{{ann_project}}", None, ann, None
    yield "ann again", "POST", U + "/suspend", {"reason": "account"}, A, None
    for step, m, path, body in [("take over", "POST", "suspend", {"reason": "project"}), ("hand back", "POST", "unsuspend", None), ("not directly", "POST", "unsuspend", None),
                                ("take over again", "POST", "suspend", {"reason": "project"})]:
        yield f"personal: {step}", m, "/admin/projects/{{ann_project}}/" + path, body, A, None
    yield "unsuspend ann, project stays", "POST", U + "/unsuspend", None, A, None
    yield "personal: lift", "POST", "/admin/projects/{{ann_project}}/unsuspend", None, A, None

    # stops with a key: alerts and the hourly cap
    yield "key: suspend ben", "POST", "/admin/users/{{ben_id}}/suspend", {"reason": "k1"}, KEY, None
    yield "ben back", "POST", "/admin/users/{{ben_id}}/unsuspend", None, A, None
    yield "key: suspend team", "POST", T + "/suspend", {"reason": "k2"}, KEY, None
    yield "team back", "POST", T + "/unsuspend", None, A, None
    yield "key: disable ann's key", "POST", KA + "/disable", {"reason": "k3"}, KEY, None
    yield "ann's key back", "POST", KA + "/enable", None, A, None
    yield "key: kill ann, the admin's project stays", "POST", U + "/suspend-all", {"reason": "k4"}, KEY, None
    yield "ann back", "POST", U + "/restore-all", None, A, None
    yield "cap of 4", "PUT", "/admin/settings", {"settings": {"admin_key_stop_actions_per_hour": 4}}, A, None
    yield "key: over the cap", "POST", T + "/suspend", {"reason": "k5"}, KEY, None
    yield "cap of 0", "PUT", "/admin/settings", {"settings": {"admin_key_stop_actions_per_hour": 0}}, A, None
    yield "key: stops off", "POST", T + "/suspend", {"reason": "k6"}, KEY, None
    yield "cap back", "PUT", "/admin/settings", {"settings": {"admin_key_stop_actions_per_hour": None}}, A, None

    # leaving
    yield "reset ben's password", "POST", "/admin/users/{{ben_id}}/reset-password", None, A, "json:benpw:temporary_password"
    yield "ben logs in with it", "POST", "/auth/login", {"email": "ben@example.com", "password": "{{benpw}}"}, None, "cookie:ben"
    yield "delete ann, her team has an app", "DELETE", U, None, A, None
    yield "the team's app goes", "SQL", "UPDATE apps SET deleted_at = '2026-03-01 00:00:00' WHERE name = 'team'", None, None, None
    yield "delete ann", "DELETE", U, None, A, None
    yield "delete ann again", "DELETE", U, None, A, None
    yield "ann is gone", "GET", "/auth/me", None, ann, None
    for u in ["ben", "cat", "dan"]:
        yield f"delete {u}", "DELETE", f"/admin/users/{{{{{u}_id}}}}", None, A, None
    yield "users afterwards", "GET", "/admin/users", None, A, None
    yield "the shared team", "POST", "/projects/{{shared}}/leave", None, A, None
    yield "drop the shared team", "DELETE", "/projects/{{shared}}", None, A, None

    # the audit log
    for q in ["", "?limit=3", "?limit=1000", "?limit=0", "?limit=1001", "?limit=x"]:
        yield f"audit{q}", "GET", "/admin/audit" + q, None, A, None
    yield "awkward audit rows", "SQL", ("INSERT INTO audit_log (at, actor_email, action, detail) VALUES ('2026-01-01 00:00:00', '=cmd()', 'a,b', 'say \"hi\"'), "
                                        "('2026-01-01 00:00:00', '-x', 'é☃', NULL), ('2026-01-01 00:00:00', NULL, '@a', 'two\nlines')"), None, None, None
    for q in ["", "?format=csv", "?format=json", "?format=xml", "?format="]:
        yield f"audit export{q}", "GET", "/admin/audit/export" + q, None, A, None


HOSTILE = ["' OR '1'='1", "' OR 1=1 -- ", '" OR ""="', "'; DROP TABLE api_keys; -- ", "' UNION SELECT password_hash FROM users -- ", "\\", "\\' OR 1=1 -- ", "?", "$1", "`", "%", "|", "/*"]


def hostile_steps():
    """Text that would hurt inside a query: both servers keep it as text and answer the same."""
    E = {"Cookie": "{{eve}}"}  # a new account, which has no projects yet: there's a cap
    yield "signup eve", "POST", "/auth/register", {"email": "eve@example.com", "password": PW, "accept_terms": True}, {"X-Forwarded-For": "10.67.0.1"}, "cookie:eve"
    yield "eve is approved", "SQL", "UPDATE users SET status = 'active' WHERE email = 'eve@example.com'", None, None, None
    for p in HOSTILE:
        q = quote(p, safe="")
        yield f"hostile project {p}", "POST", "/projects", {"name": p}, E, "json:hostile:id"
        yield f"hostile search {p}", "GET", "/admin/projects?q=" + q, None, A, None
        yield f"hostile project {p}, gone", "DELETE", "/projects/{{hostile}}", None, E, None
        yield f"hostile key {p}", "POST", "/api/keys", {"name": p, "scope": "read"}, A, "key:hostile"
        yield f"hostile key {p}, gone", "DELETE", "/api/keys/{{hostile_id}}", None, A, None
        yield f"hostile reason {p}", "POST", "/admin/projects/{{p}}/suspend", {"reason": p}, A, None
        yield f"hostile reason {p}, undone", "POST", "/admin/projects/{{p}}/unsuspend", None, A, None
        yield f"hostile login {p}", "POST", "/auth/login", {"email": "admin@example.com", "password": p}, {"X-Forwarded-For": p}, None
        yield f"hostile bearer {p}", "GET", "/projects", None, {"Authorization": "Bearer " + p, "X-Forwarded-For": "10.4.4.4"}, None
        yield f"hostile token {p}", "POST", f"/invites/{q}/accept", None, A, None
        yield f"hostile id {p}", "GET", f"/projects/{q}", None, A, None
        yield f"hostile limit {p}", "GET", "/admin/audit?limit=" + q, None, A, None
    yield "hostile project ' NUL", "POST", "/projects", {"name": "a\0b"}, E, None
    yield "hostile search ' NUL", "GET", "/admin/projects?q=a%00b", None, A, None


def admin_steps():
    """Settings, banner and the break-glass reset."""
    B, KEY = {"Cookie": "{{two}}"}, {"Authorization": "Bearer {{adminkey}}"}
    yield "a full key", "POST", "/api/keys", {}, A, "key:adminkey"
    good = {"enabled": True, "level": "info", "title": "Heads up", "text": "Maintenance at 5 p.m."}
    for path, body in [("/admin/settings", {"settings": {"max_replicas": 4}}), ("/admin/banner", good)]:
        for who, h in [("nobody", None), ("user", B), ("key", KEY), ("read key", {"Authorization": "Bearer {{read}}"}), ("admin", A)]:
            yield f"GET {path}, {who}", "GET", path, None, h, None
            yield f"PUT {path}, {who}", "PUT", path, body, h, None
    for i, body in enumerate([None, {}, {"settings": None}, {"settings": []}, {"settings": {}}, {"settings": {}, "x": 1}, {"settings": {"nope": 1, "max_replicas": 0}},
                              {"settings": {"max_replicas": 21, "cpu_limit_max_m": 10**7}}, {"settings": {"cpu_limit_max_m": 10**30, "mem_limit_max_mi": -10**30}},
                              {"settings": {"max_replicas": "3", "holiday_snow": 1, "abuse_contact_email": 5, "volumes_max_total": True, "kaisen_enabled": "x"}},
                              {"settings": {"max_replicas": 5.0, "abuse_contact_email": "a b@c.de"}}, {"settings": {"abuse_contact_email": "x@y"}},
                              {"settings": {"default_cpu_limit_m": 1500, "default_app_limit": 90, "backup_max_bytes_per_app": 10**13}},
                              {"settings": {"cpu_limit_max_m": 100, "override_volume_max_gi": 1, "volume_max_gi": 2}},
                              {"settings": {"backup_override_max_bytes_per_app": 10**12}}, {"settings": {"max_apps_per_admin": 1}},
                              {"settings": {"abuse_contact_email": "abuse@example.com", "holiday_snow": False, "max_replicas": None}},
                              {"settings": {"max_apps_per_user": 40, "default_app_limit": 2}}, {"settings": {"max_apps_per_user": None, "default_app_limit": None}},
                              {"settings": {"abuse_contact_email": "", "volume_max_gi": 1}}]):
        yield f"settings {i}", "PUT", "/admin/settings", body, A, None
    yield "settings afterwards", "GET", "/admin/settings", None, A, None
    yield "me with new settings", "GET", "/auth/me", None, A, None
    yield "public banner", "GET", "/api/banner", None, None, None
    for i, extra in enumerate([{"level": "error"}, {"level": None}, {"enabled": None}, {"enabled": "yes"}, {"title": "x" * 81}, {"text": "x" * 256}, {"text": " "},
                               {"enabled": False, "text": ""}, {"title": "a\nb"}, {"title": "a\u202eb"}, {"title": "a\u200bb", "text": "\u2028x"}, {"title": 5, "zz": 1},
                               {"text": "see example.com"}, {"text": "see example.com."}, {"text": "e.g. this"}, {"text": "v1.2.3 is out"}, {"text": "a.b-c"}, {"text": "www. x"},
                               {"text": "awww.x"}, {"text": "mailto : x"}, {"text": "data: x"}, {"text": "data:x"}, {"text": "http://x"}, {"text": "_example.com"}, {"text": "éexample.com"},
                               {"text": "é.example.com"}, {"text": "(Example.COM)"}, {"text": "file.txt-"}, {"text": "a.bc-d e.fg"}, {"text": "Done.Next"}, {"text": "Emoji ☃️ 👍"},
                               {"abuse_contact": "x", "snow": True}, {"abuse_contact": None, "snow": None}, {"abuse_contact": 5, "snow": "x"}]):
        yield f"banner {i}", "PUT", "/admin/banner", {**good, **extra}, A, None
    for i, body in enumerate([None, {}, "[]"]):
        yield f"banner, no fields {i}", "PUT", "/admin/banner", body, A, None

    R = {"Authorization": "Bearer {{root}}"}
    yield "root, no key", "POST", "/root/admin-reset", "{", None, None
    yield "root, other scheme", "POST", "/root/admin-reset", {}, {"Authorization": "Basic {{root}}"}, None
    for i, body in enumerate([[], "null", {"email": 5}, {"x": 1}, {"email": "x" * 256}, {"email": "nobody@example.com"}, {"email": "two@example.com"}]):
        yield f"root, bad body {i}", "POST", "/root/admin-reset", body, R, None
    yield "root, wrong method", "GET", "/root/admin-reset", None, R, None
    yield "root, reset", "POST", "/root/admin-reset", None, {**R, "Authorization": "bearer {{root}}"}, "json:temp:temporary_password"
    yield "login with the temporary password", "POST", "/auth/login", {"email": "admin@example.com", "password": "{{temp}}"}, None, "cookie:admin"
    yield "second admin", "SQL", "UPDATE users SET role = 'platform_admin' WHERE id = 2", None, None, None
    yield "root, two admins", "POST", "/root/admin-reset", "  ", R, None
    yield "root, two admins, named", "POST", "/root/admin-reset", {"email": " TWO@example.com "}, R, None
    yield "no admin", "SQL", "UPDATE users SET role = 'user'", None, None, None
    yield "root, no admin", "POST", "/root/admin-reset", {}, R, None
    for i in range(5):
        yield f"root, flood {i}", "POST", "/root/admin-reset", None, {"Authorization": "Bearer nope"}, None
    yield "root, right key during a flood", "POST", "/root/admin-reset", {}, R, None


def flood_steps():
    def reg(email):
        return {"email": email, "password": PW, "accept_terms": True}
    far = {"X-Forwarded-For": "1.2.3.4, 10.9.9.9"}
    for i in range(12):
        yield f"signup flood {i}", "POST", "/auth/register", reg("nope@example.com" if i == 0 else "two@example.com"), far, None
    for i in range(12):
        yield f"login flood {i}", "POST", "/auth/login", {"email": "two@example.com", "password": "x"}, {"X-Forwarded-For": "10.8.8.8"}, None
    for i in range(33):
        yield f"invalid key flood {i}", "GET", "/auth/me", None, {"Authorization": "Bearer nope", "X-Forwarded-For": "10.7.7.7"}, None


# Garbage that makes the Python server crash with a 500. The Go server answers it properly instead: (python, go).
CRASHES = {
    "hostile project ' NUL": (500, 422), "hostile search ' NUL": (500, 422),  # PostgreSQL has no NUL in text; MySQL and SQLite do
    "register, bad body 12": (500, 400),  # NaN echoed in a 422
    "register, bad body 30": (500, 400),  # half a surrogate pair
    "revoke 99999999999999999999999": (500, 404),  # an id beyond 64 bits on SQLite or 32 on PostgreSQL; on MySQL Python answers 404 too
}


def near(a, b):
    """Retry-After counts down, so a second of drift between the two servers is fine."""
    try:
        return abs(int(a) - int(b)) <= 5
    except (TypeError, ValueError):
        return a == b


def compare(a, b):
    out = []
    if a["status"] != b["status"]:
        out.append(("status", a["status"], b["status"]))
    for h in sorted(a["headers"].keys() | b["headers"].keys()):
        x, y = a["headers"].get(h), b["headers"].get(h)
        if h == "vary":  # compression isn't ported yet, so the Go server doesn't vary on it
            x = x and ", ".join(p for p in x.split(", ") if p != "Accept-Encoding") or None
        if x != y and not (h == "retry-after" and near(x, y)):
            out.append((h, x, y))
    if a["body"] != b["body"]:
        out.append(("body", a["body"][:600], b["body"][:600]))
    return out


SECRET = {"password_hash", "hashed", "prefix", "token_hash", "slug"}  # random on each side


def rows(side, table):
    """A table's rows without what must differ: times, secrets, and ids of throttle rows."""
    with side.db.connect() as c:
        out = [{k: (("<time>" if hasattr(v, "year") or re.match(r"\d{4}-\d\d-\d\d \d\d:", str(v)) else mask(v) if isinstance(v, str) else v) if k not in SECRET else "<secret>")
                for k, v in r._mapping.items()} for r in c.execute(sa.select(sa.Table(table, sa.MetaData(), autoload_with=side.db)))]
    return sorted((json.dumps(r, default=str, sort_keys=True) for r in out if not str(r.get("key", "")).startswith("invalid-api-key:")))


def races(side):
    """Requests that arrive together (not on SQLite, which has one writer): a single-use invite admits one person, a project keeps an owner."""
    def together(*calls):
        with ThreadPoolExecutor(len(calls)) as ex:
            return sorted(r["status"] for r in ex.map(lambda c: side.send(*c), calls))

    out = []
    for i in range(6):
        ip = {"X-Forwarded-For": f"10.5.0.{i}"}
        two, three, admin = ({"Cookie": "{{" + u + "}}", **ip} for u in ("two", "three", "admin"))
        side.send("POST", "/projects", {"name": f"Race {i}"}, two, "json:race:id")
        side.send("POST", "/projects/{{race}}/invites", {}, two, "json:one:token")
        out.append(together(("POST", "/invites/{{one}}/accept", None, admin), ("POST", "/invites/{{one}}/accept", None, three)))
        for m in json.loads(side.send("GET", "/projects/{{race}}/members", None, two)["body"]):
            side.send("PATCH", f"/projects/{{{{race}}}}/members/{m['user_id']}", {"role": "owner"}, two)
        joined = admin if side.send("GET", "/projects/{{race}}", None, admin)["status"] == 200 else three
        out.append(together(("POST", "/projects/{{race}}/leave", None, two), ("POST", "/projects/{{race}}/leave", None, joined)))
        for h in (two, joined):
            side.send("DELETE", "/projects/{{race}}", None, h)
    # two administrators demote each other: one must stay
    for i in range(4):
        with side.db.begin() as c:
            c.execute(sa.text("UPDATE users SET role = 'platform_admin' WHERE id IN (1, 2)"))
        one, two = ({"Cookie": "{{" + u + "}}", "X-Forwarded-For": f"10.5.1.{i}"} for u in ("admin", "two"))
        out.append(together(("POST", "/admin/users/2/demote", None, one), ("POST", "/admin/users/1/demote", None, two)))
    return out


RECORDED = []


def record(name, method, path, body, headers, save, want):
    """Keep what a Go test can replay: no built frontend there, and no crashes to imitate."""
    if name in CRASHES or path.startswith("/static/") or "text/html" in want["headers"].get("content-type", ""):
        return
    if isinstance(body, (dict, list)):
        body = json.dumps(body)
    if isinstance(body, str):
        body = body.encode()
    RECORDED.append({"name": name, "method": method, "path": path, "body": body.decode("latin-1") if body is not None else None,
                     "headers": headers or {}, "save": save, "want": want})


def main():
    py, go = Side("python", sys.argv[1], sys.argv[3]), Side("go", sys.argv[2], sys.argv[4])
    total = bad = 0
    for name, method, path, body, headers, save in itertools.chain(steps(), team_steps(), account_steps(), hostile_steps(), admin_steps(), flood_steps()):
        want = py.send(method, path, body, headers, save)
        diff = compare(want, go.send(method, path, body, headers, save))
        record(name, method, path, body, headers, save, want)
        total += 1
        crash = CRASHES.get(name) or ((500, 404) if "/99999999999" in path else None)
        if diff and diff[0] == ("status", *(crash or ())):
            print(f"known: {name}: python {crash[0]}, go {crash[1]}")
        elif diff:
            bad += 1
            print(f"DIFF {name}: {method} {path}")
            for what, x, y in diff:
                print(f"   {what}\n     python {x!r}\n     go     {y!r}")
    tables = sa.inspect(py.db).get_table_names()
    for t in tables:
        a, b = rows(py, t), rows(go, t)
        total += 1
        if a != b:
            bad += 1
            print(f"DIFF table {t}: {len(a)} rows in python's, {len(b)} in go's")
            for x in [f"     python {r}" for r in a if r not in b][:5] + [f"     go     {r}" for r in b if r not in a][:5]:
                print(x)
    # both databases hold user 1, so a session made by one server must work on the other
    for a, b in ((py, go), (go, py)):
        total += 1
        r = b.send("GET", "/auth/me", headers={"Cookie": a.vars["admin"]})
        if r["status"] != 200:
            bad += 1
            print(f"DIFF {a.name}'s session on {b.name}: {r['status']}")
    if out := os.environ.get("PARITY_RECORD"):
        with open(out, "w", encoding="utf-8") as f:
            f.write("[\n" + ",\n".join(json.dumps(r) for r in RECORDED) + "\n]\n")
    if py.db.dialect.name != "sqlite":
        for s in (py, go):
            total += 1
            got = races(s)
            if got[:12] != [[200, 410], [204, 409]] * 6 or any(a != 200 or b not in (403, 409) for a, b in got[12:]):  # 403: the loser was no admin by then
                bad += 1
                print(f"DIFF races on {s.name}: {got}")
    print(f"{total - bad} of {total} checks match")
    return 1 if bad else 0


if __name__ == "__main__":
    sys.exit(main())
