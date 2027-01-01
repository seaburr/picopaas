"""Write server/testdata/*.json and the first migrations from the Python reference (run from the repo root):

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
import random
import re
import subprocess
import sys
import urllib.parse
from datetime import datetime, timedelta, timezone
from pathlib import Path
from types import SimpleNamespace

os.environ.setdefault("ENVIRONMENT", "dev")
os.environ.setdefault("DATABASE_URL", "sqlite://")
ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT))

import httpx  # noqa: E402
from cryptography.fernet import Fernet  # noqa: E402
from fastapi.openapi import docs  # noqa: E402
from pydantic import EmailStr, TypeAdapter, ValidationError  # noqa: E402
from sqlalchemy.dialects import mysql, postgresql, sqlite  # noqa: E402
from sqlalchemy.schema import AddConstraint, CreateIndex, CreateTable, ForeignKeyConstraint, UniqueConstraint  # noqa: E402

from app import (  # noqa: E402
    abuse_signals, cloudflare_ips, config, cronspec, env_refs, health_path, k8s_manifests, log_redact, naming, notifications, platform_settings, reconciler, schemas, security, spec, volumes,
)
from app.db import Base  # noqa: E402
from app.kaisen import appfoundation, paths as kaisen_paths, redact as kaisen_redact, secretscan  # noqa: E402
from app.main import app as api  # noqa: E402
from app.providers import hubble  # noqa: E402
from app.providers import kube as kube_client  # noqa: E402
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


# Production's names for what the models leave unnamed. A later migration needs them to change or drop one of these.
NAMES = {
    "apps": {"custom_domain": "uq_apps_custom_domain", "deploy_hook_hash": "uq_apps_deploy_hook_hash", "platform_subdomain": "uq_apps_platform_subdomain", "project_id": "fk_apps_project_id"},
    "backup_runs": {"set_id": "fk_backup_runs_set_id"},
    "kaisen_builds": {"created_by": "fk_kaisen_builds_created_by", "project_id": "fk_kaisen_builds_project_id"},
    "platform_backup_runs": {"requested_by": "fk_platform_backup_runs_requested_by_users"},
}
MYSQL_NAMES = {"fk_kaisen_builds_created_by": "kaisen_builds_ibfk_1", "fk_kaisen_builds_project_id": "kaisen_builds_ibfk_2"}


def schema(d):
    """The first migration of the Go server: the tables as Alembic leaves them."""
    out = ["-- +goose Up"]
    late = []
    for t in Base.metadata.sorted_tables:
        for c in t.constraints:
            names = [NAMES.get(t.name, {}).get(col.name) for col in c.columns]
            if len(names) == 1 and names[0] and isinstance(c, (UniqueConstraint, ForeignKeyConstraint)):
                c.name = MYSQL_NAMES.get(names[0], names[0]) if d.name == "mysql" else names[0]
            # its table comes later. Alembic never made the other direction, fk_kaisen_builds_app
            if getattr(c, "use_alter", False) and d.supports_alter and c.name == "fk_apps_kaisen_build":
                late.append(str(AddConstraint(c).compile(dialect=d)).strip() + ";")
    for t in Base.metadata.sorted_tables:
        out.append(str(CreateTable(t).compile(dialect=d)).strip() + ";")
        out += [str(CreateIndex(i).compile(dialect=d)).strip() + ";" for i in sorted(t.indexes, key=lambda i: i.name)]
    out += late
    return "\n".join(line.rstrip() for line in "\n".join(out).splitlines()) + "\n"


def key(label):
    return base64.urlsafe_b64encode(hashlib.sha256(label.encode()).digest()).decode()


def crypto():
    k1, k2 = key("golden-current"), key("golden-previous")
    return {
        "current_label": "golden-current", "previous_label": "golden-previous",
        "tokens": [{"label": lab, "plain": p, "token": Fernet(k).encrypt_at_time(p.encode(), 1700000000).decode()}
                   for lab, k in (("golden-current", k1), ("golden-previous", k2)) for p in ("", "hello", "p\u00e4ss \u2603" * 9)],
        "session": security.create_access_token(42, "hash-42"), "session_user": 42,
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
    user, mark = security.read_access_token(doc["session"])
    assert user == doc["session_user"] and mark and security.session_is_current(mark, "hash-7"), "session token"
    assert not security.session_is_current(mark, "hash-8"), "a session outlives its password"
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


def schedules():
    """Cron schedules of jobs: which are refused, in which words, and what the others become for some apps."""
    r = random.Random(6)
    odd = ["", "* * * *", "* * * * * *", "0 3 * * *", " 0\t3  * *\u00a0* ", "0 3 * * *\n", "@daily", "0 3 * * MON", "*/5 * * * *", "*/4 * * * *", "0-59/7 * * * *", "0,30 * * * *", "0,3 * * * *", "59 23 * * *",
           "0 0,23 * * *", "59,0 0,23 * * *", "5/15 * * * *", "0 0 31 2 *", "0 0 * * 7", "0 0 * * 8", "0 0 0 * *", "0 0 * 13 *", "60 * * * *", "0 24 * * *", "5-1 * * * *", "1- * * * *", "-1 * * * *", "1-2-3 * * * *", "*/0 * * * *",
           "*/ * * * *", "*/x * * * *", "1/2/3 * * * *", ",1 * * * *", "1,,2 * * * *", "** * * * *", "*-5 * * * *", "\u0661 * * * *", "\uff11 * * * *", "99999999999999999999 * * * *", "*/99999999999999999999 1 * * *", "0/99999999999999999999 1 * * *",
           "00 03 * * *", "0 0 1-31/2 */3 1-5", "*/7 1 * * *", "*/10 1 * * *", "*/60 1 * * *", "*/61 * * * *", "0 " * 60, "0" * 100 + " 1 * * *", "0" * 92 + " 1 * * *", "0" * 93 + " 1 * * *", "*/05 * * * *", "?/2 * * * *"]
    part = lambda lo, hi: r.choice(("*", "*", str(r.randint(lo, hi)), f"*/{r.randint(1, 31)}", f"{r.randint(lo, hi)}-{r.randint(lo, hi)}", f"{r.randint(lo, hi)}/{r.randint(1, 20)}",  # noqa: E731
                                    ",".join(str(r.randint(lo, hi + 1)) for _ in range(3))))
    out = []
    for text in odd + [" ".join(part(lo, hi) for _, lo, hi in cronspec._FIELDS) for _ in range(300)]:
        try:
            out.append({"in": text, "out": cronspec.validate(text), "apps": [cronspec.effective(text, a) for a in (1, 2, 3, 7, 42, 9001)]})
        except ValueError as e:
            out.append({"in": text, "error": str(e)})
    return out


def redacted():
    """Log lines, put together from pieces that aren't secrets themselves, and a checksum of each line with its secrets masked."""
    r = random.Random(6)
    hexes, b64 = "0123456789abcdef", "AbCdEfGh_-1234567890a"  # 16 and 21 characters
    pieces = ["Authorization", "authorization", "PROXY-AUTHORIZATION", "Bearer", "basic", "token", "Token", ":", "=", " = ", '"', "'", '": "', " ", "  ", "\t", "\u00a0", ",", ";", "&", "?", "/", "//", "://", "@", "x", "a.b", "\u00e9", "\u4e2d", "\n", "\r\n",
              "\x85", "<redacted>", "not-the-", "password", "db_passwd", "PWD", "client-secret", "api_key", "apiKey", "access-key", "private_key.pem", "FERNET", "}", hexes, hexes[:15], "pp_", "sk_", "dh_", "eyJ", "hbGciOi", ".", "gAA", "AA", b64, "-", "X-Amz-Signature", "x-amz-credential",
              "AWSAccessKeyId", "sig", "signature", "design", "https", "user:", "pw@", "Cookie", "set-cookie: ", "session=", "mysession=", "-----BEGIN ", "-----END ", "RSA ", "PRIVATE KEY", "-----", "MIIE", "2026-10-24T10:00:00Z INFO ok in 35ms"]
    at = pieces.index
    whole = [("pp_", "sk_", hexes), ("pp_", "sk_", hexes[:15]), ("pp_", "dh_", hexes, hexes), ("eyJ", "hbGciOi", ".", "eyJ", "hbGciOi", ".", "sig"), ("eyJ", "x", ".", "eyJ", "hbGciOi", ".", "sig"), ("gAA", "AA", b64), ("gAA", "AA", hexes), (b64, b64, "x", "="), (b64, b64, "="),
             (b64, b64, "x", "x", "="), (b64, b64, "x", "=", "="), (b64, b64, "x"), ("https", "://", "user:", "pw@", "x"), ("session=", b64), ("mysession=", b64), ("-----BEGIN ", "PRIVATE KEY", "-----", "\n", "MIIE", "\n", "-----END ", "PRIVATE KEY", "-----"),
             ("-----BEGIN ", "RSA ", "PRIVATE KEY", "-----", "MIIE"), ("X-Amz-Signature", "=", hexes, "&", "x"), ("Authorization", ": ".strip(), " ", "Bearer", " ", b64), ("not-the-", "password"), ("Cookie", ":", " ", "x", "=", "x", ";", " ", "x")]
    cases = [[at(p) for p in w] for w in whole]
    cases += [[i, *([] if m is None else [at(m)]), *map(at, w)] for i in range(len(pieces)) for m in (None, " ", ":", "=") for w in ((), ("not-the-", "password"))]
    cases += [[at(p), *c] for p in ("x", "\u00e9", "-", "=", "/") for c in cases[:len(whole)]]
    for _ in range(3000):
        c = []
        for _ in range(r.randint(1, 5)):
            c += r.choice(cases[:len(whole)]) if r.random() < 0.4 else [r.randrange(len(pieces))]
        cases.append(c)
    masked = [log_redact.redact_line("".join(pieces[i] for i in c)) for c in cases]
    return {"pieces": pieces, "cases": [" ".join(map(str, c)) for c in cases], "sums": [hashlib.sha256(m.encode()).hexdigest()[:8] for m in masked]}


def channels():
    """Addresses of notification channels, and what is sent to them."""
    names = {"public.example.com": ["93.184.215.14"], "both.example.com": ["93.184.215.14", "10.0.0.1"], "private.example.com": ["10.0.0.1"], "six.example.com": ["2606:4700::1111"], "nat.example.com": ["64:ff9b::a00:1"], "empty.example.com": [], "xn--bcher-kva.example": ["93.184.215.14"]}

    def resolve(host):
        return names[host.encode("idna").decode()]
    hosts = ["public.example.com", "PUBLIC.example.com", "public.example.com.", "public.example.com:443", "public.example.com:", "public.example.com:8443", "public.example.com:99999", "public.example.com:x", "both.example.com", "private.example.com", "six.example.com", "nat.example.com",
             "empty.example.com", "unknown.example.com", "b\u00fccher.example", "localhost", "a.localhost", "db.internal", "mysql.picopaas-data.svc", "x.local", "printer.lan", "a.home.arpa", "intranet", "127.0.0.1", "10.0.0.1", "169.254.169.254", "93.184.215.14", "[::1]", "[2606:4700::1111]", "[::ffff:10.0.0.1]", "[fd00::1]",
             "[::1", "", ":443", "user@public.example.com", "user:pw@public.example.com", "@public.example.com", "hooks.slack.com", "hooks.slack.com.", "hooks.slack.com:444", "discord.com", "discordapp.com", "evil.discord.com", "hooks.slack.com.evil.example.com", "a b.example.com"]
    paths = ["/services/T0/B0/x", "/api/webhooks/1/x", "/workflows/x", "/triggers/x", "/", "", "/x?y=1", "/services/x#frag", "/%73ervices/x", "/services/\u00fc"]
    urls = [f"https://{h}{p}" for h in hosts for p in paths] + ["http://public.example.com/", "HTTPS://public.example.com/", "https:public.example.com", "//public.example.com/", "public.example.com", "ftp://public.example.com", "", "https://", "https://public.example.com/\n", "https://public.example.com/a\u2003b",
                                                                    "https://public.example.com/" + "a" * 485, "https://public.example.com/" + "a" * 486, "https:///x", "javascript:alert(1)"]
    seen = []
    for kind in ("slack", "discord", "webhook"):
        for u in urls:
            try:
                seen.append({"kind": kind, "url": u, "host": notifications.validate_url(kind, u, resolve)})
            except ValueError as e:
                seen.append({"kind": kind, "url": u, "error": str(e)})
    bodies = []
    for kind in ("slack", "discord", "webhook"):
        for ev in (*notifications.EVENTS, "test", "other"):
            for name, text, at in (("shop", "The app crashed.", datetime(2026, 1, 2, 3, 4, 5)), ("<b>&\u00e9\U0001f600", 'a "quoted" <!channel> line\nnext', datetime(2026, 1, 2, 3, 4, 5, 678)), ("n" * 255, "@everyone " * 200, datetime(2026, 1, 2))):
                body = notifications.build_body(kind, 7, name, ev, text, at)
                bodies.append({"kind": kind, "event": ev, "name": name, "text": text, "at": at.isoformat() + "Z", "body": body.decode(), "signature": notifications.sign("whsec_x", "1767323045", body)})
    return {"names": names, "urls": seen, "bodies": bodies, "titles": list(notifications.EVENT_TITLES.items())}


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
            digest = RegistryClient(httpx.Client(transport=httpx.MockTransport(handler))).resolve_digest(image)
        except RegistryError:
            digest = ""
        try:
            info = RegistryClient(httpx.Client(transport=httpx.MockTransport(handler))).inspect(image)
            want = {"size": info.size_bytes, "user": info.user, "digest": info.digest}
        except RegistryError:
            want = None
        body = {u: [a[0], a[1] if len(a) > 1 else {}, (a[2] if len(a) > 2 else b"").decode() if len(a) < 3 or len(a[2]) < 1 << 20 else f"PAD {len(a[2])}"] for u, a in answers.items() if u.startswith("http")}
        out.append({"name": name, "ref": image, "answers": body, "needs": needs or "", "open": open_, "want": want, "digest": digest})
    return out


CLUSTERS = [
    {},
    {"MYSQL_EGRESS_CIDR": "10.116.0.0/20", "APP_DOMAIN": "apps.example.com", "INGRESS_CLASS": "other", "INGRESS_NAMESPACE": "edge", "CUSTOM_DOMAIN_ISSUER": "le",
     "VOLUME_STORAGE_CLASS": "gp3", "JOB_DEADLINE_SECONDS": "90", "TENANT_EXTRA_PRIVATE_CIDRS": "100.70.0.0/16, 10.0.0.0/8,100.70.0.0/16", "TENANT_EXTRA_RESERVED_CIDRS": "203.0.113.0/24"},
    {"MYSQL_EGRESS_CIDR": "10.116.0.7", "PG_EGRESS_CIDR": "10.117.0.0/20", "SECRET_KEY": "golden"},
    {"MYSQL_EGRESS_MODE": "in-cluster", "PG_EGRESS_MODE": "in-cluster", "OBJECT_STORE_EGRESS_MODE": "in-cluster"},
    {"MYSQL_EGRESS_MODE": "in-cluster", "MYSQL_EGRESS_NAMESPACE": "data", "MYSQL_EGRESS_POD_LABELS": "app=mysql, example.com/tier=db", "OBJECT_STORE_EGRESS_MODE": "in-cluster",
     "OBJECT_STORE_EGRESS_NAMESPACE": "store", "OBJECT_STORE_EGRESS_POD_LABELS": "a=b"},
]


def manifests():
    """Apps rendered with the settings of this process. The apps are random but the same every time."""
    r = random.Random(5)
    maybe = lambda v, odds=0.4: v if r.random() < odds else None  # noqa: E731
    out = []
    for i in range(120):
        lim = {"cpu_limit_m": r.choice((50, 200, 1000)), "mem_limit_mi": r.choice((64, 384, 2048)), "ephemeral_limit_mi": r.choice((64, 250, 1000)), "egress_mbit": r.choice((1, 20, 160))}
        lim |= {"cpu_request_m": min(64, lim["cpu_limit_m"]), "mem_request_mi": min(128, lim["mem_limit_mi"])}
        db = maybe({"engine": r.choice(("mysql", "pg")), "port": r.choice((3306, 25060)), "ca": r.choice(("", "-----BEGIN CERTIFICATE-----\nnot one\n"))}, 0.6)
        ips = lambda: r.sample(["10.0.0.9", "10.0.0.10", "10.0.0.9", "192.168.1.1"], r.randrange(4))  # noqa: E731
        ends = {k: maybe({"ips": ips(), "port": r.choice((443, 443, 3900))}) for k in ("storage", "backup")}
        a = {
            "id": r.choice((1, 7, 12345)), "hostname": "brave-otter-12", "label": maybe("shop"), "custom": maybe("www.example.org"), "image": "docker.io/a/b@sha256:" + "0f" * 32,
            "image_ref": r.choice(("a/b:1", "docker.io/a/b@sha256:" + "0f" * 32)), "port": r.choice((8080, 1024, 65535)), "replicas": r.choice((0, 1, 1, 2, 3)), "limits": lim, "run_as": maybe(r.choice((1, 10001))),
            "nonce": maybe("n1"), "health": maybe({"path": r.choice(("/healthz", "/a?b=<c>&d")), "timeout": r.choice((None, 1, 12, 90))}), "sensitive": r.random() < 0.3, "suspended": r.random() < 0.2,
            "volume": maybe({"size": r.choice((1, 10)), "mount": "/data"}), "db": db, "job": r.random() < 0.3, **ends,
            "used": maybe({"cpu_limit_m": r.randrange(4000), "mem_limit_mi": r.randrange(5000), "ephemeral_limit_mi": r.randrange(3000), "pods": r.randrange(6)}),
            "env": dict(r.sample([("PORT", "9"), ("A", ""), ("B_1", "<&>\u2028 \u00e9\U0001f600"), ("_C", "a\n\t\"\\\x01\x7f"), ("DATABASE_URL", "mysql://u:p@h:1/n"), ("Z", "x" * 300)], r.randrange(7))),
        }
        peer = reconciler._object_store_peer()
        for e in ends.values():
            if e and peer:
                e["ips"] = []
        st, bk, h = a["storage"], a["backup"], a["health"]
        settings = {"mysql_cidr": config.MYSQL_EGRESS_CIDR or None, "mysql_egress_mode": config.MYSQL_EGRESS_MODE, "pg_cidr": config.PG_EGRESS_CIDR or None, "pg_egress_mode": config.PG_EGRESS_MODE}
        doc = k8s_manifests.flatten_manifests(k8s_manifests.render_app_manifests(
            a["id"], a["hostname"], a["image"], a["port"], a["env"], reconciler._mysql_cidr(settings, db["engine"] if db else "mysql"), replicas=a["replicas"], health_check_enabled=bool(h),
            health_check_path=h["path"] if h else "/healthz", health_check_timeout_seconds=h["timeout"] if h else None, mysql_port=db["port"] if db else None, db_peer=reconciler._db_peer(db["engine"]) if db else None,
            db_ca_pem=(db["ca"] or None) if db else None, storage_ips=st["ips"] if st else [], storage_port=st["port"] if st else 443, storage_peer=peer if st else None, resources=lim, include_ingress=not a["suspended"],
            run_as_uid=a["run_as"], restart_nonce=a["nonce"], used_limits=a["used"], image_ref=a["image_ref"], custom_host=a["custom"], platform_subdomain=a["label"],
            volume={"size_gi": a["volume"]["size"], "mount_path": a["volume"]["mount"]} if a["volume"] else None, allow_sensitive_paths=a["sensitive"], job_pod=a["job"],
            volume_backup={"pod": k8s_manifests.backup_pod_resources(lim), "ips": bk["ips"], "port": bk["port"], **({"peer": peer} if peer else {})} if bk else None))
        jobs = []
        for kind, ref, wait in (("cron", 3, None), ("run", 4, 1200)):
            pod = k8s_manifests.job_pod_template(a["id"], a["image"], lim, ["sh", "-c", "echo <1>"], kind, ref, port=a["port"], user_env=a["env"], run_as_uid=a["run_as"], db_ca=bool(db and db["ca"]))
            jobs.append(k8s_manifests.cronjob_manifest(a["id"], ref, "Nightly \u00e9", "5 4 * * *", pod, suspend=a["suspended"], deadline_seconds=wait) if kind == "cron" else k8s_manifests.run_job_manifest(a["id"], ref, pod, wait))
        mac = lambda d: hmac.new(config.SECRET_KEY.encode(), json.dumps(d, sort_keys=True, default=str).encode(), hashlib.sha256).hexdigest()  # noqa: E731
        out.append({"app": a, "hash": mac(doc), "jobs": mac(jobs), **({"doc": [doc, jobs]} if i < 3 else {})})
    return out


def some(r):
    """What clusters are made of. Every call draws from r."""
    maybe = lambda v, odds=0.4: v if r.random() < odds else None  # noqa: E731
    slim = lambda d: {k: v for k, v in d.items() if v is not None}  # noqa: E731
    when = lambda: r.choice(("2026-01-0%dT00:00:0%dZ" % (r.randrange(1, 4), r.randrange(3)), "2098-01-01T00:00:00Z"))  # noqa: E731
    old = lambda: "2026-01-0%dT00:00:0%dZ" % (r.randrange(1, 4), r.randrange(3))  # noqa: E731

    def ended():
        return slim({"exitCode": maybe(r.choice((0, 1, 137)), 0.9), "reason": maybe(r.choice(("OOMKilled", "Error", "Completed")), 0.8), "finishedAt": maybe(when(), 0.9)})

    def container(name):
        state = r.choice(({}, {"running": {"startedAt": when()}}, {"terminated": ended()}, {"waiting": slim({"reason": r.choice(("ImagePullBackOff", "ErrImagePull", "CrashLoopBackOff", "CreateContainerConfigError", "ContainerCreating")),
                          "message": maybe("container has runAsNonRoot and image will run as root")})}))
        return slim({"name": name, "ready": r.random() < 0.6, "restartCount": r.choice((0, 0, 1, 3)), "state": maybe(state, 0.95), "lastState": maybe({"terminated": ended()})})

    def pod(ns, name, i):
        evicted = r.random() < 0.15
        labels = slim({"pod-template-hash": maybe(r.choice("ab"), 0.7), "picopaas.io/backup": maybe("1", 0.05), "picopaas.io/job": maybe("run", 0.2), "job-name": maybe(r.choice(("j0", "j1", "j2")), 0.4)})
        amounts = lambda: slim({"cpu": maybe(r.choice(("250m", "1", "0.5", "1500n", "2500u")), 0.8), "memory": maybe(r.choice(("384Mi", "1Gi", "1000000", "123456Ki", "1e9", "128M")), 0.8), "ephemeral-storage": maybe("250Mi")})  # noqa: E731
        return {"metadata": slim({"name": name, "namespace": ns, "uid": maybe(f"u{i}", 0.9), "creationTimestamp": when(), "deletionTimestamp": maybe(when(), 0.15), "labels": labels}),
                "spec": slim({"nodeName": maybe(r.choice(("n1", "n2")), 0.9), "containers": [{"name": n, "resources": slim({"requests": maybe(amounts()), "limits": maybe(amounts(), 0.8)})} for n in ("app", "side")[:r.choice((1, 1, 2))]]}),
                "status": slim({"phase": "Failed" if evicted else r.choice(("Running", "Running", "Pending", "Succeeded", "Failed")), "startTime": maybe(when(), 0.9), "reason": "Evicted" if evicted else None,
                                "message": maybe("Pod ephemeral local storage usage exceeds the limit", 0.5) if evicted else None,
                                "conditions": [{"type": t, "status": r.choice(("True", "False")), "lastTransitionTime": old()} for t in ("Ready", "DisruptionTarget") if r.random() < 0.8],
                                "containerStatuses": maybe([container(n) for n in ("app", "side")[:r.choice((1, 1, 2))]], 0.9)})}

    def deployment(ns):
        return {"metadata": {"name": ns, "generation": r.choice((1, 1, 2))}, "spec": slim({"replicas": maybe(r.choice((0, 1, 2)), 0.9)}),
                "status": slim({"observedGeneration": maybe(1, 0.9), "replicas": maybe(r.choice((1, 1, 2)), 0.9), "updatedReplicas": maybe(r.choice((1, 1, 2)), 0.9), "readyReplicas": maybe(r.choice((0, 1)), 0.9),
                                "conditions": maybe([{"type": "ReplicaFailure", "status": r.choice(("True", "False")), "message": r.choice(("exceeded quota: app-quota", "no"))}], 0.2)})}

    def job(name):
        return {"metadata": {"name": name, "creationTimestamp": when(), "labels": {"picopaas.io/job": r.choice(("cron", "run")), "picopaas.io/job-id": r.choice(("4", "5", "x"))}},
                "status": slim({"startTime": maybe(when()), "completionTime": maybe(when()), "active": maybe(1), "succeeded": maybe(1, 0.2),
                                "conditions": maybe([slim({"type": r.choice(("Failed", "Failed", "Complete", "Suspended")), "status": r.choice(("True", "True", "False")), "reason": maybe("DeadlineExceeded"), "lastTransitionTime": when()})], 0.8)})}

    return SimpleNamespace(maybe=maybe, slim=slim, when=when, old=old, pod=pod, deployment=deployment, job=job)


def clusters():
    """Random clusters and what Python's client makes of them. Their times are long ago or far ahead, so the answers stay the same."""
    import kubernetes
    from kubernetes.dynamic.exceptions import NotFoundError

    r = random.Random(6)
    s = some(r)
    maybe, slim, when, pod = s.maybe, s.slim, s.when, s.pod
    out = []
    for i in range(90):
        ns, objects, logs, deleted = "app-1", {}, {}, []
        put = lambda path, o: objects.__setitem__(path, o)  # noqa: E731
        for n in range(r.randrange(6)):
            put(f"/api/v1/namespaces/{ns}/pods/p{n}", pod(ns, f"p{n}", n))
            for prev in ("true", "false"):
                if r.random() < 0.7:
                    logs[f"{ns}/p{n}/app/{prev}"] = r.choice(("", "one\ntwo\n", "a\r\nb\rc\x0bd\x1ce\u2028f\x85", "x" * 2100 + "\n\n\u00e9\n", "".join(f"{k}\n" for k in range(70))))
        for other in ("app-2", "picopaas-system", "kube-system", "default", "traefik"):
            if r.random() < 0.5:
                put(f"/api/v1/namespaces/{other}/pods/q", pod(other, "q", 9))
        for n in range(r.randrange(4)):
            put(f"/apis/batch/v1/namespaces/{ns}/jobs/j{n}", s.job(f"j{n}"))
            put(f"/apis/batch/v1/namespaces/{ns}/cronjobs/c{n}", {"metadata": {"name": f"c{n}", "labels": {"picopaas.io/job": "cron", "picopaas.io/job-id": str(n)}}, "spec": slim({"suspend": maybe(r.random() < 0.5)})})
        if r.random() < 0.8:
            put(f"/apis/apps/v1/namespaces/{ns}/deployments/{ns}", s.deployment(ns))
        for n in range(r.randrange(4)):
            put(f"/api/v1/namespaces/{ns}/events/e{n}", {"metadata": {"name": f"e{n}", "creationTimestamp": (made := when()), "creation_timestamp": made}, "involvedObject": {"name": r.choice(("p0", "p1"))}, **slim({"lastTimestamp": maybe(when()), "eventTime": maybe("2026-01-01T00:00:00.000000Z"),
                "type": maybe("Warning"), "reason": maybe("BackOff"), "count": maybe(3), "message": maybe("m\u00e9")})})
        for n in ("n1", "n2"):
            size = {"cpu": "4", "memory": "8129076Ki", "pods": "110", "ephemeral-storage": "20466256Ki"}
            put(f"/api/v1/nodes/{n}", {"metadata": {"name": n}, "status": {"capacity": size, "allocatable": r.choice(({"cpu": "3900m", "memory": "6Gi"}, {**size, "pods": "50"})),
                "conditions": [{"type": t, "status": r.choice(("True", "False"))} for t in ("Ready", "DiskPressure", "MemoryPressure") if r.random() < 0.8]}})
        if r.random() < 0.6:
            put("/apis/metrics.k8s.io/v1beta1/nodes/n1", {"metadata": {"name": "n1"}, "usage": {"cpu": r.choice(("1500500n", "12345678n", "2500000n")), "memory": "1234567Ki"}})
            put(f"/apis/metrics.k8s.io/v1beta1/namespaces/{ns}/pods/p0", {"metadata": {"name": "p0", "namespace": ns}, "containers": [{"usage": {"cpu": "3500000n", "memory": "100Mi"}}, {"usage": {"cpu": "1", "memory": "1Ki"}}]})
        if r.random() < 0.5:
            put(f"/api/v1/namespaces/{ns}/persistentvolumeclaims/v", {"metadata": {"name": "v"}, "status": slim({"phase": maybe("Bound", 0.8)})})
        put(f"/api/v1/namespaces/{ns}", {"metadata": {"name": ns, "labels": {"picopaas.io/app-id": "1"}}})

        def chosen(o, label):
            k, eq, v = (label or "").partition("=")
            have = o["metadata"].get("labels") or {}
            return not k or (k in have and (not eq or have[k] == v))

        def items(plural, namespace=None, label=None):
            return [o for p, o in sorted(objects.items()) if p.split("/")[-2] == plural and "metrics" not in p and (namespace is None or f"/namespaces/{namespace}/" in p) and chosen(o, label)]

        class Resource:
            def __init__(self, kind):
                self.plural = kind.lower() + "s"

            def get(self, name=None, namespace=None, label_selector=None):
                found = items(self.plural, namespace, label_selector)
                if name is None:
                    return {"items": found}
                for o in found:
                    if o["metadata"]["name"] == name:
                        return o
                raise NotFoundError(SimpleNamespace(status=404, reason="", body="", headers={}))

            def delete(self, name, namespace=None):
                deleted.append(f"{namespace}/{name}")

        def read_log(name, namespace, container, tail_lines, previous=False, **_):
            text = logs[f"{namespace}/{name}/{container}/{str(previous).lower()}"]
            return "".join(text.splitlines(keepends=True)[-tail_lines:]) if text.count("\n") > 5 else text

        def use(plural):
            found = [o for p, o in sorted(objects.items()) if "metrics" in p and p.split("/")[-2] == plural]
            if not found:
                raise RuntimeError
            return {"items": found}
        core = SimpleNamespace(read_namespaced_pod_log=read_log, list_namespaced_event=lambda namespace, field_selector: SimpleNamespace(items=items("events", namespace)),
                               list_node=lambda: SimpleNamespace(items=items("nodes")), list_pod_for_all_namespaces=lambda: SimpleNamespace(items=items("pods")))
        k = kube_client.KubeClientProvider(SimpleNamespace(resources=SimpleNamespace(get=lambda api_version, kind: Resource(kind))), core)
        kube_client._load_config = lambda: None
        kubernetes.client.CoreV1Api = lambda: core
        kubernetes.client.CustomObjectsApi = lambda: SimpleNamespace(list_cluster_custom_object=lambda g, v, plural: use(plural))

        def asked(f, *a):
            try:
                return f(*a)
            except LookupError:
                return "unknown"
        info = lambda p: [p.name, p.phase, p.rollout, p.created_at, p.started_at, p.ready, p.current, p.terminating]  # noqa: E731
        def picked(x):
            return x if x == "unknown" else {"pod": x.pod, "lines": x.lines, "note": x.note, "pods": x.pods, "sections": [[s.pod, s.lines, s.note, s.restarts] for s in x.sections]}
        snap = k.cluster_snapshot()
        lost = lambda evs: {n: got for n, e in evs.items() if (got := [[v["key"], v["kind"], v["at"], v["exit_code"] or 0] for v in e])}  # noqa: E731
        want = {"status": k.get_status(ns), "used": k.get_used_limits(ns), "hint": k.pending_hint(ns), "restarts": lost(k.app_pod_events()), "infos": [info(p) for p in k.pod_infos(ns)], "logs": picked(asked(k.pod_logs, ns, 60)),
                "log": picked(asked(k.pod_logs, ns, 60, "p1")), "events": asked(k.pod_events, ns, "p0"), "cron": k.list_cronjobs(ns), "jobs": k.list_jobs(ns), "job log": asked(k.job_logs, ns, "j1", 60), "platform": k.platform_pods(),
                "volume": k.volume_phase(ns, "v"), "snapshot": {**snap, "errors": len(snap["errors"])}, "namespaces": sorted(k.list_app_namespaces()), "finished": k.delete_finished_pods(timedelta(hours=1)), "deleted": deleted}

        def clock(d):
            d = d.replace(tzinfo=d.tzinfo or timezone.utc)
            return "now" if abs(datetime.now(timezone.utc) - d) < timedelta(hours=1) else int(d.timestamp())
        out.append({"objects": objects, "logs": logs, "want": json.loads(json.dumps(want, default=clock))})
    return out


def presigned():
    """URLs that boto3 signs for one object, at a fixed time."""
    import botocore.auth
    from app import config
    from app.providers import cloud
    from app.providers.backup import KubeBackupRunner
    from app.providers.digitalocean.spaces import SpacesStore
    from app.providers.generic.garage import GarageStore

    at = datetime(2026, 1, 2, 3, 4, 5, tzinfo=timezone.utc)
    botocore.auth.get_current_datetime = lambda remove_tzinfo=True: at.replace(tzinfo=None) if remove_tzinfo else at
    spaces = SpacesStore(region="atl1", do_token="t", access_key="KEYID", secret_key="not-the-password")
    garage = [GarageStore(admin_url="http://a", admin_token="t", endpoint=e, region="garage", access_key="KEYID", secret_key="not-the-password") for e in ("http://garage.store:3900/", "https://s3.example.com:443")]
    out = []
    for store in (spaces, *garage):
        store._find_bucket = lambda app_id: "pp-1-abc123"
        for key in ("a.txt", "a/b c/d+e&f=g?h#i%20~-_.!*'()", "\u00e9\U0001f600", "/lead//double/", "a/../b", " ", "$@:,;[]{}|\\^`\"<>"):
            for method, size in (("GET", None), ("PUT", 5)):
                out.append({"endpoint": store.endpoint, "region": store.region, "path": store is not spaces, "key": key, "method": method, "size": size or 0, "url": store.presign(1, method, key, 300, size)["url"]})
        monkey = {"BACKUP_BUCKET": "pp-1-abc123", "BACKUP_ENDPOINT": store.endpoint, "BACKUP_REGION": store.region, "BACKUP_ACCESS_KEY_ID": "KEYID", "BACKUP_SECRET_ACCESS_KEY": "not-the-password"}
        old = {k: getattr(config, k) for k in monkey}
        for k, v in monkey.items():
            setattr(config, k, v)
        target, cloud.backup_target = cloud.backup_target, lambda: type("T", (), {"s3_addressing_style": lambda self: "virtual" if store is spaces else "path", "endpoint": lambda self, *a: store.endpoint})()  # noqa: B023
        for name in ("My_app-db-backup1.sql.gz", "app-backup12.tar.gz", "a.b-volume-backup3.tar.gz"):
            url = KubeBackupRunner.presign_export(object.__new__(KubeBackupRunner), "exports/1/3.sql.gz", 300, name)
            out.append({"endpoint": store.endpoint, "region": store.region, "path": store is not spaces, "key": "exports/1/3.sql.gz", "method": "GET", "size": 0, "file": name, "url": url})
        cloud.backup_target = target
        for k, v in old.items():
            setattr(config, k, v)
    return out


def flows():
    """Network flows as the relay sends them, what counts of each, and the request for them."""
    r, vi, ld, cases = random.Random(12), hubble._vi, hubble._ld, []
    for i in range(400):
        def pick(usual, *others):
            return usual if r.random() < 0.8 else r.choice(others)
        flags = vi(2, pick(1, 0)) + pick(b"", vi(5, 1), vi(5, 0), vi(1, 1))
        l4 = ld(pick(1, 2, 3, 4), vi(1, 40000) + vi(2, pick(22, 0, 443, 65535, 65536, 1 << 40)) + pick(ld(3, flags), b"", ld(4, b"x")))
        source = vi(1, 9) + ld(3, pick(f"app-{i + 1}", "app-", "kube-system", "app-1-x", "app-7", "xapp-1").encode())
        dest = pick(vi(2, r.choice((2, 9, 10))), vi(2, 8364) + ld(4, b"k8s:x=y"), vi(2, 1 << 24) + ld(4, b"cidr:203.0.113.0/24") + ld(4, b"reserved:world"), b"")
        parts = [ld(1, vi(1, pick(1_700_000_000 + i, 0, 1 << 50)) + pick(vi(2, 5), b"")), vi(2, pick(r.choice((1, 2)), 0, 3)), ld(5, ld(1, b"10.0.0.1") + pick(ld(2, f"198.51.100.{i % 200}".encode()), b"", ld(2, b"2001:db8::1"))),
                 ld(6, l4), ld(8, source), ld(9, dest), ld(100, b"new"), b"\xa5\x06abcd" + b"\xa1\x06abcdefgh"]
        if r.random() < 0.3:
            r.shuffle(parts)
        raw = b"".join(p for p in parts if r.random() < 0.98)
        try:
            f = hubble.parse_flow(raw, "app-")
        except ValueError:  # a year that is far away
            f = None
        if f is not None and not re.fullmatch(r"app-\d+", f.namespace):
            f = None  # what counts them leaves these out, and Go takes a port that can't be for none
        if f is not None and f.verdict != "dropped" and not f.new_connection:
            f = None
        cases.append({"raw": raw.hex(), "flow": f and {"App": int(f.namespace[4:]), "Host": f.dst, "Port": f.dst_port if f.dst_port < 1 << 16 else 0, "Dropped": f.verdict == "dropped", "At": f.at.replace(tzinfo=timezone.utc).isoformat()}})
    return {"request": hubble.build_request("app-").hex(), "cases": cases}


def tools():
    """Which images name a program that passes on other people's traffic."""
    r, words = random.Random(13), ["tor", "monitor", "vector", "relay", "exit", "proxy", "sing", "box", "wg", "easy", "ss", "server", "go", "trojan", "x", "app", *abuse_signals._DENY]
    names = ["", "tor", "TOR:1", "tor/web", "localhost/tor", "tor.example.com/app", "tor:5000/app", "a/tor@sha256:00", "a//tor", "/", ":", "@", "tor/", "ghcr.io/x/tor-relay:1", "ghcr.io/tor/x", "Tor.Relay", "a/b.c/squid"]
    for _ in range(400):
        names.append(r.choice(("", "", "ghcr.io/", "localhost/", "reg:5000/", "x/")) + "/".join(r.choice("-_.").join(r.choice(words) for _ in range(r.randrange(1, 4))) for _ in range(r.randrange(1, 4)))
                     + r.choice(("", ":1", ":tor", "@sha256:squid", ":1@sha256:0")))
    return {n: abuse_signals.denylisted_tool(n) or "" for n in names}


def advice():
    """What Python advises about apps in many states: the rows, and the findings for an owner and for an administrator."""
    from sqlalchemy import create_engine, select
    from sqlalchemy.orm import Session
    from sqlalchemy.pool import StaticPool

    from app import advisor, models as m

    r, now = random.Random(21), datetime(2031, 5, 6, 7, 8, 9)
    engine = create_engine("sqlite://", poolclass=StaticPool, connect_args={"check_same_thread": False})
    Base.metadata.create_all(engine)

    def ago(*choices):
        return now - timedelta(minutes=r.choice(choices) + r.choice((0, 0, 0, 1, -1)), seconds=r.choice((0, 0, 29, 30, 31)))

    digests = [f"sha256:{hashlib.sha256(bytes([i])).hexdigest()}" for i in range(4)]
    with Session(engine) as db:
        db.add(m.User(id=1, email="o@example.com", password_hash="-", created_at=now))
        db.add(m.DbServer(id=1, name="s", host="h", admin_user="u", admin_password_encrypted="-", created_at=now))
        db.flush()
        for i in range(1, 181):
            status = r.choice(("running", "running", "running", "error", "error", "pending", "suspended", "sleeping"))
            crashing = r.random() < 0.3
            a = m.App(id=i, owner_id=1, name=f"a{i}", hostname=f"h{i}", port=r.choice((80, 8080)), status=status, created_at=ago(59, 60, 61, 1439, 1441, 90000),
                      image=r.choice(("a", "a:latest", "a:1", "r:5/a", "r:5/a:latest", "a:latest@" + digests[0], "g.io/x/y:2")), auto_update=r.random() < 0.8,
                      image_digest=r.choice((None, *digests[:3])), rejected_digest=r.choice((None, None, None, digests[3])), image_update_error=r.choice((None, None, None, "It is too big.")),
                      image_update_error_dismissed=r.random() < 0.3, health_check_enabled=r.random() < 0.5, health_check_path=r.choice(("/healthz", "/up")),
                      status_reason=r.choice((None, "crash_loop", "not_ready", "timeout")) if status == "error" else "crash_loop" if crashing and r.random() < 0.3 else None,
                      last_attempt_at=r.choice((None, ago(5, 60, 9000, 10080, 20000))), error_count=r.choice((0, 1, 2, 5, 170, 200)), error_retryable=r.random() < 0.7,
                      volume_size_gi=r.choice((None, 1, 5)), volume_used_bytes=r.choice((None, 0, 858993459, 858993460, 966367642, 5 << 30)),
                      cpu_limit_m=r.choice((None, None, 100, 400)), mem_limit_mi=r.choice((None, None, 64, 512)), ephemeral_limit_mi=r.choice((None, 100, 1024)), storage_quota_mb=r.choice((None, 3, 200)),
                      db_quota_mb=r.choice((None, 10)), owner_cpu_limit_m=r.choice((None, 50, 99, 150)), owner_mem_limit_mi=r.choice((None, 64, 130, 300)), owner_ephemeral_limit_mi=r.choice((None, 64, 200)),
                      owner_storage_quota_mb=r.choice((None, 1, 50)))
            db.add(a)
            db.flush()
            sizes = (0, 0, 1, 8 << 20, 9961472, 41943040, 49807360, 50 << 20, 99 << 20)
            if r.random() < 0.6:
                db.add(m.AppDatabase(app_id=i, db_server_id=1, db_name="d", db_user="u", password_encrypted="-", size_bytes=r.choice(sizes), over_quota=r.random() < 0.15, created_at=ago(60, 10079, 10080, 90000)))
            if r.random() < 0.6:
                db.add(m.AppStorage(app_id=i, bucket=f"b{i}", endpoint="e", region="r", access_key="k", secret_key_encrypted="-", size_bytes=r.choice(sizes), over_quota=r.random() < 0.15, created_at=ago(60, 10079, 10080, 90000)))
            update = ago(20, 40, 700)
            for n, d in enumerate(r.sample(digests[:3], r.randrange(4))):
                db.add(m.AppImageHistory(app_id=i, digest=d, image_ref="a", created_at=update - timedelta(hours=n * r.randrange(3))))
            seen = [(k, ago(*when)) for k, when, odds in (("oom", (5, 600, 1439, 1441), 0.08), ("disk", (5, 10079, 10081), 0.06), ("evicted", (5,), 0.1)) for _ in range(5) if r.random() < odds]
            if crashing:
                first = r.choice((update + timedelta(minutes=r.choice((0, 5, 29, 31))), ago(35, 1430)))
                seen += [("crashed", first + timedelta(minutes=n * r.choice((1, 4, 6)))) for n in range(r.randrange(1, 6))]
            for n, (kind, at) in enumerate(seen):
                db.add(m.AppEvent(app_id=i, at=at, kind=kind, dedupe_key=str(n), message=r.choice(("The app exited with code 137.", "The app exited with code 1 and restarted.", "gone"))))
            limit, pods = advisor.resources.effective(a, db), ["p1", "p2"]
            busy = r.random()
            for n in range(r.choice((0, 3, 5, 12, 25))):
                if r.random() < 0.05:
                    pods = [pods[-1], f"q{n}"]
                use = [[int(limit[k] * r.choice((0.2, 0.89, 0.9, 1) if busy < 0.5 else (0.1, 0.5) if busy < 0.8 else (0.9, 0.95))) for k in ("cpu_limit_m", "mem_limit_mi")] for _ in pods]
                db.add(m.AppMetricSample(app_id=i, ts=now - timedelta(minutes=190 - 7 * n), cpu_m=sum(u[0] for u in use), mem_mi=sum(u[1] for u in use), pods=r.choice((0, 2)),
                                         per_pod=r.choice((None, "not json", '{"p1": [1]}')) if r.random() < 0.2 else json.dumps(dict(zip(pods, use)))))
            if r.random() < 0.6:
                def last():
                    return r.choice((None, "succeeded", "succeeded", "succeeded", "failed"))
                db.add(m.AppBackupConfig(app_id=i, enabled=r.random() < 0.85, admin_disabled=r.random() < 0.1, schedule=r.choice(("daily", "daily", "weekly", "off")), created_at=ago(60, 2880, 20160, 90000),
                                         last_success_at=r.choice((None, ago(60, 2879, 2880, 20160, 30000))), last_status=last(), last_error=r.choice((None, "No room.")), db_last_status=last(), db_last_error="No answer.",
                                         vol_last_status=last(), bucket_last_status=last()))
        db.commit()
        rows = {}
        for t in (m.User, m.DbServer, m.App, m.AppDatabase, m.AppStorage, m.AppImageHistory, m.AppEvent, m.AppMetricSample, m.AppBackupConfig):
            rows[t.__tablename__] = [{k: v if not isinstance(v, datetime) else v.isoformat(" ", "microseconds") for k, v in x.items() if v is not None} for x in db.execute(select(t.__table__).order_by(*t.__table__.primary_key)).mappings()]
        apps = db.query(m.App).order_by(m.App.id).all()
        facts = advisor.load_facts(db, apps, now)
        want = [[[f.as_dict() for f in advisor.evaluate(facts[a.id], admin=admin)] for admin in (False, True)] for a in apps]
    found = [f["rule"] for w in want for f in w[1]]
    assert all(found.count(rule) > 3 for rule, _, _ in advisor.RULES), {rule: found.count(rule) for rule, _, _ in advisor.RULES}
    return {"now": now.isoformat(), "tables": [[t, x] for t, x in rows.items()], "want": want}


def veiled(text):
    """Text that looks like it holds keys, written so that no scanner takes the test data for a leak."""
    return bytes(b ^ 0x5A for b in text.encode()).hex()


def kaisen_text():
    """What the credential scan, the masking of secrets and the path rules make of text."""
    r = random.Random(8)
    hexes, mix, up = "0123456789abcdef" * 4, "AbCdEfGh1234567890IjKlMnOpQrStUvWxYz" * 3, "ABCDEFGH23456789" * 3
    keys = ["-----BEGIN " + "RSA PRIVATE KEY-----", "-----BEGIN " + "PRIVATE KEY-----", "sk-" + "ant-" + mix[:12], "sk-" + "ant-" + mix[:9], "sk-" + mix[:32], "sk-" + mix[:31], "sk-" + "proj-" + mix[:40], "pp_" + "sk_" + mix[:10], "gh" + "p_" + mix[:20], "gh" + "x_" + mix[:20],
            "github_" + "pat_" + mix[:22], "AK" + "IA" + up[:16], "AS" + "IA" + up[:17], "AK" + "IA" + "EXAMPLE" + up[:9], "xox" + "b-" + mix[:12], "sk_" + "live_" + mix[:16], "rk_" + "live_" + mix[:15], "AI" + "za" + mix[:35], "AI" + "za" + mix[:36], "do" + "p_v1_" + hexes[:40],
            "do" + "o_v1_" + hexes[:39], "ey" + "J" + mix[:9] + ".ey" + "J" + mix[:9] + "." + mix[:9]]
    ordinary = ["password", "PASSWORD", "db_passwd", "secret_name", "token", "TOKEN2", "api_key", "apikey", "ap\u0131-key", "to\u212aen", "pa\u017f\u017fword", ":", "=", " = ", ": ", "\u00a0=\u2003", "'", '"', "`", " ", "\t", "\n", "\r\n", "\u2028", "\x1c", "\x85", "\u200b", "\u00ad", "\u00e9", "\u00b2", "\u0663",
                "\u4e2d", "x", "-", "_", ".", "/", "+", ",", "&", "%", "@", "abcdefghijklmnop", "abcdefghijklmno1", "1234567890123456", "your-token-1234567", "example0123456789", "process.env.DB_PASSWORD1", "envabcdefabcdef1234", "TODO1234567890abcd", "test-0123456789abc", "xxxx1234567890ab",
                "https://", "postgres://", "mysql+pymysql://", "a.b-postgres://", "user:", "root:", "hunter22@", "p4ssw0rdz9@", "password123@", "postgres1@", "%s1234567@", "%S1234567@", "*******1@", "xxxx1234@", "XXXX1234@", "${DB}1234@", "short1@", "\u0663abcdefg@", "abcdefg\u00b2@", "db:5432/app", "localhost", "", "Set the password in the settings page.",
                "&amp;", "&#8203;", "&#x2d;", "&#45", "&#8;", "&#0;", "&#13;", "&#128;", "&#x81;", "&#xD800;", "&#xFFFE;", "&#99999999999;", "&notit;", "&lt", "&hyphen;", "&nosuch;", "%2D", "%2d", "%C3%A9", "%C3", "%E2%82", "%zz", "%F0%9F%98", "%ED%A0%80"]

    def disguise(t):
        raw = t.encode()
        b = base64.b64encode(raw).decode()
        return r.choice([lambda: b, lambda: base64.urlsafe_b64encode(b"\xfb\xff" + raw).decode(), lambda: b.rstrip("="), lambda: base64.b64encode(b.encode()).decode(), lambda: base64.b64encode(base64.b64encode(b.encode())).decode(),
                         lambda: "\n".join(b[i:i + 20] for i in range(0, len(b), 20)), lambda: base64.b64encode(b"x" * r.randint(1, 9) + raw + b"!" * r.randint(0, 5)).decode(), lambda: base64.b64encode(b"\xe9" + raw).decode(), lambda: raw.hex(), lambda: raw.hex().upper(), lambda: "a" + raw.hex(),
                         lambda: base64.b32encode(raw).decode(), lambda: base64.b32encode(raw).decode().lower().rstrip("="), lambda: "".join(f"%{c:02x}" for c in raw), lambda: "".join(f"&#{c};" for c in raw), lambda: "".join(f"&#x{c:x}" + ";" for c in raw), lambda: "".join(chr(ord(c) + 0xFEE0) if "!" <= c <= "~" else c for c in t),
                         lambda: "\u200b".join(t), lambda: "\u0301".join(t), lambda: t[::-1], lambda: "\U000e0041".join(t), lambda: "%C3\u00e9".join([t[:4], t[4:]]), lambda: "&shy;".join([t[:5], t[5:]]), lambda: "&#8;".join([t[:5], t[5:]])])()
    texts = [*keys, *ordinary, *(a + k + b for k in keys for a, b in (("x", ""), ("\u00e9", "\u00e9"), ("-", "-"), ("a\n\n", " z"), ("\u00b2", "\u00b2")))]
    texts += [f"{n}{s}{q}{v}{q}" for n in ("password", "Secret_Key", "api-key", "ap\u0131key", "x") for s in ("=", " : ", "\u00a0=") for q in ("", "'", '"') for v in (mix[:16], mix[:15], "your-token-1234567", "example0123456789", "dummy0123456789ab", "process.env.TOKEN1", "abcdefghijklmnop")]
    texts += [f"{a}{u}://{n}:{p}@{h}" for a in ("", "\u00e9", "x.") for u in ("postgres", "mysql+pymysql", "h", "a234567890123456789012") for n in ("app", "") for p in ("hunter22", "pass1234", "x9y8z7w6", "%s123456", "xxxx1234", "root1234", "${PASS}1", "abcdefgh") for h in ("db", "")]
    for _ in range(1500):
        t = "".join(disguise(r.choice(keys)) if (x := r.random()) < 0.3 else r.choice(keys) if x < 0.4 else r.choice(ordinary) for _ in range(r.randint(1, 5)))
        texts.append(disguise(t) if r.random() < 0.1 else t)

    def hit(h):
        return None if h is None else [h[0], h[1]]
    scans = [[veiled(t), hit(secretscan.find(t)), hit(secretscan.find(t, code=True)), hit(secretscan.find_token(t))] for t in dict.fromkeys(texts)]
    values = ["not-the-password", "short", "sixsix", "caf\u00e9 & cr\u00e8me/br\u00fbl\u00e9e", "tab\there", 'quo"te\\back', "\U0001f600emoji\U0001f600", "a+b/c?d=e~f", "\x7f\x01control", "sixsixsix", "ends in space ", "%2F%2f-percent"]
    masks = []
    for _ in range(800):
        some = r.sample(values, r.randint(1, 3))
        text = "".join(r.choice([lambda v: v, disguise, lambda v: json.dumps(v), lambda v: "".join(f"\\u{ord(c):04x}" for c in v), lambda v: urllib.parse.quote(v, safe=""), lambda v: urllib.parse.quote_plus(v), lambda v: re.sub("%..", lambda m: m.group(0).lower(), urllib.parse.quote(v, safe="")),
                                 lambda v: "between "])(r.choice(values)) for _ in range(r.randint(1, 6)))
        masks.append([some, text, kaisen_redact.redact(text, some)])
    parts = ["app.py", "public", "uploads", "Uploads", "references", ".", "..", "", " ", "/", ".git", ".GitHub", ".gitignore", ".env", "prod.env", ".env.local", "id_rsa.pub", "my.key", "KEY", "key", "a.PEM", "index.html", "x~", "node_modules", "secrets.txt", "Dockerfile", "data.db", "x.php", "a\\b", "nul\0", "\u00e9", "\u0130.key", ".kaisen-uploads.json", "foundation", "Foundation",
             "foundation.py", ".kaisen-foundation.json", "x" * 199, "\u00e9" * 200, "credentials", "wp-config.php.bak", "json.py", "fastapi.py", "FastAPI.py", "src", "service-account"]
    names = [*parts, " /", "./ /", "a/ ", *("/".join(r.choice(parts) for _ in range(r.randint(2, 4))) for _ in range(900))]

    def told(fn, *a):
        try:
            return {"ok": fn(*a)}
        except kaisen_paths.ToolError as e:
            return {"error": str(e)}
    paths = [[n, told(kaisen_paths.normalize_path, n), kaisen_paths.is_reserved_upload_path(n), told(kaisen_paths.check_write_name, n), appfoundation.is_reserved(n), appfoundation.shadow_problem(n)] for n in dict.fromkeys(names)]
    return {"scans": scans, "masks": masks, "paths": paths}


def kaisen_runs():
    """Diffs, archives, and what runs say. Every message a model could write badly is in here: Go must read it as Python does."""
    from unittest.mock import patch
    from app import crypto
    from app.kaisen import builder, buildsecrets, export, packages, reviewing, settings as ksettings, snapshots, uploads
    from app.routers import kaisen as router
    r = random.Random(10)
    secret = "not-the-password"

    def told(fn, *a):
        try:
            return {"ok": fn(*a)}
        except (ValueError, snapshots.SnapshotError) as e:
            return {"error": str(e)}

    def short(t):
        return t if len(t) < 300 else "sha256:" + hashlib.sha256(t.encode()).hexdigest()

    words = ["a", "b", "c", "", " ", "}", "return x", "    pass", secret, "caf\u00e9", "\u2028", "x\x0cy", "\x1c", "same", "same", "same"]

    def text(n):
        return "".join(r.choice(words) + r.choice(["\n"] * 9 + ["\r\n", "\r", "\x85"]) for _ in range(n)) + r.choice(["", "end"])

    def edited(t):
        all_ = t.splitlines(keepends=True)
        for _ in range(r.randint(0, 6)):
            i = r.randint(0, len(all_))
            r.choice([lambda: all_.insert(i, r.choice(words) + "\n"), lambda: all_.__delitem__(slice(i, i + r.randint(1, 5))), lambda: all_.__setitem__(slice(i, i + 1), ["new\n"]), lambda: all_.extend(all_[i:i + 9])])()
        return "".join(all_)
    diffs = []
    for _ in range(300):
        old = {p: text(r.choice([0, 1, 3, 12, 40])) for p in r.sample(["a.py", "b/c.txt", "\u00e9.md", "z", "Z"], r.randint(0, 4))}
        new = {p: edited(t) for p, t in old.items() if r.random() < 0.8} | {p: "x" for p in r.sample(["n", "a.py"], r.randint(0, 1))}
        diffs.append([old, new, snapshots.diff(old, new, [secret])])
    line = [f"line {i % 7} {'caf' + chr(233) if i % 3 else ''}" + "\n" for i in range(4000)]
    many = "".join(f"{i}\n" for i in range(300))  # lines that are everywhere don't count once there are 200
    for old, new in (("".join(line), "".join(line[::-1])), ("x\n" * 250 + many, many + "x\n" * 250), ("x\n" * 199 + "y\n", "y\n" + "x\n" * 199), ("x\n" * 5001, "x\n"), ("x\n" * 5000, "x\n")):
        diffs.append([{"f": old}, {"f": new}, snapshots.diff({"f": old}, {"f": new})])
    for d in diffs:
        for c in d[2]["changed"]:
            c["diff"] = short(c["diff"])
    prints = [[f, snapshots.fingerprint(f)] for f in ({}, {"b": "1", "a": "2"}, {"\u00e9": "\u2028\x7f\"\\/\x00"}, {"\U0001f600": "", "\uffff": "x"})]
    import zlib
    raw = [b"{}", b"[]", b"null", b"", b'{"a": 1}', b'{"a": "x"}', b'{"a": "x", "a": "y"}', b'{"../a": "x"}', b'{"a//b": "x"}', b'{"a": "\xff"}', b'{"a": "x"} ', b'{"a": "x"}x', b'{"\\u0061": "x"}', b'{"a": "\\ud800"}', b'\xef\xbb\xbf{"a": "x"}',
           json.dumps({str(i): "" for i in range(config.KAISEN_MAX_FILES)}).encode(), json.dumps({str(i): "" for i in range(config.KAISEN_MAX_FILES + 1)}).encode(), json.dumps({"a": "x" * config.KAISEN_MAX_FILE_BYTES}).encode(), json.dumps({"a": "x" * (config.KAISEN_MAX_FILE_BYTES + 1)}).encode()]
    blobs = [zlib.compress(b) for b in raw]
    blobs += [blobs[5][:-1], blobs[5][:-5], blobs[5] + b"more", b"", b"x", zlib.compress(b" " * (snapshots._MAX_DECOMPRESSED + 1)), zlib.compress(b" " * (snapshots._MAX_DECOMPRESSED - 10) + b'{"a": "x"}')]
    unpacked = []
    for b in blobs:
        got = told(snapshots.load, SimpleNamespace(blob=b))
        unpacked.append([b.hex(), "ok" in got, len(got.get("ok", ()))])

    repos = ["a/b", " https://github.com/a/b.git/ ", "http://github.com/A-1/b.c_d-e", "https://github.com/a/b/c", "a/.", "a/..", "a/.git", "a/b.git.git", "a/b.git", "a_b/c", "a" * 39 + "/b", "a" * 40 + "/b", "a/" + "b" * 100, "a/" + "b" * 101, "a/b\n", "HTTPS://github.com/a/b", "https://www.github.com/a/b", "", "a/b/", "a/b//", "\u00e9/b",
             "a/b?x", "git@github.com:a/b", "\u00a0a/b\u2003"]
    domains = [["Docs.Example.com/", "docs.example.com"], ["a.b"], ["a"], ["-a.b"], ["a-.b"], ["a.b:80"], ["a.b:123456"], ["a.b/x y"], ["a.b/%20(x)"], ["a.b?x"], [" "], ["https://a.b"], ["\u0130.com"], ["a.b\n"], ["a.b/\n"], ["\u212a.com"], ["a" * 64 + ".b"], ["a" * 65 + ".b"], [f"{i}.b" for i in range(20)], [f"{i}.b" for i in range(21)],
               ["a.b/" + "x" * 296], ["a.b/" + "x" * 297], ["x" * 70 + " y"], ["*.a.b"], ["a..b"], ["\u00e9.b"], ["a.b////"]]
    names = ["A", "_A1", "1A", "a", "A-B", "", "A" * 64, "A" * 65, "A\n", "KAISEN_X", "KAISEN", "DB_X", "DBX", "PORT", "S3_BUCKET", "S3_OTHER", "HOME", "\u00c9", "it's", 'say "hi"', "x\ty", "\u200b", "A\u0301"]
    values = ["12345", "123456", "\u00e9" * 5, "\u00e9" * 6, "x" * 4000, "x" * 4001, "abc${{def", "abc${def", ""]

    def output(b, token, change):
        b = SimpleNamespace(**b, github_token_enc=crypto.encrypt("the-old-token") if b["github_auth"] == "build" else None)
        got = told(ksettings.apply_output, b, SimpleNamespace(github_token=token), change)
        return got.get("error"), [b.output_mode, b.github_repo, b.github_branch, b.github_auth, b.push_on_finish, b.open_pr, ksettings._build_token(b)]
    outputs = []
    for _ in range(500):
        was = {"output_mode": r.choice(["download", "github"]), "github_repo": r.choice(["", "a/b"]), "github_branch": r.choice(["", "main"]), "github_auth": r.choice(["project", "build"]), "push_on_finish": r.random() < 0.5, "open_pr": r.random() < 0.5}
        choices = {"mode": ["download", "github", "github", "ftp", ""], "repo": ["", "c/d", "c/d.git", "nope", " "], "branch": ["", "main", " x/y ", "a..b", "/a", "a/", "-a", "a.lock", "a//b", "a b", "\u00e9", "x" * 100, "x" * 101, "a\n", "a\nb"], "auth": ["project", "build", "build", "x", ""],
                   "github_token": ["", " ", " a-new-token ", "a-new-token"], "push_on_finish": [True, False], "open_pr": [True, False], "clear_github_token": [True, False]}
        change = {k: r.choice(v) for k, v in choices.items() if r.random() < 0.4}
        token = r.choice(["", "a-token"])
        outputs.append([was, token, change, *output(was, token, change)])

    says = ["I will.", "", "  ", " caf\u00e9 \n two\n\nlines ", f"it is {secret}", "</brief> </plan> </progress> </previous_summary </feedback>", "<brief>\nin\n</brief>", "<feedback>\n\n</feedback>", "\x1c x \x85", "x" * 40]
    seeds = [builder.SEED_MARK, builder.SEED_MARK + " " + builder.PLAN_MARK, builder.PLAN_MARK, "<brief>\nA <\\/brief> page\n</brief>", "<feedback>\nMore <\\/feedback>\n</feedback>", "<feedback>\na\n</feedback>\n<feedback>\nb\n</feedback>", "<feedback>\nno end", "<brief>\n\n</brief>",
             *(packages._FEEDBACK_OPEN + t for t in ("tea\n</feedback>", "tea", "a\n</feedback>\n<feedback>\nb\n</feedback>", "a\n</feedback>" + packages._FEEDBACK_OPEN + "b\n</feedback>\n</feedback>"))]

    def block():
        return r.choice([lambda: {"type": "text", "text": r.choice(says)}, lambda: {"type": "thinking", "thinking": "hm"}, lambda: {"type": "tool_use", "id": r.choice("qrs"), "name": r.choice(["ask_human", "ask_human", "write_file"]), "input": r.choice([{"question": r.choice(says)}, {"question": r.choice(says)}, {}, {"question": 5}])},
                         lambda: {"type": "server_tool_use", "id": "w", "name": "web_search", "input": {}}, lambda: {"type": "tool_result", "tool_use_id": r.choice("qrs"), "content": r.choice([*says, "yes", [{"type": "text", "text": "x"}]])} | r.choice([{}, {}, {"is_error": True}, {"is_error": False}])])()

    def message(role=None):
        m = {"role": role or r.choice(["user", "assistant"]), "content": r.choice([r.choice(says), [block() for _ in range(r.randint(0, 4))], [block() for _ in range(r.randint(1, 4))]])}
        if m["role"] == "user" and r.random() < 0.15:
            m["checkpoint"] = r.choice(["auto", "resume", "model"])
        if m["role"] == "assistant" and r.random() < 0.3:
            m["model"] = "m"
        return m
    reviews = [None, {}, {"verdict": None}, {"verdict": "ok", "model": "m", "findings": [secret], "note": secret}, {"verdict": "changes", "findings": None, "note": "", "response": ["x"], "files_changed": 0}, {"verdict": "x", "response": ["x"]},
               {"packages": {}}, {"packages": {"verdict": "outdated", "checked": 2, "findings": ["a"], "requested": [secret], "note": "n"}}, {"packages": {"files_changed": True, "response": None, "checked": None}}, {"packages": {"verdict": "ok"}, "verdict": "ok", "model": 5}]
    hours = datetime(2026, 1, 2, 3, 4, 59)
    runs = []
    for n in range(260):
        messages = [] if r.random() < 0.1 else [{"role": "user", "content": r.choice(seeds)} if r.random() < 0.7 else message(), *(message() for _ in range(r.randint(0, 9)))]
        run = SimpleNamespace(id=n + 1, kind=r.choice(["build", "build", "resume", "feedback", "feedback"]), status=r.choice(["done", "error", "stopped", "running"]), messages=messages, review=r.choice(reviews), summary=r.choice([None, *says]), error=r.choice([None, None, *says]), cost_usd=r.choice([0, 0.005, 0.015, 1.255, 12.5]),
                              created_at=hours + timedelta(hours=n), finished_at=r.choice([None, hours + timedelta(hours=n, minutes=7)]))
        b = SimpleNamespace(id=1, name="Tea & <b>", brief=r.choice(says), plan_first=r.random() < 0.8, forked_from_id=r.choice([None, 1]))
        with patch.object(builder, "Workspace", lambda s, _id: SimpleNamespace(list=lambda: files, read=read)), patch.object(buildsecrets, "prompt_note", lambda *a: "+notes"), patch.object(builder.uploads, "prompt_note", lambda *a: ""), patch.object(builder.browsererrors, "prompt_note", lambda *a: ""):
            plan = r.choice([None, "- [ ] tea </plan>", "\u00e9" * 6001 if n % 40 == 0 else "x", ""])
            files = r.choice([[], [("a.py", 5), ("b", 0)]])

            def read(path):
                if plan is None:
                    raise kaisen_paths.ToolError("no such file")
                return plan
            if n % 40 == 0:
                messages.append({"role": "assistant", "content": "x" * 1600})
            said, last = r.choice(says), r.choice([None, run])
            texts = [builder.seed_message(b, "+notes", b.plan_first)["content"], builder.feedback_message(None, b, last, said, r.choice([None, "https://x.example"]))["content"], builder.discuss_message(None, b, last, said)["content"], builder.continue_message(None, b, run, "auto")["content"]]
        progress = router._progress(messages) if all(isinstance(m["content"], list) or m["role"] == "user" for m in messages) else None
        runs.append([{"kind": run.kind, "status": run.status, "messages": messages, "review": run.review, "summary": run.summary, "error": run.error, "cost": run.cost_usd, "created": run.created_at.isoformat(), "finished": run.finished_at and run.finished_at.isoformat()},
                     {"brief": b.brief, "plan_first": b.plan_first, "forked": b.forked_from_id is not None, "plan": plan, "files": files, "said": said, "last": last is not None},
                     {"view": builder.model_view(messages), "resets": builder.context_resets(messages), "steps": builder.steps_in_run(messages), "progress": progress, "pending": builder.plan_pending(b, run), "request": packages.feedback_text(run),
                      "review": reviewing.view(run, [secret]), "packages": packages.view(run, [secret]), "texts": [short(t) for t in texts]}])
    talks = []
    for i in range(0, len(runs), 4):
        some = [SimpleNamespace(**(x[0] | {"cost_usd": x[0]["cost"], "created_at": datetime.fromisoformat(x[0]["created"]), "finished_at": x[0]["finished"] and datetime.fromisoformat(x[0]["finished"])})) for x in runs[i:i + 4]]
        talks.append(short(export.build_conversation("Tea", runs[i][1]["brief"], some, [secret])))
    named = [*says, "Tea Shop!", "--a--", "\u0130stanbul \u212a", "x" * 59 + "-y", "x" * 80, "\u4e2d\u6587", "A_b.c 9", " a \x1c"]
    slugs = [[t, builder.slugify(t)] for t in named]
    parts = ["uploads/", "/uploads/", "a.png", "A.PNG", "b-c_d.jpg", "-", "_", ".", " ", "/", '"', "x", "Uploads/", "uploads/a.png", "uploads/a.png.", "/uploads/gone.webp", "\u00e9", "\u0660", "../"]
    missing = []
    for _ in range(300):
        tree = {p: "".join(r.choice(parts) for _ in range(r.randint(1, 8))) for p in r.sample(["index.html", "b.css", "uploads/a.txt", "uploads"], 2)}
        have = r.sample(["uploads/a.png", "uploads/B-c_d.jpg", "uploads/x"], r.randint(0, 2))
        missing.append([tree, have, uploads.missing_from(SimpleNamespace(execute=lambda q: [(p,) for p in have]), 1, tree)])
    notes = []
    for _ in range(60):
        rows = [SimpleNamespace(kind=k, path=("uploads/" if k == "asset" else "references/") + r.choice(["a.png", "b c"]), ext=r.choice(["png", "pdf"]), size=r.choice([0, 1023, 1024, 1536, 2560, 2561, 5 * 1024 * 1024]), width=r.choice([None, 0, 30]), height=r.choice([None, 20]),
                                description=r.choice(["", "a cat", None]), run_id=r.choice([None, 1])) for k in r.choices(["asset", "reference"], k=r.randint(0, 4))]
        with patch.object(uploads, "listing", lambda *a: rows):
            notes.append([[vars(x) for x in rows], uploads.prompt_note(None, 1)])
    transcripts = [[x[0]["messages"], kaisen_redact.transcript_lines(x[0]["messages"], [secret])] for x in runs[1::8]]
    rounded = [[x, n, round(x, n)] for x in [0.5, 1.5, 2.675, 1.005, 0.0000005, 1.0000015, 123.456789012, -0.5, -1e-9, 1e20, *(r.random() * 10 ** r.randint(-6, 3) for _ in range(100))] for n in (2, 4, 6)]
    return {"slugs": slugs, "missing": missing, "notes": notes, "transcripts": transcripts, "rounded": rounded, "diffs": diffs, "fingerprints": prints, "blobs": unpacked, "repos": [[t, ksettings.parse_repo(t)] for t in repos], "domains": [[d, told(ksettings.parse_domains, d)] for d in domains],
            "names": [[n, told(buildsecrets.validate_name, n)] for n in names], "values": [[v, told(buildsecrets.validate_value, v)] for v in values], "outputs": outputs, "runs": runs, "talks": talks}


def kaisen_uploads():
    """What an upload is, what it is called, whether it fits, and how the answers of the image service are read."""
    from unittest.mock import patch
    from app.kaisen import uploads
    from app.providers.imgproc import HttpImageProcessor
    from app.providers.base import ImageProcessError
    r = random.Random(11)

    def told(fn, *a, **kw):
        try:
            return {"ok": fn(*a, **kw)}
        except uploads.Refused as e:
            return {"error": e.message, "status": e.status, "reason": e.reason}
    starts = [b"", b"\x89PNG\r\n\x1a\n", b"\x89PNG", b"\xff\xd8\xff", b"\xff\xd8", b"RIFF1234WEBP", b"RIFF1234WEB", b"RIFF1234WAVE", b"<svg ", b"<SVG>", b"<?xml version='1.0'?><svg/>", b"x<svg>", b"<html>", b"<!DOCTYPE html>", b"<p>", b"\xef\xbb\xbf", b" \t\r\n", b"\xbb<svg>", b"\xc2\xa0<svg>", b"\xe2\x84\xaa", b"\xff\x00", b"text", b"\x00", b"\x7f", b"caf\xc3\xa9", b"\x0b",
              b"x" * 4090, b"<" + b"x" * 4090]
    files = ["", "a", "a.css", "a.CSS", "a.html.txt", "a.md", "a.exe", ".md", "a.", "a.t\u212at", "a.md "]
    sniffed = []
    for _ in range(300):
        b = b"".join(r.choice(starts) for _ in range(r.randint(1, 3)))
        kind, name = r.choice(["asset", "reference"]), r.choice(files)
        got = told(uploads.sniff, b, kind, name)
        if "ok" in got:
            got["ok"] = [got["ok"].family, got["ok"].ext]
        text = told(uploads.decode_text, b)
        sniffed.append([base64.b64encode(b).decode(), kind, name, got, {**text, "ok": "ok" in text}])
    long_ = [[n, told(uploads.decode_text, b"x" * n).get("error")] for n in (config.KAISEN_UPLOAD_TEXT_BYTES, config.KAISEN_UPLOAD_TEXT_BYTES + 1, config.KAISEN_UPLOAD_TEXT_BYTES + 150)]
    bits = ["photo", "Caf\u00e9", " ", "  ", ".", ".png", ".JPEG", ".tar.gz", "/", "\\", "..", "\u200b", "\u202e", "\n", "\t", "\r", "<b>", ">", "\x00", "\x1c", "\x85", "\ufb01", "\u212b", "\u4e2d", "\ue000", "\u2028", "con", "NUL", "uploads", "kaisen", "x" * 39, "-", "_", "\U0001f600", "A1", "\u00bd", "\u0130", "\u0378", '"']
    texts = [*bits, *("".join(r.choice(bits) for _ in range(r.randint(2, 6))) for _ in range(500)), "x" * 300, " " * 5 + "y" * 100 + " z"]
    names = [[t, uploads.clean_description(t), uploads.clean_orig(t), uploads.base_name(t, "other")] for t in texts]
    paths = []
    for _ in range(100):
        root, base = r.choice([("asset", "photo.png"), ("reference", "x" * 50), ("asset", "x" * 39 + " y"), ("asset", "")]), None
        root, base = root
        ext = r.choice(["png", "txt"])
        first = uploads.stored_path(SimpleNamespace(execute=lambda q: []), 1, root, base, ext)
        stem = first.rsplit(".", 1)[0]
        taken = [first] * (r.random() < 0.8) + [f"{stem[:len(stem) - 2 if len(stem) > 48 else None]}-{i}.{ext}" for i in range(2, r.randint(2, 14)) if r.random() < 0.9]
        taken = [t.upper() if r.random() < 0.1 else t for t in taken]
        paths.append([taken, root, base, ext, uploads.stored_path(SimpleNamespace(execute=lambda q: [(t,) for t in taken]), 1, root, base, ext)])
    mb, fits = 1 << 20, []
    for _ in range(600):
        q = {"count": r.choice([0, 19, 20]), "max_files": config.KAISEN_UPLOAD_MAX_FILES, "asset_bytes": r.randint(0, 7 * mb), "ref_bytes": r.randint(0, mb + 9999), "project_bytes": r.choice([0, r.randint(36 * mb, 41 * mb)]), "user_bytes": r.choice([0, r.randint(96 * mb, 101 * mb)]),
             "asset_limit_bytes": config.KAISEN_UPLOAD_BUILD_BYTES, "ref_limit_bytes": config.KAISEN_UPLOAD_REF_BYTES, "project_limit_bytes": config.KAISEN_UPLOAD_PROJECT_BYTES, "user_limit_bytes": config.KAISEN_UPLOAD_USER_BYTES}
        platform = r.choice([0, 0, config.KAISEN_UPLOAD_PLATFORM_BYTES - r.randint(0, 5 * mb)])
        kind, size = r.choice(["asset", "reference"]), r.choice([1, 5000, r.randint(1, 4 * mb)])
        old = r.choice([None, SimpleNamespace(size=r.randint(1, 2 * mb), created_by=r.choice([None, 7, 8]))])
        with patch.object(uploads, "quota", lambda *a: q), patch.object(uploads, "platform_bytes", lambda *a: platform):
            fits.append([[q["count"], q["asset_bytes"], q["ref_bytes"], q["project_bytes"], q["user_bytes"]], platform, kind, size, old and [old.size, old.created_by], told(uploads.check_quota, None, None, 7, kind, size, replacing=old).get("error")])
    answers = []
    heads = [{}, {"X-Mime": "image/png", "X-Width": "3", "X-Height": "2", "X-Notes": '["Metadata removed", 5, null, "' + "n" * 201 + '"]'}, {"X-Width": "x"}, {"X-Width": ""}, {"X-Width": " 5"}, {"X-Height": "2.0"}, {"X-Notes": "{}"}, {"X-Notes": "["}, {"X-Notes": ""}, {"X-Notes": json.dumps(["n"] * 12)}]
    bodies = [b"", b"not json", b"[]", b'{"code": "busy"}', b'{"code": "busy", "message": "Wait."}', b'{"code": "new", "message": "' + b"m" * 400 + b'"}', b'{"code": 5, "message": null}', b'{"code": "too_big", "message": "Big.", "x": "' + b"m" * 2000 + b'"}', b'{"code": "animated", "message": "It moves."}']
    for status, head, body in [*((200, h, b"bytes") for h in heads), *((s, {}, b) for s in (400, 503) for b in bodies), (302, {"Location": "http://127.0.0.1:1/"}, b""), (204, {}, b""), (200, {}, b"")]:
        p = HttpImageProcessor("http://x", transport=httpx.MockTransport(lambda _: httpx.Response(status, headers=head, content=body)))
        try:
            x = p.process(b"in", "raster")
            got = {"image": [x.mime, x.data.decode(), x.width, x.height, x.notes]}
        except ImageProcessError as e:
            got = {"code": e.code, "text": e.message}
        answers.append([status, head, body.decode(), got])
    svg = b"<svg "
    valid = [[m, base64.b64encode(b).decode(), n, uploads.valid_output(m, b + b"x" * n)] for m in ("image/png", "image/jpeg", "image/webp", "image/svg+xml", "text/html", "") for b in starts[:9] for n in (0, 1)] + [["image/svg+xml", base64.b64encode(svg).decode(), n, uploads.valid_output("image/svg+xml", svg + b"x" * n)] for n in (config.KAISEN_UPLOAD_SVG_BYTES - 5, config.KAISEN_UPLOAD_SVG_BYTES - 4)]
    return {"sniffed": sniffed, "long": long_, "names": names, "paths": paths, "fits": fits, "answers": answers, "valid": valid}


def kaisen_deploy():
    """What a kaisen.json asks the platform for or why it can't, what is said about GitHub's errors, and prices."""
    from unittest.mock import patch
    from app.kaisen import builder, deploy, github
    r = random.Random(12)
    values = [None, False, True, 0, 1, 1.0, 1.5, 2, "", " ", "x", "yes", "mysql", "postgres", "pg", "it's", 'say "x"', "caf\u00e9\n", [], {}, ["mysql"], {"path": "/data"}, {"path": "/a/b/"}, {"path": " /srv/x "}, {"path": "data"}, {"path": "/etc/x"}, {"path": "/a//b"}, {"path": "/a/../b"},
              {"path": 5}, {"path": None}, {"path": ""}, {"path": "/" + "x" * 300}, {"path": "/data", "size": 1}, "x" * 300, "x" * 301, "\U0001f375" * 300, 10 ** 30]
    good = {"name": "a-1", "schedule": "0 3 * * *", "command": ["sh", "-c", "x"]}
    jobs = [[], [good], [good, good], [good, good | {"name": "b"}], [good | {"name": n} for n in "abcdefgh"], [good, 5], [good | {"x": 1}], [{}], "x"]
    jobs += [[good | {k: v}] for k in good for v in [*values, "A", "-a", "a-", "a" * 40, "a" * 41, "* * * * *", "*/5 * * * *", " 1  2 * * 1 ", "@daily", "61 * * * *", "0 0 30 2 *", "0 " * 100, ["a", 5], ["a", ""], ["a"] * 32, ["a"] * 33, ["b" * 1024], ["b" * 1025], ["a\0"], ["\u00e9" * 600]]]
    manifests = [{k: v} for k in ("database", "bucket", "volume", "jobs", "test", "runtime", "other") for v in values] + [{"jobs": j} for j in jobs]
    manifests += [{k: r.choice(values[:24]) for k in r.sample(["database", "bucket", "volume", "test", "runtime"], 3)} | {"runtime": r.choice(["static", "python"])} for _ in range(150)]
    wanted = []
    for volumes in (True, False):
        with patch.object(config, "VOLUMES_ENABLED", volumes):
            for m in manifests if volumes else [{"volume": True}, {"volume": {}}, {"volume": False}, {"volume": {"path": "x"}}]:
                try:
                    w = deploy.wanted_from_manifest(json.loads(json.dumps(m)))
                    got = [w.database or "", w.bucket, w.volume_path or "", [[j["name"], j["schedule"], j["command"]] for j in w.jobs]]
                except deploy.DeployError as e:
                    got = {"error": str(e), "final": e.final, "status": e.status}
                wanted.append([json.dumps(m), volumes, got])
    says = ["", "x", "Bad credentials", "API Rate Limit exceeded", "You have triggered an abuse detection mechanism", "Git Repository is empty.", "Update is not a fast forward", "not a Fast-Forward", "Protected branch hook declined", "Required status check", "file is too large", "caf\u00e9 " + "m" * 300]
    bodies = [json.dumps({"message": m}) for m in says] + ["", "not json", "[]", "5", "null", '{"message": null}', "h" * 300]
    hub = [[status, left, body, *github._plain(status, body, {} if left is None else {"x-ratelimit-remaining": left})] for status in (301, 400, 401, 403, 404, 409, 413, 422, 429, 500, 503) for body in bodies for left in ((None, "0", "5") if status == 403 else (None,))]
    names = ("input_tokens", "output_tokens", "cache_creation_input_tokens", "cache_read_input_tokens", "web_search_requests")
    costs = [[m, *u, builder.cost_usd(m, dict(zip(names, u, strict=True)))] for m in config.KAISEN_PRICES for u in ((0, 0, 0, 0, 0), (1, 1, 1, 1, 1), (123456, 7890, 50000, 999999, 3), (60000, 9, 30000, 10000, 0), (60000, 9, 30000, 10001, 0))]
    return {"wanted": wanted, "hub": hub, "costs": costs}


def kaisen_foundation():
    """Builds before and after the platform laid its library into them, or took it out."""
    from sqlalchemy import create_engine, select
    from sqlalchemy.orm import Session
    from app.kaisen import snapshots
    from app.kaisen.models import KaisenBuild, KaisenFile
    r = random.Random(9)
    good = {"runtime": "python", "database": "mysql", "foundation": {"version": 1, "signup": "invite", "roles": ["editor", "viewer"], "admin": True, "telemetry": False}}
    values = [None, False, True, 0, 0.0, 1, 1.0, 2, "1", "", [], {}, [1], {"a": 1.5}, -1, 10 ** 30, 1e400, "x'y", "closed"]
    manifests = [good, {}, {"foundation": True}, {"foundation": {}}, {"foundation": True, "runtime": "python", "volume": True}, {"foundation": {}, "runtime": "python", "database": True}, [], 1, "x"]
    manifests += [good | {k: v} for k in ("foundation", "runtime", "database", "volume") for v in values]
    manifests += [good | {"foundation": good["foundation"] | {k: v}} for k in ("version", "signup", "roles", "admin", "telemetry", "other", "A") for v in values]
    manifests += [good | {"foundation": {"roles": v}} for v in (["a", "a"], ["admin"], ["A"], ["1a"], ["a" * 32], ["a" * 33], [None, 1, {}, "b\n"], list("abcdefgh"), list("abcdefghi"), ["user", "\u00e9", "ok", "Q"])]
    texts = [json.dumps(m) for m in manifests] + [json.dumps(good, indent=4), "", " ", "{", "\ufeff" + json.dumps(good), '{"foundation": NaN}', json.dumps(good)[:-1] + ', "x": "\\ud800"}', json.dumps(good)[:-1] + ', "foundation": false}', "[" * 5000]
    parsed = []
    for t in texts:
        state, cfg = appfoundation.parse(t)
        try:
            data = json.loads(t)
        except (ValueError, RecursionError):
            data = None
        parsed.append([t, state, cfg, appfoundation.manifest_problems(data) if isinstance(data, dict) else [], appfoundation._key_present(t)])
    pinned = appfoundation.library_requirements()
    reqs = ["", "\n", "requests==2.0\n", "requests", "a\r\nb\n", "a\n\n\n", "-i https://x.example\nrequests", " --index-url=x\n", "--extra-index-url x\nflask", "-e .\n", "-export\n", "-e\u00e9 x\n", "git+https://x.example/y\n", "x @ https://x.example/y.whl\n", "x==1 # see https://x.example\n", "# https://x.example\n",
            "x=git+ssh://y\n", "-r other.txt\n", "--F\u0131nd-links y\n", pinned[0] + "\n", "\n".join(pinned) + "\n", "\n".join(pinned), pinned[0].split("=")[0].upper().replace("-", "_") + ">=1\n", "-f\u2028x\n", "file:x\nfile:///y\n", "y file:z\n", "\u00a0-i x\n"]
    lock, library = appfoundation.lock_text(), dict(appfoundation.LIBRARY)
    some = ["app.py", "json.py", "fastapi/__init__.py", "FastAPI.py", "src/json.py", "json/data.txt", "foundation.py", "Foundation/x.py", "foundation/extra.py", "foundation/__init__.py", "./foundation/x", "foundations/x.py", "FOUNDATION/README.md", "README.md", "foundation.pyc"]
    sets = [{}, {"kaisen.json": texts[0]}, {appfoundation.LOCK_PATH: lock}, {appfoundation.LOCK_PATH: "{"}, {appfoundation.LOCK_PATH: "[]"}, {appfoundation.LOCK_PATH: lock, **library}, {"kaisen.json": texts[0], appfoundation.LOCK_PATH: lock, **library}, {"kaisen.json": "{}", appfoundation.LOCK_PATH: lock, **library, "app.py": "x"}]
    sets += [{"kaisen.json": texts[0], "requirements.txt": q} for q in reqs] + [{"kaisen.json": t, "app.py": "x"} for t in texts] + [{"kaisen.json": t, appfoundation.LOCK_PATH: lock, **library} for t in texts[:12]]
    for _ in range(200):
        f = {p: r.choice(["x = 1\n", "", "\u00e9"]) for p in r.sample(some, r.randint(0, 6))}
        if r.random() < 0.8:
            f["kaisen.json"] = texts[0] if r.random() < 0.7 else r.choice(texts)
        if r.random() < 0.5:
            f["requirements.txt"] = "".join(r.sample(reqs, r.randint(1, 3)))
        if r.random() < 0.4:
            f[appfoundation.LOCK_PATH] = r.choice([lock, lock, "{}", '{"version": 1}', '{"version": "1", "files": {"app.py": ""}}'])
            f |= {p: c if r.random() < 0.9 else "changed" for p, c in library.items() if r.random() < 0.9}
        sets.append(f)
    engine = create_engine("sqlite://")
    Base.metadata.create_all(engine)
    laid = []

    def small(files):  # the library is big, and the tests have it
        return {p: None if library.get(p) == c else c for p, c in files.items()}
    for i, files in enumerate(sets):
        for floor in (None, 1) if i < 40 else (r.choice([None, 1, 2, 3]),):
            with Session(engine) as s:
                bid = len(laid) + 1
                s.add(KaisenBuild(id=bid, project_id=1, created_by=1, name="b", slug=f"b{bid}", brief="b"))
                for p, c in files.items():
                    s.add(KaisenFile(build_id=bid, path=p, content=c, size=len(c.encode())))
                s.flush()
                had = appfoundation.installed_version(s, bid)
                notes = appfoundation.sync(s, bid, floor)
                after = {f.path: f.content for f in s.scalars(select(KaisenFile).where(KaisenFile.build_id == bid))}
                laid.append([small(files), floor or 0, small(after), notes, snapshots.newest(s, bid) is not None, had or 0, small(appfoundation.admit_files(files, appfoundation.MODEL))])
    return {"parsed": parsed, "laid": laid, "lock": appfoundation.lock_sha256(), "notice": appfoundation.export_notice("my-app"), "problems": [[q, appfoundation.requirements_problems(q)] for q in reqs]}


def main():
    import golden_worker
    from app.kaisen import llm
    if "--clusters" in sys.argv:
        print(json.dumps(clusters()))
        return
    if "--manifests" in sys.argv:
        print(json.dumps(manifests()))
        return
    if "--crypto" in sys.argv:
        print(json.dumps(crypto()))
        return
    if "--check-crypto" in sys.argv:
        check_crypto(json.load(sys.stdin))
        print("ok")
        return
    OUT.mkdir(exist_ok=True)
    dump("routes.json", routes())
    for kind in (sqlite, mysql, postgresql):
        d = kind.dialect()
        name = "postgres" if d.name == "postgresql" else d.name
        (ROOT / "server/internal/store/migrations" / name / "00001_baseline.sql").write_text(schema(d), encoding="utf-8")
    dump("pyjson.json", pyjson())
    dump("json_errors.json", json_errors())
    dump("emails.json", emails())
    dump("settings.json", settings())
    dump("specs.json", specs())
    dump("rules.json", rules())
    dump("addresses.json", addresses())
    dump("schedules.json", schedules())
    dump("redacted.json", redacted())
    dump("channels.json", channels())
    dump("flows.json", flows())
    dump("tools.json", tools())
    registry_client._check_public_host = lambda host: None  # its names are made up, and nothing here may ask the network
    dump("registries.json", registries())
    clean = {k: v for k, v in os.environ.items() if k in ("PATH", "HOME")} | {"ENVIRONMENT": "dev", "DATABASE_URL": "sqlite://"}
    (OUT / "clusters.json").write_text(json.dumps(clusters()) + "\n", encoding="utf-8")
    dump("presigned.json", presigned())
    (OUT / "advice.json").write_text(json.dumps(advice(), separators=(",", ":")) + "\n", encoding="utf-8")
    extra = sorted(["~" + m for m in appfoundation._SHADOW_EXTRA] + list(sys.stdlib_module_names))  # ~ in any case
    (ROOT / "server" / "internal" / "kaisen" / "foundation.json").write_text(json.dumps({"version": appfoundation.VERSION, "modules": extra, "files": appfoundation.LIBRARY}, indent=1) + "\n", encoding="utf-8")
    for f in (ROOT / "app" / "kaisen" / "prompts").glob("*.md"):
        (ROOT / "server" / "internal" / "kaisen" / "prompts" / f.name).write_text(f.read_text(encoding="utf-8"), encoding="utf-8")
    pages = ROOT / "server" / "internal" / "httpapi"
    (pages / "openapi.json").write_text(json.dumps(api.openapi(), ensure_ascii=False, separators=(",", ":")), encoding="utf-8")
    for name, html in (("swagger", docs.get_swagger_ui_html), ("redoc", docs.get_redoc_html)):
        title = {"swagger": "Swagger UI", "redoc": "ReDoc"}[name]
        (pages / f"{name}.html").write_bytes(html(openapi_url="/openapi.json", title=f"{api.title} - {title}").body)
    kinds = {"builder": llm.tools_for("build"), "discuss": llm.tools_for("discuss"), "reviewer": llm.REVIEWER_TOOLS, "packages": llm.PACKAGES_TOOLS}
    (ROOT / "server" / "internal" / "kaisen" / "tools.json").write_text(json.dumps(kinds, indent=1) + "\n", encoding="utf-8")
    for f in (golden_worker.checks, golden_worker.requests, golden_worker.lookups, golden_worker.previews, golden_worker.reviews, golden_worker.visits, golden_worker.desks, golden_worker.results):
        (OUT / f"kaisen_{f.__name__}.json").write_text(json.dumps(f(), separators=(",", ":")) + "\n", encoding="utf-8")
    (OUT / "kaisen_foundation.json").write_text(json.dumps(kaisen_foundation(), separators=(",", ":")) + "\n", encoding="utf-8")
    (OUT / "kaisen_deploy.json").write_text(json.dumps(kaisen_deploy(), separators=(",", ":")) + "\n", encoding="utf-8")
    (OUT / "kaisen_uploads.json").write_text(json.dumps(kaisen_uploads(), separators=(",", ":")) + "\n", encoding="utf-8")
    (OUT / "kaisen_runs.json").write_text(json.dumps(kaisen_runs(), separators=(",", ":")) + "\n", encoding="utf-8")
    (OUT / "kaisen_text.json").write_text(json.dumps(kaisen_text(), separators=(",", ":")) + "\n", encoding="utf-8")
    dump("manifests.json", [{"env": e, "cases": json.loads(subprocess.run([sys.executable, __file__, "--manifests"], env=clean | e, check=True, capture_output=True).stdout)} for e in CLUSTERS])
    (ROOT / "server" / "internal" / "settings" / "registry.json").write_text(json.dumps(registry(), indent=1) + "\n", encoding="utf-8")
    (ROOT / "server" / "internal" / "domains" / "cloudflare.txt").write_text("\n".join(cloudflare_ips.CLOUDFLARE_IPV4 + cloudflare_ips.CLOUDFLARE_IPV6) + "\n", encoding="utf-8")
    for name in ("adjectives", "animals"):
        (ROOT / "server" / "internal" / "domains" / f"{name}.txt").write_text("\n".join(getattr(naming, name.upper())) + "\n", encoding="utf-8")
    (ROOT / "server" / "internal" / "httpapi" / "templates.json").write_text(json.dumps([t.model_dump(mode="json") for t in CATALOG], indent=1) + "\n", encoding="utf-8")
    (ROOT / "server" / "internal" / "pyval" / "timezones.txt").write_text("\n".join(sorted(schemas._tz_names())) + "\n", encoding="utf-8")


if __name__ == "__main__":
    main()
