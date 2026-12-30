"""Write server/testdata/*.json and schema.*.sql from the Python reference (run from the repo root):

    ENVIRONMENT=dev DATABASE_URL=sqlite:// .venv/bin/python server/tools/gen_golden.py

The Go tests compare against these files. Re-run after any change to app/ and read the diff: a new route, column or
setting in the diff is work the Go server still owes.

Crypto vectors are secret-shaped, so they are never written to the repo. The Go tests ask for them at run time:
`--crypto` prints tokens and hashes made by Python, `--check-crypto` reads ones made by Go on stdin and verifies them.
Their keys are derived from fixed labels, never real ones.
"""
import base64
import hashlib
import hmac
import ipaddress
import json
import os
import sys
from pathlib import Path

os.environ.setdefault("ENVIRONMENT", "dev")
os.environ.setdefault("DATABASE_URL", "sqlite://")
ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT))

import httpx  # noqa: E402
from cryptography.fernet import Fernet  # noqa: E402
from pydantic import EmailStr, TypeAdapter, ValidationError  # noqa: E402
from sqlalchemy.dialects import mysql, postgresql, sqlite  # noqa: E402
from sqlalchemy.schema import CreateIndex, CreateTable  # noqa: E402

from app import cloudflare_ips, config, env_refs, health_path, naming, notifications, platform_settings, schemas, security, spec, volumes  # noqa: E402
from app.db import Base  # noqa: E402
from app.main import app as api  # noqa: E402
from app.providers import registry as registry_client  # noqa: E402
from app.providers.registry import RegistryClient, RegistryError  # noqa: E402
from app.routers.templates import CATALOG  # noqa: E402

OUT = ROOT / "server" / "testdata"
GUARDS = ("get_current_user", "get_active_user", "require_session_auth", "require_session_user", "require_platform_admin",
          "require_admin_session", "require_admin_action", "require_admin_stop", "require_kaisen", "_require_root_key")


def dump(name, data):
    (OUT / name).write_text(json.dumps(data, indent=1, ensure_ascii=True) + "\n", encoding="utf-8")


def walk(routes):
    for r in routes:
        if hasattr(r, "methods") and hasattr(r, "path"):
            yield r
        elif hasattr(r, "original_router"):
            yield from walk(r.original_router.routes)
        elif hasattr(r, "routes"):
            yield from walk(r.routes or [])


def guards(dep):
    out = set()
    for d in dep.dependencies:
        name = getattr(d.call, "__name__", "")
        if name in GUARDS:
            out.add(name)
        out |= guards(d)
    return out


def routes():
    rows = []
    for r in walk(api.routes):
        for m in sorted((r.methods or set()) - {"HEAD", "OPTIONS"}):
            g = guards(r.dependant) if hasattr(r, "dependant") else set()
            rows.append({"method": m, "path": r.path, "guards": sorted(g), "status": getattr(r, "status_code", None) or 200})
    return sorted(rows, key=lambda x: (x["path"], x["method"]))


def schema(d):
    out = []
    for t in Base.metadata.sorted_tables:
        out.append(str(CreateTable(t).compile(dialect=d)).strip() + ";")
        out += [str(CreateIndex(i).compile(dialect=d)).strip() + ";" for i in sorted(t.indexes, key=lambda i: i.name)]
    return "\n".join(line.rstrip() for line in "\n".join(out).splitlines()) + "\n"


def key(label):
    return base64.urlsafe_b64encode(hashlib.sha256(label.encode()).digest()).decode()


def crypto():
    k1, k2 = key("golden-current"), key("golden-previous")
    return {
        "current_label": "golden-current", "previous_label": "golden-previous",
        "tokens": [{"label": lab, "plain": p, "token": Fernet(k).encrypt_at_time(p.encode(), 1700000000).decode()}
                   for lab, k in (("golden-current", k1), ("golden-previous", k2)) for p in ("", "hello", "p\u00e4ss \u2603" * 9)],
        "session": security.create_access_token(42), "session_user": 42,
        "derived_signing_key_sha256": hashlib.sha256(config.derive_secret_key(k1).encode()).hexdigest(),
        "bcrypt": [{"password": p, "hash": security.hash_password(p)} for p in ("not-the-password", "x" * 72 + "tail", "p\u00e4ss" * 20)],
    }


def check_crypto(doc):
    """Read values the Go code produced; raise unless Python accepts every one."""
    f = Fernet(key("golden-current"))
    for t in doc["tokens"]:
        assert f.decrypt(t["token"].encode()).decode() == t["plain"], "fernet"
    for b in doc["bcrypt"]:
        assert security.verify_password(b["password"], b["hash"]), "bcrypt"
        assert not security.verify_password("wrong-" + b["password"], b["hash"]), "bcrypt accepts a wrong password"
    assert security.decode_access_token(doc["session"]) == doc["session_user"], "session token"
    assert security.hash_api_key(doc["api_key"]) == doc["api_key_hash"], "api key hash"


def pyjson():
    cases = [None, True, 0, -5, 10**20, 1.0, 0.1, 1e16, 1e-7, 123456789.125, 1e22, 1e-5, 0.0001, -0.0, 2.5e-300, 1.7976931348623157e308, 2**63, -2**63 - 1, [1.0, [2], {"x": None}], "\ud7ff\uffff", "", "a\"\\/\b\f\n\r\t\x01\x7f", "<b>&\u2028\u00e9\U0001f600",
             [], {}, [1, "a", None], {"b": 1, "a": {"z": [], "\u00e9": 2, "B": False}}]
    return [{"value": c, "default": json.dumps(c), "sorted": json.dumps(c, sort_keys=True),
             "compact": json.dumps(c, separators=(",", ":"), ensure_ascii=False, sort_keys=True),
             "hmac": hmac.new(b"golden", json.dumps(c, sort_keys=True).encode(), hashlib.sha256).hexdigest()} for c in cases]


def json_errors():
    out = []
    for s in ("", " ", "{", "{\"a\"", "{\"a\":", "{\"a\":1,", "{\"a\":1,}", "[1,", "[1,]", "[1 2]", "{a:1}", "nul", "\"abc", "\"a\nb\"", "\"\\x\"",
              "\"\\u12\"", "1 2", "01", "-", "+1", "{\"a\":1 \"b\":2}", "\u00e9", "{} x", "[", "tru", "1.", "\"\\", "{\"a\" 1}", "[1,2", "\"\\u12G4\"", "\"\\ud83d\\u00\"", "-x", "1e", "{\"a\":[1,{\"b\":}]}", "tru e", "N", "Infinit", "{,}", "[,]"):
        try:
            json.loads(s)
        except json.JSONDecodeError as e:
            out.append({"doc": s, "msg": e.msg, "pos": e.pos})
    return out


def emails():
    ta = TypeAdapter(EmailStr)
    docs = ["", "a", "a@", "@b.com", "a@b", "Foo@EXAMPLE.Com", "J <a@b.com>", "<a@b.com>", "\"J K\" <a@b.com>", "a@b.test", "a@localhost",
            "a@x.local", "a..b@c.com", ".a@c.com", "a.@c.com", "a b@c.com", "\u00e9@b.com", "e\u0301@b.com", "a@b\u00fccher.de", "a@xn--bcher-kva.de",
            "\"a b\"@c.com", "a@-b.com", "a@b-.com", "a@b.-c.com", "a@b..com", "a@.b.com", "a@b.com.", "a@[1.2.3.4]", "x" * 300 + "@b.com",
            "a@" + "b" * 64 + ".com", "a@" + "b." * 130 + "com", " a@b.com ", "a@b.c1", "a@b.com\n", "INFO@b.com", "Abuse@b.com", "a@b_c.com",
            "a@b@c.com", "a@ab--c.com", "a,b@c.com", "a@b c.com", "a\u200b@b.com", "a+tag@b.co.uk", "o'brien@b.com", "a@b\uff0ecom", "a\uff20b.com",
            "J, K <a@b.com>", "a@\u4f8b\u3048.jp", "a@1.com", "x" * 65 + "@b.com", "x" * 2050, "J <a@b", "a<b@c.com>", "a\t@b.com",
            "\"a\\\"b\"@c.com", "\"ab\"c@d.com", "\"a\\\\b\" <a@b.com>", "\"unclosed@b.com", "\"a@b\"@c.com", "\"a\x01b\"@c.com", "a@[IPv6:::1]", "a@[nope]",
            "a@[1.2.3.4x]", "a@[x400:abc]", "a@[x:\u0001]", "a@[x:\u4e2d]", "A \"q <a@b.com>", "\"A B\" <a@b.com>", "A <ab.com>", "A <a@b.com", "A B. <a@b.com>", "a@" + "x." * 130 + "com",
            "a@" + "\u00fc." * 60 + "com", "a@b\u20ac c.com", "a@\u0378.com", "a@b\U000e0001.com", "a@b\ue000.com", "a@\ufdfa.com", "a@\u2100.com", "a\U000e0001\u0378@b.com", "\u212b@b.com",
            "a@b..com", "a@.b.com", "a@b.com.", "a@-b.com", "a@ab--c.com", "a@b.c1", "a\u0344" * 60 + "@b.com", "a" + "\ufb2c" * 40 + "@b.com", "\"\"@b.com", "a@\uff0e.com",
            "a@", "a@b.com>", "<a@b.com> x", "<a@b.com", "J. K <a@b.com>", "\u200bJ <a@b.com>", "x" * 250 + "@b.com", "\u00e9" * 125 + "@b.com",
            "\u00e9" * 200 + "@b.com", "x" * 60 + "@" + "b\u00fc" * 20 + "." + "b\u00fc" * 20 + "." + "c\u00fc" * 20 + "." + "d\u00fc" * 20 + "." + "e\u00fc" * 15 + ".com", "a@b\\c.com", "a@b'c.com", "a\\b@c.com", "a@b\u00a0c.com",
            "a\u00a0b@c.com", "a\U000e0001b@c.com", "\u0301a@b.com", "a@\u0301b.com", "a@xn--zzzzzz--.com", "a@b.xn--p1ai", "a@\u00df.de", "a@b\u3002com",
            "a\ufe6bb.com", "a<\u0338b@c.com", "a@b.onion", "a@test", "a@b.arpa", "WebMaster@b.com", "a@b.-com", "a@b.co-", "-a@b.com", "a-@b.com"]
    out = []
    for e in docs:
        try:
            out.append({"in": e, "out": ta.validate_python(e)})
        except ValidationError as exc:
            out.append({"in": e, "error": exc.errors()[0]["msg"]})
    return out


def settings():
    return {s.key: {"type": s.type, "default": s.default()} for s in platform_settings.REGISTRY}


def registry():
    """What the settings page shows and enforces. Defaults are not here: they depend on the environment."""
    return [{"key": s.key, "label": s.label, "description": s.description, "group": s.group, "type": s.type, "unit": s.unit,
             "min": s.min, "max": s.max, "max_reason": s.max_reason, "row": s.row, "row_label": s.row_label, "column": s.column,
             "ceiling_key": platform_settings.CEILING_OF.get(s.key),
             "default_key": platform_settings.PAIRS[s.key][0] if s.key in platform_settings.PAIRS else None}
            for s in platform_settings.REGISTRY]


SPEC = "apiVersion: picopaas/v1\nname: a\nimage: x\nport: 8080\n"


def specs():
    """Spec files and what Python reads in them. `known` says what Go does where the two differ."""
    s, sub = SPEC, SPEC.replace
    same = [
        "", "a", "- a", "{}", "---\n...\n", "1: 2\n", s, s + "1: 2\n", s + "true: 2\n", s + "-5: 2\n", s + "1.5: 2\n", s + "null: 2\n", s + "? [a]\n: 2\n", s + "? {a: b}\n: 2\n", s + "\"=\": 1", s + "=: 1",
        s + "env: {1: a}", s + "env: {true: a}", s + "env: {1.5: 1, null: b}", s + "env: {A: 1}", s + "env: {A: yes}", s + "env: {A: }", s + "env: {A: 2026-01-01, B: 1.5, C: [], D: {}, E: x}", s + "env: [a]", s + "env:",
        s + "env: {A: x, B: y, A: z}", s + "env: {'': x, a b: 'c d'}", s + "env: {A: \"tab\\there\\x41\\u00e9\\U0001f600\"}", s + "env:\n  A: |\n    one\n    two\n  B: >\n    one\n    two\n  C: 'it''s'\n  D: a b\n    c",
        s + "secrets:", s + "secrets: a", s + "secrets: [A, 1, B, null]", s + "secrets: [A, A]", s + "secrets: [B, A]", s + "env: {B: x, A: x}\nsecrets: [A, B]",
        s + "resources:", s + "resources: []", s + "resources: {x: 1, db: 1, 5: 5}", s + "resources: {volume: }", s + "resources: {volume: {}}", s + "resources: {volume: 5}", s + "resources: {volume: {sizeGi: 0}}", s + "resources: {volume: {sizeGi: 1000}}",
        s + "resources: {volume: {sizeGi: 1001}}", s + "resources: {volume: {sizeGi: }}", s + "resources: {volume: {mountPath: x}}", s + "resources: {volume: {mountPath: /" + "a" * 255 + "}}", s + "resources: {volume: {mountPath: //srv//x/./, sizeGi: 3}}", s + "resources: {volume: {mountPath: 5}}",
        s + "resources: {db: yes, storage: On, db_engine: pg}", s + "resources: {db: 'yes'}", s + "resources: {db_engine: x}", s + "resources: {db_engine: 1}", s + "resources: {db_engine: }", s + "resources: {cpuM: 1.0}", s + "resources: {cpuM: '1'}", s + "resources: {cpuM: true}",
        s + "resources: {cpuM: 0x10, memoryMi: 1:30, scratchMi: 010, storageMb: 1_0}", s + "resources: {cpuM: 0b11, memoryMi: -0x10, scratchMi: +5, storageMb: 1:2:3}", s + "resources: {cpuM: , memoryMi: ~, scratchMi: Null}",
        s + "resources: {cpuM: 08}", s + "resources: {cpuM: 0o10}", s + "resources: {cpuM: 1:60}", s + "resources: {cpuM: 1e3}", s + "resources: {cpuM: 1.}", s + "resources: {cpuM: .5}", s + "resources: {cpuM: .inf}", s + "resources: {cpuM: 1:30.5}", s + "resources: {cpuM: 0_}", s + "resources: {cpuM: -0}", s + "resources: {cpuM: +}",
        s + "healthCheck: {path: x}", s + "healthCheck: {path: ''}", s + "healthCheck: {path: 5, enabled: 5}", s + "healthCheck: {path: /a/../b}", s + "healthCheck: {timeoutSeconds: 0}", s + "healthCheck: {timeoutSeconds: 91}", s + "healthCheck: {timeoutSeconds: 90, enabled: on, path: /up}", s + "healthCheck: {timeoutSeconds: }", s + "healthCheck: {x: 1}",
        sub("8080", "80"), sub("8080", "1023"), sub("8080", "65536"), sub("8080", "'8080'"), sub("8080", "8080.0"), sub("8080", ""), sub("8080", "9" * 30), sub("name: a", "name: ''"), sub("name: a", "name: 5"), sub("name: a", "name: " + "\u00e9" * 255), sub("name: a", "name: " + "a" * 256), sub("image: x", "image: " + "a" * 513),
        sub("v1", "v2"), sub("picopaas/v1", "1"), s + "project: ''", s + "project: " + "a" * 81, s + "project:", s + "project: 5", s + "project: team", s + "allowSensitivePaths: true", s + "allowSensitivePaths: 1", s + "allowSensitivePaths:",
        "name: a\nname: b", s + "port: 9000", s + "Port: 1", "a: b: c", "a: 'x", 'a: "x', "a: 1\n b: 2", "key: - a", "a: &x 1\nb: *x", "a: *x", "a: &x 1", "a: !foo 1", "a: !!foo 1", "a: !!int x", "a: !!int [1]", "a: !!map x", "a: !!seq x", "a: 1\n---\nb: 2",
        "a: 2026-13-45", "a: 2026-02-29", "a: 0b_", "a: 0x_", "a: !!timestamp x", "a: !!bool x", "a: !!float x", "a: !!float 1", "a: =", "a: <<", "a: ! 5", s + "env: {A: ! 5}", s + "env: {A: !!str 5, B: !!null x}", s + "env: {A: !<tag:yaml.org,2002:str> 5}", "a: !!binary '%'", "a: !!set {x}", "a: 2026-1-2 3:04:05", "a: 2026-01-02T03:04:05.5Z", "a: 2026-01-02 25:00:00",
        "<<: {name: q, x: 1}\n" + s, "<<: 5", "<<: [{name: q}, {project: z, name: r}]\n" + sub("name: a\n", ""), "<<: [5]", "<<: {<<: {project: deep}}\n" + s, "a: \x07", "a: \x7f", "\ufeff" + s, "a: " + "[" * 300 + "]" * 300, "%YAML 1.1\n---\n" + s, "%YAML 2.0\n---\n" + s,
        "? a", "{a, b}", s + "# \u00e9 \u2603\n\n", s.replace("\n", "\r\n"), '"apiVersion": "picopaas/v1"\n"name": "a"\n\'image\': \'x\'\nport: 8080', "{apiVersion: picopaas/v1, name: a, image: x, port: 8080, env: {A: 'x y'}}", '{"apiVersion": "picopaas/v1", "name": "a", "image": "x", "port": 8080, "env": {"A": "\\"q\\""}}',
        s + "env:\n- A", s + "env: {A: x # no\n}", s + "name: a#b\n", s + "env: {A: 'http://x.example/?a=b&c=d'}", s + "env:\n  A: http://x.example/?a=b&c=d", s + "secrets:\n- A\n-  B\n", s + "env: {A: '" + "x" * 70000 + "'}", s + "# " + "\u00e9" * 32800]
    accepted = ["a: x\ty", s + "env: {A: http://x.example/?a=b&c=d}", s + "env: {A: x\ty}"]  # the Go library reads a newer YAML here
    refused = [
        "a: 1\n...\nfoo", "a: \x85b",         "a: [1", "a: [1\n", "a: {b: 1", "\tb: 1", "a: @x", "a: `x", "a: %x", "a: |\n  x\n y", "a: b\nc", "- a\nb: 1", "a: [1, , 2]", 'a: "x"y', 'a: "\\q"', "%FOO\n---\na: 1", "a:\n\tb: 1", s + "secrets: !!set {A}", "a: " + "[" * 20000, s + "2026-01-01: 2\n", s + 'env: {A: "\\ud800"}', "a: !!omap 5"]
    out = []
    for docs, known in ((same, ""), (refused, "refused"), (accepted, "accepted")):
        for d in docs:
            try:
                m = spec.parse_spec(d)
                res = {"out": {**m.model_dump(), "owner": {f: getattr(m.resources, f) for f in spec.SPEC_OWNER_FIELDS if f in m.resources.model_fields_set}}}
                res["out"]["env"] = [list(kv) for kv in m.env.items()]
            except spec.SpecError as e:
                res = {"error": str(e)}
            out.append({"in": d, "known": known, **res})
    return out


def rules():
    """Env vars, health check paths and mount paths: what is refused, and in which words."""
    def tried(fn, *a):
        try:
            return {"out": fn(*a)}
        except ValueError as e:
            return {"error": str(e)}
    r = "${{ app.url }}"
    keys = ["A", "_", "A1_B", "", "1A", "a", "A-B", "A\n", "\u00c9", "A B", "A'", 'A"', "A'\"", "\\", "\t\r\x00\x7f\u200b\u00e9\U0001f600\U000e0001\xa0"]
    values = ["", "x", "$", "${x}", "$ {{ db.url }}", "${{", "${{}}", "${{ }}", "${{ db.url }}", "${{db.url}}", "${{\u00a0\u2003db.url\x1c}}", "${{\u200bdb.url}}", "${{ DB.url }}", "${{ db.URL }}", "${{ db.nope }}", "${{ nope }}", "${{ db }}", "${{ db.url.x }}", "${{ db . url }}",
              "x${{ storage.bucket }}y${{ app.host }}z", "${{ storage.bucket }}", "${{ db.url", "${{ db.url }", "${{ ${{ db.url }} }}", "${{ db.url }}${{", r * 16, r * 17, "${{ db.ca_file }} ${{ x.y }}", "}} ${{ app.url }} {{"]
    health = ["", "/", "/healthz", "healthz", "/a b", "/a\n", "/\u00e9", "/a?b", "/a%20b", "/..", "/a/../b", "/a/%2e%2E/b", "/a/.%2e", "/a/...", "/..a", "/" + "a" * 254, "/" + "a" * 255, "/!$&()*+,;=:@~-_.", "/a'b", '/a"b', "/a#b", "//"]
    mounts = ["", "/", "//", "/data", " /data ", "data", "/data/", "//data//x", "/a/./b", "/a/../b", "/..", "/...", "/a b", "/a\tb", "/a:b", "/a,b", "/a'b", '/a"b', "/a\\b", "/\u00e9", "/a\u200bb", "/etc", "//etc", "/etc/x", "/etcx", "/etc/picopaas", "/etc/picopaas/x", "/etc/picopaasx", "/proc/1", "/usr",
              "/lib", "/lib64", "/lib6", "/libx", "/tmp", "/var", "/var/run", "/var/run/x", "/var/lib/x", "/run", "/dev/shm", "/" + "a" * 254, "/" + "a" * 255, "\u00a0/data", "/data\u3000", "/./etc"]
    return {"keys": [{"in": k, **tried(env_refs.validate_env_key, k)} for k in keys],
            "values": [{"in": v, "db": d, "storage": st, **tried(env_refs.validate_env_value, v, d, st)} for v in values for d, st in ((True, True), (False, True), (True, False))],
            "health": [{"in": h, **tried(health_path.validate_health_path, h)} for h in health],
            "mounts": [{"in": m, **tried(volumes.validate_mount_path, m)} for m in mounts]}


def addresses():
    """Which addresses the platform may connect to on a user's behalf: the ends of every special range and their neighbors."""
    nets = [*ipaddress._IPv4Constants._private_networks, *ipaddress._IPv4Constants._private_networks_exceptions, ipaddress._IPv4Constants._public_network,
            *ipaddress._IPv6Constants._private_networks, *ipaddress._IPv6Constants._private_networks_exceptions, *notifications._NON_PUBLIC_V6,
            *map(ipaddress.ip_network, ("224.0.0.0/4", "ff00::/8", "1.1.1.0/24", "2606:4700::/32", "::ffff:10.0.0.0/104", "::ffff:1.1.1.0/120"))]
    out = {}
    for n in nets:
        for a in (int(n[0]) - 1, int(n[0]), int(n[-1]), int(n[-1]) + 1):
            if 0 <= a < 1 << n.max_prefixlen:
                ip = type(n[0])(a)
                out[str(ip)] = notifications.is_public_ip(ip)
    return out


def registries():
    """Conversations with image registries and what Python's client makes of them. Go's test plays the same answers."""
    def enc(o):
        raw = o if isinstance(o, bytes) else json.dumps(o).encode()
        return raw, "sha256:" + hashlib.sha256(raw).hexdigest()

    cfg, cd = enc({"config": {"User": "10001"}})
    man, md = enc({"config": {"digest": cd}, "layers": [{"size": 10}, {"size": 20}]})
    other, od = enc({"config": {"digest": cd}, "layers": [{"size": 7}]})
    host, base = "https://reg.example.com", "https://reg.example.com/v2/a/b"
    index_type, bearer = "application/vnd.oci.image.index.v1+json", 'Bearer realm="https://auth.example.com/token",service="a service",scope="ignored"'

    def index(*entries):
        return {"manifests": [{"digest": d, "platform": {"os": o, "architecture": a}} for d, o, a in entries]}

    def plain(manifest, config=cfg, **more):
        raw, d = enc(manifest)
        return {host + "/v2/": [200], base + "/manifests/1": [200, {}, raw], base + "/manifests/" + d: [200, {}, raw], base + "/blobs/" + cd: [200, {}, config], **more}

    def text(s):
        return plain(s.replace("CFG", cd).encode())

    def user(u):
        c, d = enc({"config": u} if u is not ... else {})
        return {**plain({"config": {"digest": d}, "layers": [{"size": 1}]}), base + "/blobs/" + d: [200, {}, c]}

    entries = {base + "/manifests/" + md: [200, {}, man], base + "/manifests/" + od: [200, {}, other]}
    hub = "https://registry-1.docker.io/v2/"
    hubbed = {hub: [200], **{hub + r + "/manifests/" + v: [200, {}, man] for r, v in (("library/nginx", "latest"), ("library/nginx", "1.25"), ("me/app", "latest"))},
              **{hub + r + "/blobs/" + cd: [200, {}, cfg] for r in ("library/nginx", "me/app")}}
    ok = plain(man)
    ref = "reg.example.com/a/b:1"
    cases = [("plain", ref, ok), ("spaces around it", " " + ref + "\n", ok), ("by digest", f"reg.example.com/a/b@{md}", ok), ("no such tag", "reg.example.com/a/b:2", ok), ("no such host", "nope.example.com/a/b", ok)]
    cases += [(f"hub: {r}", r, hubbed) for r in ("nginx", "nginx:1.25", "docker.io/nginx", "index.docker.io/library/nginx", "me/app", "docker.io/me/app:latest", "registry.hub.docker.com/nginx", "localhost/nginx")]
    cases += [(f"no reference: {r!r}", r, ok) for r in ("", ":", "@", "reg.example.com/a/b:", "reg.example.com/a/b@", "reg.example.com/a/b@sha256:abc", "reg.example.com/", "reg.example.com/a/../b:1", "reg.example.com/a/b:1?x=1", "reg.example.com/a/b:1#x", "reg.example.com/a b:1", "reg.example.com/a/b:\u00e9")]
    with_token = {**ok, host + "/v2/": [401, {"www-authenticate": bearer}], "https://auth.example.com/token?scope=repository%3Aa%2Fb%3Apull&service=a+service": [200, {}, b'{"token": "t0k"}'], "needs": "Bearer t0k"}
    token_url = "https://auth.example.com/token?scope=repository%3Aa%2Fb%3Apull&service=a+service"
    cases += [("token", ref, with_token), ("access_token", ref, {**with_token, token_url: [200, {}, b'{"token": "", "access_token": "t0k"}']}), ("token refused", ref, {**with_token, token_url: [403]}), ("token is no JSON", ref, {**with_token, token_url: [200, {}, b"<html>"]}),
              ("token of another shape", ref, {**with_token, token_url: [200, {}, b"[]"]}), ("no realm", ref, {**ok, host + "/v2/": [401, {"www-authenticate": "Basic"}]}), ("plain realm", ref, {**ok, host + "/v2/": [401, {"www-authenticate": 'Bearer realm="http://auth.example.com/token"'}]}),
              ("registry is down", ref, {**ok, host + "/v2/": [500]}), ("manifest is private", ref, {**ok, base + "/manifests/1": [401]}), ("manifest fails", ref, {**ok, base + "/manifests/1": [500]}), ("config is missing", ref, {**ok, base + "/blobs/" + cd: [404]}),
              ("config is another", ref, {**ok, base + "/blobs/" + cd: [200, {}, cfg + b" "]}), ("header agrees", ref, {**ok, base + "/manifests/1": [200, {"docker-content-digest": md}, man]}), ("header disagrees", ref, {**ok, base + "/manifests/1": [200, {"docker-content-digest": od}, man]}),
              ("not what was asked for", f"reg.example.com/a/b@{od}", {**ok, base + "/manifests/" + od: [200, {}, man]})]
    amd, arm, odd, att = (md, "linux", "amd64"), (od, "linux", "arm64"), (od, "linux", "x86_64"), (od, "unknown", "unknown")
    for name, body, media in [("index", index(att, arm, amd), index_type), ("index by its fields", index(arm, amd), "text/plain"), ("index by mediaType", {"mediaType": index_type, **index(amd)}, ""), ("index without amd64", index(att, (md, "linux", "arm64")), index_type + "; charset=utf-8"),
                              ("only attestations", index((md, "unknown", "unknown"), att), index_type), ("another name for amd64", index(odd, amd), index_type), ("empty index", index(), index_type), ("index of nothing", {"manifests": None}, index_type), ("index without a list", {}, index_type),
                              ("entry without platform", {"manifests": [{"digest": md}]}, index_type), ("entry without digest", {"manifests": [{"platform": {"os": "linux", "architecture": "amd64"}}]}, index_type), ("entry is no object", {"manifests": [5]}, index_type)]:
        raw, d = enc(body)
        cases.append((name, ref, {**ok, **entries, base + "/manifests/1": [200, {"content-type": media}, raw]}))
        cases.append((name + ", by digest", f"reg.example.com/a/b@{d}", {**ok, **entries, base + "/manifests/" + d: [200, {"content-type": media}, raw]}))
    cases.append(("an index in an index", ref, {**ok, base + "/manifests/1": [200, {}, enc(index(amd))[0]], base + "/manifests/" + md: [200, {}, enc(index(amd))[0]]}))
    for lay in ('[{"size":0}]', "[{}]", "[]", '[{"size":-5}]', '[{"size":9000000000},{"size":-8999999999}]', '[{"size":"5"}]', '[{"size":5.0}]', '[{"size":true}]', '[{"size":null}]', "[5]", "5", "null", '[{"size":5,"Size":9}]', '[{"\u017fize":9,"size":5}]', '[{"size":5}],"Layers":[]',
                '[{"size":5}],"layers":[]', '[{"size":5}],"CONFIG":{}', '[{"size":5}],"manifests":[]', '[{"size":5}],"annotations":{"T":"a","t":"b"}'):
        cases.append(("layers: " + lay, ref, text('{"config":{"digest":"CFG"},"layers":' + lay + "}")))
    for body in ("[]", "5", "null", "", "x", "[" * 5000, '{"layers":[]}', '{"config":5,"layers":[]}', '{"config":{"digest":"sha256:x"},"layers":[]}', '{"config":{"digest":"/../x"},"layers":[]}', '{"config":{"digest":5},"layers":[]}', '{"config":{"digest":"CFG"}}'):
        cases.append(("manifest: " + body[:60], ref, text(body)))
    for u in ({}, None, ..., {"User": None}, {"User": ""}, {"User": 5}, {"User": "root"}, {"User": " 0:0"}, {"User": "app:app"}, {"user": "10001"}, {"User": "1", "user": "0"}, 5):
        cases.append((f"user: {u}", ref, user(u)))

    def hops(*urls, last=None):
        chain = [base + "/blobs/" + cd, *urls]
        return {**with_token, **{a: [307, {"location": b}] for a, b in zip(chain, chain[1:])}, chain[-1]: last or [200, {}, cfg]}
    far = "https://blobs.example.net/"
    cases += [("redirect", ref, {**hops(far + "x"), "open": [far + "x"]}), ("redirect on the same host", ref, hops(host + "/x")), ("five redirects", ref, hops(*(host + f"/{i}" for i in range(5)))), ("six redirects", ref, hops(*(host + f"/{i}" for i in range(6)))),
              ("redirect to http", ref, hops("http://reg.example.com/x")), ("redirect to a file", ref, hops("file:///etc/passwd")), ("redirect away and back", ref, {**hops(far + "x", host + "/x"), "open": [far + "x", host + "/x"]}),
              ("relative redirect", ref, {**ok, base + "/blobs/" + cd: [302, {"location": "../x"}], base + "/x": [200, {}, cfg]}), ("redirect to nowhere", ref, {**ok, base + "/blobs/" + cd: [302]}), ("too large", ref, plain({"config": {"digest": cd}, "layers": [{"size": 1}], "x": "y" * (4 << 20)}))]

    out = []
    for name, image, answers in cases:
        needs, open_ = answers.get("needs"), answers.get("open", [])

        def handler(r):
            a = answers.get(str(r.url))
            guarded = needs and str(r.url).startswith(host) and not str(r.url).endswith("/v2/")
            if a is None or (r.headers.get("authorization") != needs if guarded and str(r.url) not in open_ else "authorization" in r.headers):
                return httpx.Response(404)
            return httpx.Response(a[0], headers=a[1] if len(a) > 1 else {}, content=a[2] if len(a) > 2 else b"")
        try:
            info = RegistryClient(httpx.Client(transport=httpx.MockTransport(handler))).inspect(image)
            want = {"size": info.size_bytes, "user": info.user, "digest": info.digest}
        except RegistryError:
            want = None
        body = {u: [a[0], a[1] if len(a) > 1 else {}, (a[2] if len(a) > 2 else b"").decode() if len(a) < 3 or len(a[2]) < 1 << 20 else f"PAD {len(a[2])}"] for u, a in answers.items() if u.startswith("http")}
        out.append({"name": name, "ref": image, "answers": body, "needs": needs or "", "open": open_, "want": want})
    return out


def main():
    if "--crypto" in sys.argv:
        print(json.dumps(crypto()))
        return
    if "--check-crypto" in sys.argv:
        check_crypto(json.load(sys.stdin))
        print("ok")
        return
    OUT.mkdir(exist_ok=True)
    dump("routes.json", routes())
    for kind in (sqlite, mysql, postgresql):  # for tests only; alembic builds the real ones
        d = kind.dialect()
        name = "postgres" if d.name == "postgresql" else d.name
        (OUT / f"schema.{name}.sql").write_text(schema(d), encoding="utf-8")
    dump("pyjson.json", pyjson())
    dump("json_errors.json", json_errors())
    dump("emails.json", emails())
    dump("settings.json", settings())
    dump("specs.json", specs())
    dump("rules.json", rules())
    dump("addresses.json", addresses())
    registry_client._check_public_host = lambda host: None  # its names are made up, and nothing here may ask the network
    dump("registries.json", registries())
    (ROOT / "server" / "internal" / "settings" / "registry.json").write_text(json.dumps(registry(), indent=1) + "\n", encoding="utf-8")
    (ROOT / "server" / "internal" / "domains" / "cloudflare.txt").write_text("\n".join(cloudflare_ips.CLOUDFLARE_IPV4 + cloudflare_ips.CLOUDFLARE_IPV6) + "\n", encoding="utf-8")
    for name in ("adjectives", "animals"):
        (ROOT / "server" / "internal" / "domains" / f"{name}.txt").write_text("\n".join(getattr(naming, name.upper())) + "\n", encoding="utf-8")
    (ROOT / "server" / "internal" / "httpapi" / "templates.json").write_text(json.dumps([t.model_dump(mode="json") for t in CATALOG], indent=1) + "\n", encoding="utf-8")
    (ROOT / "server" / "internal" / "pyval" / "timezones.txt").write_text("\n".join(sorted(schemas._tz_names())) + "\n", encoding="utf-8")


if __name__ == "__main__":
    main()
