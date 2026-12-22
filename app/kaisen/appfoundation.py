"""The Kaisen app foundation, platform side (docs/design/kaisen-foundation.md sections 4 and 10).

A build opts in with a `foundation` object in kaisen.json. The platform then writes its own copy of the vendored library
(app/kaisen/foundation/python/foundation/) into the build's files under `foundation/`, plus a lock file with the sha256
of every file, and keeps `foundation/` and the lock out of the builder's reach at STORAGE level (K195): every writer
asks `check_path` (single path) or `admit_files` (a whole file set: restore, fork, import) with an actor, and every
path that could change the library re-runs `sync`. Hashes come from this platform copy, computed at import, never from
the build (a lock file inside a tampered tree proves nothing).

Two platform-generated passwords per build live in the build's secret rows under reserved `KAISEN_` names the human
can't set (`buildsecrets` hides them from every build-secret view); they are never sent to the model."""
import ast
import hashlib
import json
import posixpath
import re
import secrets
import sys
from datetime import datetime, timezone
from pathlib import Path

from sqlalchemy import select
from sqlalchemy.orm import Session

from app import config, crypto
from .models import KaisenBuild, KaisenFile, KaisenSecret
from .paths import ToolError

MODEL, PLATFORM = "model", "platform"  # who is writing
PROJECT_DIR = "foundation"
LOCK_PATH = ".kaisen-foundation.json"
NOTICE_PATH = "FOUNDATION-DEPLOY.md"  # added to a download or push only, never stored in the build
LIB_ROOT = Path(__file__).resolve().parent / "foundation" / "python" / "foundation"
_ROOT_NAMES = ("foundation", "foundation.py", "foundation.pyc", "foundation.so", "foundation.pyd")
PLATFORM_SECRETS = (config.KAISEN_FOUNDATION_ADMIN_SECRET, config.KAISEN_FOUNDATION_TEST_SECRET)
REFUSAL = ("refused: foundation/ and .kaisen-foundation.json belong to the platform (the app foundation library; you can "
           "read it but not change it). Extend it through its extension points instead (fd.audit.record, fd.admin_nav, "
           "register_migration, set_layout; see foundation/README.md), and put your own code in other files. A module "
           "named foundation next to the package is refused too.")


def _load_library() -> dict[str, str]:
    out = {}
    for p in sorted(LIB_ROOT.rglob("*")):
        rel = p.relative_to(LIB_ROOT)
        if p.is_file() and "__pycache__" not in rel.parts and p.suffix in (".py", ".md", ".txt"):
            out[f"{PROJECT_DIR}/{rel.as_posix()}"] = p.read_text(encoding="utf-8")
    return out


def _library_const(name: str):
    tree = ast.parse((LIB_ROOT / "config.py").read_text(encoding="utf-8"))
    for node in tree.body:
        if isinstance(node, ast.Assign) and any(isinstance(t, ast.Name) and t.id == name for t in node.targets):
            return ast.literal_eval(node.value)
    raise RuntimeError(f"foundation library has no {name}")


LIBRARY: dict[str, str] = _load_library()  # project path -> content, from the platform's own copy
HASHES: dict[str, str] = {p: hashlib.sha256(c.encode()).hexdigest() for p, c in LIBRARY.items()}
VERSION: int = int(_library_const("VERSION"))
TEST_USERNAME: str = str(_library_const("TEST_ACCOUNT_NAME"))
REQUIREMENTS_PATH = f"{PROJECT_DIR}/requirements.txt"


def lock_text(version: int = VERSION) -> str:
    return json.dumps({"version": version, "files": dict(sorted(HASHES.items()))}, indent=2, sort_keys=True) + "\n"


def lock_sha256(version: int = VERSION) -> str:
    """What boot.py checks `.kaisen-foundation.json` against: the platform's own copy, not the bundle's."""
    return hashlib.sha256(lock_text(version).encode()).hexdigest()


# ---------------------------------------------------------------- reserved paths


def is_reserved(path) -> bool:
    """`foundation/...` (first segment, case-insensitive, after normpath so `./foundation/x` and `foundation/` count),
    a root module named like the package, and the lock file."""
    if not isinstance(path, str):
        return False
    n = posixpath.normpath(path.replace("\\", "/"))
    first = n.lstrip("/").split("/")[0].lower()
    return first in _ROOT_NAMES or n.lower().lstrip("/") == LOCK_PATH


def _manifest(s: Session, build_id: int) -> str | None:
    return s.scalar(select(KaisenFile.content).where(KaisenFile.build_id == build_id, KaisenFile.path == "kaisen.json"))


def _key_present(text: str | None) -> bool:
    try:
        data = json.loads(text) if text else None
    except (ValueError, RecursionError):
        return False
    return isinstance(data, dict) and data.get("foundation") not in (None, False)


def protected(s: Session, build_id: int) -> bool:
    """True while the build asks for the foundation (kaisen.json key) or still holds its lock file."""
    if _key_present(_manifest(s, build_id)):
        return True
    return s.scalar(select(KaisenFile.id).where(KaisenFile.build_id == build_id, KaisenFile.path == LOCK_PATH)) is not None


def check_path(s: Session, build_id: int, path: str, actor: str) -> None:
    """The one gate for a single path on every writer (builder write/edit/delete, uploads, any rename). The model
    never touches reserved paths of a foundation build; the platform writer (`sync`) is the only actor that does."""
    if actor == MODEL and is_reserved(path) and protected(s, build_id):
        raise ToolError(REFUSAL)


def admit_files(files: dict[str, str], actor: str) -> dict[str, str]:
    """A whole incoming file set (restore, fork, GitHub import or reset): a set that turns the foundation on loses its
    reserved paths (sync lays the platform's copy afterwards), so a stored or imported tree can never carry a replaced,
    downgraded or extended library. A set without the key keeps its files, as for any build without the foundation."""
    if actor == PLATFORM or not _key_present(files.get("kaisen.json")):
        return dict(files)
    return {p: c for p, c in files.items() if not is_reserved(p)}


# ---------------------------------------------------------------- kaisen.json


def parse(text: str | None) -> tuple[str, dict | None]:
    """("off" | "invalid" | "on", normalized config). "invalid" = the key is there but unusable: nothing is written."""
    try:
        data = json.loads(text) if text else None
    except (ValueError, RecursionError):
        return "invalid", None
    if not isinstance(data, dict) or data.get("foundation") in (None, False):
        return "off", None
    raw = data["foundation"]
    if raw is True:
        raw = {}
    if not isinstance(raw, dict) or manifest_problems(data):
        return "invalid", None
    return "on", {"version": raw.get("version", VERSION), "signup": raw.get("signup", "closed"),
                  "roles": list(raw.get("roles", [])), "admin": raw.get("admin", True), "telemetry": raw.get("telemetry", True)}


_ROLE = re.compile(config.KAISEN_FOUNDATION_ROLE_PATTERN)


def manifest_problems(data: dict) -> list[str]:
    """Plain-language problems with kaisen.json's "foundation" key (empty when it is absent or fine)."""
    if "foundation" not in data or data["foundation"] in (None, False):
        return []
    raw = data["foundation"]
    if raw is True:
        raw = {}
    out: list[str] = []
    if not isinstance(raw, dict):
        return ['kaisen.json "foundation" must be an object like {"version": 1, "signup": "closed"}']
    unknown = sorted(set(raw) - {"version", "signup", "roles", "admin", "telemetry"})
    if unknown:
        out.append(f'kaisen.json "foundation" has unknown key(s): {", ".join(map(str, unknown))}')
    v = raw.get("version", VERSION)
    if isinstance(v, bool) or v not in config.KAISEN_FOUNDATION_VERSIONS:
        out.append(f'kaisen.json "foundation" version must be one of {", ".join(map(str, config.KAISEN_FOUNDATION_VERSIONS))} (got {v!r})')
    if raw.get("signup", "closed") not in config.KAISEN_FOUNDATION_SIGNUPS:
        out.append(f'kaisen.json "foundation" signup must be one of {", ".join(config.KAISEN_FOUNDATION_SIGNUPS)}')
    roles = raw.get("roles", [])
    if not isinstance(roles, list) or len(roles) > config.KAISEN_FOUNDATION_ROLES_MAX:
        out.append(f'kaisen.json "foundation" roles must be a list of at most {config.KAISEN_FOUNDATION_ROLES_MAX} names')
    else:
        bad = [r for r in roles if not isinstance(r, str) or not _ROLE.fullmatch(r) or r in config.KAISEN_FOUNDATION_ROLE_RESERVED]
        if bad:
            out.append('kaisen.json "foundation" roles must look like "editor" (lowercase letters, digits, underscore, at most '
                       f'32 characters, starting with a letter; {", ".join(config.KAISEN_FOUNDATION_ROLE_RESERVED)} always exist): '
                       f'{", ".join(map(repr, bad[:3]))}')
        if len({r for r in roles if isinstance(r, str)}) != len([r for r in roles if isinstance(r, str)]):
            out.append('kaisen.json "foundation" roles must not repeat a name')
    for k in ("admin", "telemetry"):
        if k in raw and not isinstance(raw[k], bool):
            out.append(f'kaisen.json "foundation" {k} must be true or false')
    if data.get("runtime", "static") != "python":
        out.append('kaisen.json "foundation" needs "runtime": "python" (the first version is Python/FastAPI)')
    if not any(data.get(k) not in (None, "", False) for k in ("database", "volume")):
        out.append('kaisen.json "foundation" needs a "database" or a "volume" (accounts and sessions are stored there)')
    return out


def enabled(s: Session, build_id: int) -> bool:
    return parse(_manifest(s, build_id))[0] == "on"


def max_steps(s: Session, build_id: int) -> int:
    return config.KAISEN_MAX_STEPS_PER_RUN_FOUNDATION if enabled(s, build_id) else config.KAISEN_MAX_STEPS_PER_RUN


# ---------------------------------------------------------------- shadowing and requirements checks (10.2 item 5)

_SHADOW_EXTRA = ("sitecustomize", "usercustomize", "fastapi", "starlette", "sqlalchemy", "jinja2", "pydantic", "pymysql",
                 "psycopg", "psycopg_binary", "uvicorn", "anyio", "h11", "click", "typing_extensions", "annotated_types",
                 "greenlet", "idna", "sniffio", "pkg_resources", "setuptools", "pip", "foundation")
_REQ_BAD = re.compile(r"^\s*(?:-i\b|--index-url\b|--extra-index-url\b|-f\b|--find-links\b|-e\b|--editable\b|git\+|hg\+|svn\+|bzr\+)", re.I)
_REQ_URL = re.compile(r"(?:^|[\s@=])(?:git\+|hg\+|svn\+|https?://|file:|ssh://)", re.I)
_REQ_NAME = re.compile(r"^\s*([A-Za-z0-9][A-Za-z0-9._-]*)")


def shadow_problem(path: str) -> str | None:
    """A root module or package named like a standard-library or foundation-dependency module would replace it at import."""
    first = path.split("/")[0]
    if "/" in path:
        stem = first if path.endswith(".py") else ""
    elif first.endswith(".py"):
        stem = first[:-3]
    else:
        return None
    if stem and (stem in sys.stdlib_module_names or stem.lower() in _SHADOW_EXTRA):
        return (f'"{path}" would shadow the Python module "{stem}" (the app imports it, so yours replaces it). '
                "Pick another name for your own module.")
    return None


def requirement_name(line: str) -> str | None:
    m = _REQ_NAME.match(line)
    return re.sub(r"[-_.]+", "-", m.group(1)).lower() if m and not line.lstrip().startswith(("#", "-")) else None


def library_requirements() -> list[str]:
    return [ln.strip() for ln in LIBRARY[REQUIREMENTS_PATH].splitlines() if ln.strip() and not ln.strip().startswith("#")]


def requirements_problems(content: str) -> list[str]:
    out = []
    for no, ln in enumerate(content.splitlines(), 1):
        if _REQ_BAD.match(ln) or (requirement_name(ln) is not None and _REQ_URL.search(ln)):
            out.append(f"requirements.txt line {no}: index URLs, find-links, editable installs and git or URL sources "
                       "are not allowed with the foundation (a package from anywhere else could replace a dependency it relies on)")
    have = {requirement_name(ln) for ln in content.splitlines()}
    missing = [ln for ln in library_requirements() if requirement_name(ln) not in have]
    if missing:
        out.append("requirements.txt is missing the foundation's pinned dependencies: " + ", ".join(missing)
                   + " (the platform adds them back on the next deploy; keep them)")
    return out


def check_problems(path: str, content: str) -> list[str]:
    """Extra write-time WARNINGs for a foundation build (called by checks.check)."""
    out = []
    if (p := shadow_problem(path)):
        out.append(p)
    if path == "requirements.txt":
        out += requirements_problems(content)
    return out


# ---------------------------------------------------------------- the platform writer


def _set(s: Session, build_id: int, rows: dict[str, KaisenFile], path: str, content: str) -> bool:
    row = rows.get(path)
    if row is None:
        s.add(KaisenFile(build_id=build_id, path=path, content=content, size=len(content.encode())))
        return True
    if row.content != content:
        row.content, row.size = content, len(content.encode())
        return True
    return False


def _hostile_requirement(line: str) -> bool:
    return bool(_REQ_BAD.match(line) or (requirement_name(line) is not None and _REQ_URL.search(line)))


def strip_requirements(current: str) -> tuple[str, list[str]]:
    """K220: drop index URLs, find-links, editable installs and URL or git sources; returns (text, dropped lines)."""
    keep, dropped = [], []
    for ln in current.splitlines():
        (dropped if _hostile_requirement(ln) else keep).append(ln)
    return ("\n".join(keep) + "\n" if keep else ""), dropped


def _append_requirements(current: str | None) -> str | None:
    lines = (current or "").splitlines()
    have = {requirement_name(ln) for ln in lines}
    add = [ln for ln in library_requirements() if requirement_name(ln) not in have]
    if not add:
        return None
    text = (current or "").rstrip("\n")
    return (text + "\n" if text else "") + "\n".join(add) + "\n"


def installed_version(s: Session, build_id: int) -> int | None:
    text = s.scalar(select(KaisenFile.content).where(KaisenFile.build_id == build_id, KaisenFile.path == LOCK_PATH))
    try:
        v = json.loads(text)["version"] if text else None
    except (ValueError, KeyError, TypeError):
        return None
    return v if isinstance(v, int) else None


def sync(s: Session, build_id: int, floor: int | None = None) -> list[str]:
    """Lay the platform's copy of the library into the build (or take it out again when kaisen.json lost the key).
    Idempotent. `floor` = the version the build had before a restore or import: the foundation never goes down, so a
    manifest asking for less is raised to it. Returns plain notes for the builder; flushes, never commits."""
    rows = {r.path: r for r in s.scalars(select(KaisenFile).where(KaisenFile.build_id == build_id))}
    state, cfg = parse(rows["kaisen.json"].content if "kaisen.json" in rows else None)
    notes: list[str] = []
    if state == "invalid":
        return notes
    if state == "off":
        lock = rows.get(LOCK_PATH)
        if lock is not None:
            try:
                owned = set(json.loads(lock.content).get("files", {}))
            except (ValueError, AttributeError):
                owned = set()
            for p in owned | {LOCK_PATH}:
                if p in rows:
                    s.delete(rows[p])
            s.flush()
            notes.append("The foundation was taken out because kaisen.json no longer has a \"foundation\" key.")
        return notes
    version = cfg["version"]
    if floor is not None and floor > version and floor in config.KAISEN_FOUNDATION_VERSIONS:
        data = json.loads(rows["kaisen.json"].content)
        data["foundation"] = {**(data["foundation"] if isinstance(data["foundation"], dict) else {}), "version": floor}
        _set(s, build_id, rows, "kaisen.json", json.dumps(data, indent=2) + "\n")
        version = floor
        notes.append(f"kaisen.json asked for an older foundation than this build had; it was raised to version {floor}.")
    clashing = [p for p in rows if is_reserved(p) and p not in LIBRARY and p != LOCK_PATH]
    shadowing = sorted(p for p in rows if p not in clashing and p not in LIBRARY and p != LOCK_PATH and shadow_problem(p))  # K220
    bad_req = False
    if "requirements.txt" in rows:
        bad_req = strip_requirements(rows["requirements.txt"].content)[0] != rows["requirements.txt"].content
    gone = []
    if clashing or shadowing or bad_req:  # K208: the builder's own files are about to go: keep a restore point first
        from . import snapshots  # late: snapshots imports this module
        snapshots.take(s, build_id, "before_foundation")
    for p in clashing:
        gone.append(p)
        s.delete(rows[p])
    for p in shadowing:
        s.delete(rows.pop(p))
    dropped: list[str] = []
    if bad_req:
        text, dropped = strip_requirements(rows["requirements.txt"].content)
        _set(s, build_id, rows, "requirements.txt", text)
    changed = False
    for p, c in LIBRARY.items():
        changed |= _set(s, build_id, rows, p, c)
    changed |= _set(s, build_id, rows, LOCK_PATH, lock_text(version))
    req = _append_requirements(rows["requirements.txt"].content if "requirements.txt" in rows else None)
    if req is not None:
        changed |= _set(s, build_id, rows, "requirements.txt", req)
        notes.append("requirements.txt now lists the foundation's pinned dependencies.")
    if gone:
        notes.append("These files clashed with the foundation and were removed (a restore point was taken first): "
                     + ", ".join(sorted(gone)))
    if shadowing:
        notes.append("These files were removed because their names would replace a module the app imports (a restore point "
                     "was taken first; pick another name): " + ", ".join(shadowing))
    if dropped:
        notes.append("These requirements.txt lines were removed (index URLs, find-links, editable installs and git or URL "
                     "sources are not allowed with the foundation; use a pinned name==version): " + "; ".join(d.strip() for d in dropped))
    if changed or shadowing or dropped:
        notes.insert(0, "The platform wrote the app foundation into foundation/ (read foundation/README.md before using it).")
    s.flush()
    return notes


# ---------------------------------------------------------------- platform passwords


def _platform_row(s: Session, build_id: int, name: str) -> KaisenSecret | None:
    return s.scalar(select(KaisenSecret).where(KaisenSecret.build_id == build_id, KaisenSecret.name == name))


def platform_secret(s: Session, build_id: int, name: str) -> str | None:
    row = _platform_row(s, build_id, name)
    return (crypto.try_decrypt(row.value_enc) or None) if row is not None else None


def platform_values(s: Session, build_id: int) -> dict[str, str]:
    return {n: v for n in PLATFORM_SECRETS if (v := platform_secret(s, build_id, n))}


def drop_test_secret(s: Session, build_id: int) -> None:
    """K206: a build that used the web keeps no stored test password (the next deploy drops the account too)."""
    row = _platform_row(s, build_id, config.KAISEN_FOUNDATION_TEST_SECRET)
    if row is not None:
        s.delete(row)
        s.flush()


def ensure_secrets(s: Session, b: KaisenBuild) -> dict[str, str]:
    """The values a deploy passes as app secrets. Generated once per build, kept encrypted, never sent to the model.
    The test account password exists only while the build has not used the web (K196)."""
    if not enabled(s, b.id):
        return {}
    if b.used_web:
        drop_test_secret(s, b.id)
    out = {}
    names = [config.KAISEN_FOUNDATION_ADMIN_SECRET] + ([] if b.used_web else [config.KAISEN_FOUNDATION_TEST_SECRET])
    for name in names:
        value = platform_secret(s, b.id, name)
        if value is None:
            value = secrets.token_urlsafe(config.KAISEN_FOUNDATION_PASSWORD_BYTES)
            row = _platform_row(s, b.id, name)
            enc = crypto.encrypt(value)
            if row is None:
                s.add(KaisenSecret(build_id=b.id, name=name, value_enc=enc, updated_by=None, updated_at=_now()))
            else:
                row.value_enc, row.updated_at = enc, _now()
            s.flush()
        out[name] = value
    return out


def _now() -> datetime:
    return datetime.now(timezone.utc).replace(tzinfo=None)


def export_notice(slug: str) -> str:
    """Added to a download or GitHub push of a foundation build: the platform's test account and passwords stay behind."""
    return (f"# Running {slug} outside PicoPaaS\n\n"
            "This app uses the PicoPaaS app foundation (foundation/). Before the first start, set:\n\n"
            "- `FOUNDATION_ADMIN_PASSWORD`: at least 16 characters; creates the first account `admin` (it must change the "
            "password at its first sign-in).\n"
            "- `FOUNDATION_TRUSTED_PROXIES`: how many reverse proxies sit in front of the app (default 0; `1` behind one proxy).\n"
            "- a database through `DATABASE_URL`, or `DB_*` variables.\n\n"
            "The platform's own test account and its password are not part of this export; without "
            "`KAISEN_FOUNDATION_TEST_PASSWORD` the account does not exist. Read foundation/README.md for the rest.\n")
