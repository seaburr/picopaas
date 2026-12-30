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
import json
import os
import sys
from pathlib import Path

os.environ.setdefault("ENVIRONMENT", "dev")
os.environ.setdefault("DATABASE_URL", "sqlite://")
ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT))

from cryptography.fernet import Fernet  # noqa: E402
from pydantic import EmailStr, TypeAdapter, ValidationError  # noqa: E402
from sqlalchemy.dialects import mysql, postgresql, sqlite  # noqa: E402
from sqlalchemy.schema import CreateIndex, CreateTable  # noqa: E402

from app import cloudflare_ips, config, platform_settings, schemas, security  # noqa: E402
from app.db import Base  # noqa: E402
from app.main import app as api  # noqa: E402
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
    (ROOT / "server" / "internal" / "settings" / "registry.json").write_text(json.dumps(registry(), indent=1) + "\n", encoding="utf-8")
    (ROOT / "server" / "internal" / "domains" / "cloudflare.txt").write_text("\n".join(cloudflare_ips.CLOUDFLARE_IPV4 + cloudflare_ips.CLOUDFLARE_IPV6) + "\n", encoding="utf-8")
    (ROOT / "server" / "internal" / "httpapi" / "templates.json").write_text(json.dumps([t.model_dump(mode="json") for t in CATALOG], indent=1) + "\n", encoding="utf-8")
    (ROOT / "server" / "internal" / "pyval" / "timezones.txt").write_text("\n".join(sorted(schemas._tz_names())) + "\n", encoding="utf-8")


if __name__ == "__main__":
    main()
