#!/usr/bin/env python3
"""PicoPaaS CLI. Env: PICOPAAS_URL (default https://platform.picopaas.xyz), PICOPAAS_TOKEN (pp_sk_ API key)."""
import argparse
import json
import os
import re
import shlex
import sys
import time
from datetime import datetime, timezone
from typing import List, Optional

import httpx

DEFAULT_URL = "https://platform.picopaas.xyz"


class CliError(Exception):
    pass


TIMEOUT_S = 30
_TRANSPORT: Optional[httpx.BaseTransport] = None  # tests inject one for the presigned-URL transfer
_VERBOSE = False
_PROJECT: Optional[str] = None  # --project / PICOPAAS_PROJECT: slug, name or id of the project to work in
_POLL_S = 3  # seconds between checks while a backup download is being prepared
_DOWNLOAD_WAIT_S = 20 * 60
_RUN_GRACE_S = 120  # how long past the run's own time limit the CLI keeps waiting for its status
# What the UI calls these states (the API keeps the raw values).
_STATUS_WORDS = {"error": "failed", "pending": "queued"}


def _base_url() -> str:
    return os.environ.get("PICOPAAS_URL", DEFAULT_URL).rstrip("/")


def _client(transport: Optional[httpx.BaseTransport] = None) -> httpx.Client:
    token = os.environ.get("PICOPAAS_TOKEN")
    if not token:
        raise CliError(
            f"PICOPAAS_TOKEN is not set. Create an API key at {_base_url()}/keys and run: "
            "export PICOPAAS_TOKEN=pp_sk_..."
        )
    if not re.fullmatch(r"[!-~]+([ \t]+[!-~]+)*", token):  # httpx would refuse it with an error that shows the key
        raise CliError("PICOPAAS_TOKEN has a space, a line break or another character that an API key can't have. Set it again.")
    return httpx.Client(
        base_url=_base_url(),
        headers={"Authorization": f"Bearer {token}"},
        timeout=TIMEOUT_S,
        transport=transport,
    )


def _detail(resp: httpx.Response) -> str:
    try:
        detail = resp.json().get("detail")
    except Exception:
        detail = None
    if isinstance(detail, list):  # FastAPI validation errors
        detail = "; ".join(_validation_line(d) for d in detail)
    return str(detail or resp.text or resp.reason_phrase)


def _validation_line(d) -> str:
    if not isinstance(d, dict):
        return str(d)
    loc = [str(p) for p in d.get("loc", []) if p != "body"]
    msg = str(d.get("msg", d)).removeprefix("Value error, ")
    return f"{'.'.join(loc)}: {msg}" if loc else msg


def _network_error(exc: httpx.HTTPError) -> str:
    url = _base_url()
    if isinstance(exc, httpx.TimeoutException):
        return f"Timed out after {TIMEOUT_S}s waiting for {url}. Try again, and check PICOPAAS_URL."
    reason = str(exc).strip()
    cause = f"{exc.__class__.__name__}: {reason}" if reason else exc.__class__.__name__
    return f"Can't reach {url} ({cause}). Check your network and PICOPAAS_URL."


def _http_error(resp: httpx.Response) -> str:
    code, detail = resp.status_code, _detail(resp)
    if code == 401:
        msg = (f"Not logged in. Your PICOPAAS_TOKEN is missing, wrong or revoked. "
               f"Create a new key at {_base_url()}/keys.")
    elif code >= 500:
        msg = f"PicoPaaS had a problem ({code}): {detail} Try again; if it keeps happening, tell an administrator."
    else:
        msg = detail  # 4xx details are written to be read as-is (what happened, why, what to do)
    return f"{code}: {msg}" if _VERBOSE and code != 401 else msg


def _request(c: httpx.Client, method: str, path: str, **kw) -> httpx.Response:
    try:
        resp = c.request(method, path, **kw)
    except httpx.HTTPError as exc:
        raise CliError(_network_error(exc))
    if resp.status_code >= 400:
        raise CliError(_http_error(resp))
    return resp


def _resolve_project(c: httpx.Client, ref: str) -> dict:
    """A project the caller belongs to, by slug, name or id ("personal" = your personal project)."""
    mine = _request(c, "GET", "/projects").json()
    for p in mine:
        if ref == "personal" and p["is_personal"] or ref in (p["slug"], str(p["id"])):
            return p
    named = [p for p in mine if p["name"].lower() == ref.lower()]
    if len(named) == 1:
        return named[0]
    raise CliError(f"No project {ref} (or its name is ambiguous). Run `picopaas projects` to see your projects and their slugs.")


def _find_app(c: httpx.Client, name: str) -> dict:
    path = "/apps"
    if _PROJECT:
        path = f"/apps?project_id={_resolve_project(c, _PROJECT)['id']}"
    hits = [a for a in _request(c, "GET", path).json() if a["name"] == name]
    if len(hits) > 1:
        raise CliError(f"More than one of your projects has an app named {name}. Pick one with --project <slug> "
                       "(or PICOPAAS_PROJECT); `picopaas projects` lists the slugs.")
    if hits:
        return hits[0]
    raise CliError(f"No app named {name}. Run `picopaas apps` to see your apps.")


def _parse_secrets(pairs: List[str]) -> dict:
    out = {}
    for p in pairs:
        if "=" not in p:
            raise CliError(f'--secret needs NAME=value, for example --secret API_KEY=abc123 (got "{p}").')
        k, v = p.split("=", 1)
        out[k] = v
    return out


def _word(status: str) -> str:
    return _STATUS_WORDS.get(status, status)


def _retry_text(retry_at: Optional[str]) -> Optional[str]:
    if not retry_at:
        return None
    try:
        when = datetime.fromisoformat(retry_at.replace("Z", "+00:00"))
    except ValueError:
        return retry_at
    if when.tzinfo is None:
        when = when.replace(tzinfo=timezone.utc)
    secs = int((when - datetime.now(timezone.utc)).total_seconds())
    if secs <= 0:
        return "any moment now"
    mins = (secs + 59) // 60
    return f"in about {mins} min" if mins > 1 else "in under a minute"


def _ago_text(iso: str) -> str:
    try:
        when = datetime.fromisoformat(iso.replace("Z", "+00:00"))
    except ValueError:
        return iso
    if when.tzinfo is None:
        when = when.replace(tzinfo=timezone.utc)
    secs = max(0, int((datetime.now(timezone.utc) - when).total_seconds()))
    if secs < 60:
        return "just now"
    if secs < 3600:
        return f"{secs // 60} min ago"
    return f"{secs // 3600} h ago"


def cmd_apply(c, args) -> None:
    try:
        with open(args.file, encoding="utf-8") as f:
            text = f.read()
    except OSError as exc:
        raise CliError(f"Can't read {args.file}: {(exc.strerror or 'unknown error').lower()}. Check the path passed to -f.")
    body = {"spec": text, "secrets": _parse_secrets(args.secret)}
    if _PROJECT:
        body["project"] = _resolve_project(c, _PROJECT)["slug"]
    r = _request(c, "POST", "/apps/spec", json=body).json()
    verb = "Created" if r["created"] else "Updated"
    word = _word(r["status"])
    url = f"https://{r['hostname']}"
    if r["status"] == "error":
        print(f"{verb} {r['name']}, but it {word}: {r.get('status_detail') or 'no reason given'}")
    elif r["status"] == "running":
        print(f"{verb} {r['name']} ({word}) at {url}")
    else:
        print(f"{verb} {r['name']} ({word}). It'll be live in about a minute at {url}")
    print(f"Check progress: picopaas status {r['name']}")


def cmd_projects(c, args) -> None:
    rows = [("SLUG", "NAME", "ROLE", "APPS", "MEMBERS")] + [
        (p["slug"], p["name"], p["role"], f"{p['app_count']}/{p['app_limit_effective']}", str(p["member_count"]))
        for p in _request(c, "GET", "/projects").json()]
    widths = [max(len(r[i]) for r in rows) for i in range(5)]
    for r in rows:
        print("  ".join(v.ljust(w) for v, w in zip(r, widths)).rstrip())


def cmd_apps(c, args) -> None:
    path = f"/apps?project_id={_resolve_project(c, _PROJECT)['id']}" if _PROJECT else "/apps"
    apps = _request(c, "GET", path).json()
    if not apps:
        print("No apps yet. Create one with: picopaas apply -f app.yaml")
        return
    rows = [("NAME", "URL", "STATUS")] + [(a["name"], f"https://{a['hostname']}", _word(a["status"])) for a in apps]
    widths = [max(len(r[i]) for r in rows) for i in range(3)]
    for r in rows:
        print("  ".join(v.ljust(w) for v, w in zip(r, widths)).rstrip())


def cmd_status(c, args) -> None:
    a = _find_app(c, args.name)
    health = a.get("health_check_path") if a.get("health_check_enabled") else "off"
    lines = [
        ("name", a["name"]),
        ("url", f"https://{a['hostname']}"),
        ("status", _word(a["status"])),
    ]
    if a.get("status_detail"):
        lines.append(("detail", a["status_detail"]))
    retry = _retry_text(a.get("retry_at"))
    if retry:
        lines.append(("retry", retry))
    ev = a.get("last_event")
    if ev:
        lines.append(("event", f"{_ago_text(ev['at'])}: {ev['message']}"))
    lines += [("image", a["image"]), ("health", health or "off")]
    if (a.get("replicas") or 1) > 1:
        lines.append(("replicas", str(a["replicas"])))
    if a.get("volume"):
        v = a["volume"]
        lines.append(("volume", f"{v['size_gi']} GiB at {v['mount_path']}" + (f" ({v['phase']})" if v.get("phase") else "")))
    if a.get("want_db"):
        lines.append(("engine", "PostgreSQL" if a.get("db_engine") == "pg" else "MySQL"))
    for label, key, name in (("database", "db", "Database"), ("storage", "storage", "Storage")):
        u = (a.get("quota") or {}).get(key)
        if u:
            mb = lambda n: f"{n / 1024 / 1024:.1f}"  # noqa: E731
            text = f"{mb(u['size_bytes'])} / {mb(u['limit_bytes'])} MB"
            if u["over_quota"]:
                hint = "delete rows or drop tables" if key == "db" else "picopaas storage-delete " + a["name"] + " --all"
                text += f"  OVER CAP, read-only ({hint})"
            lines.append((label, text))
    for k, v in lines:
        print(f"{k + ':':<9} {v}")


def cmd_rotate(c, args) -> None:
    a = _find_app(c, args.name)
    target = "db" if args.db else "storage"
    _request(c, "POST", f"/apps/{a['id']}/rotate-credentials", json={"target": target})
    what = "database password" if target == "db" else "storage bucket keys"
    print(f"Rotated the {what} for {a['name']}. The app is restarting.")


def cmd_storage_delete(c, args) -> None:
    a = _find_app(c, args.name)
    body = {"all": True} if args.all else {"prefix": args.prefix}
    r = _request(c, "POST", f"/apps/{a['id']}/storage/delete", json=body).json()
    left = r["size_bytes"] / 1024 / 1024
    print(f"Deleted {r['deleted']} objects from {a['name']}'s bucket ({left:.1f} MB left).")
    if r.get("truncated"):
        print("More objects remain. Run the command again to continue.")
    if r.get("over_quota"):
        print("The bucket is still over its cap, so it stays read-only.")
    else:
        print("Writes are restored; the app restarts to pick up the new keys.")

def _presign(c, a: dict, body: dict) -> dict:
    return _request(c, "POST", f"/apps/{a['id']}/storage/presign", json=body).json()


def _chunks(f, size: int = 1024 * 1024):
    while True:
        b = f.read(size)
        if not b:
            return
        yield b


def cmd_storage_upload(c, args) -> None:
    a = _find_app(c, args.name)
    try:
        size = os.path.getsize(args.file)
    except OSError as exc:
        raise CliError(f"Can't read {args.file}: {exc.strerror or exc}")
    if size == 0:
        raise CliError(f"{args.file} is empty; nothing to upload.")
    key = args.key or os.path.basename(args.file)
    p = _presign(c, a, {"method": "PUT", "key": key, "content_length": size})
    headers = dict(p.get("headers") or {})
    headers["Content-Length"] = str(size)
    # The presigned URL is signed and points at Spaces, so it gets a plain client with no PicoPaaS token.
    with httpx.Client(timeout=None, transport=_TRANSPORT) as raw, open(args.file, "rb") as f:
        try:
            resp = raw.put(p["url"], content=_chunks(f), headers=headers)
        except httpx.HTTPError as exc:
            raise CliError(f"Upload failed ({exc.__class__.__name__}). Request a new link by running the command again.")
    if resp.status_code >= 300:
        raise CliError(f"Upload was rejected by the storage service ({resp.status_code}). "
                       "The link may have expired or the file size changed; try again.")
    print(f"Uploaded {args.file} ({_mb(size)} MB) to {a['name']}'s bucket as {p.get('key', key)}.")


def cmd_storage_download(c, args) -> None:
    a = _find_app(c, args.name)
    p = _presign(c, a, {"method": "GET", "key": args.key})
    out = args.output or os.path.basename(args.key.rstrip("/")) or "download"
    total = 0
    with httpx.Client(timeout=None, transport=_TRANSPORT) as raw:
        try:
            with raw.stream("GET", p["url"]) as resp:
                if resp.status_code >= 300:
                    raise CliError("No such object, or the link was rejected" f" ({resp.status_code}). Check the key.")
                with open(out, "wb") as f:
                    for b in resp.iter_bytes():
                        f.write(b)
                        total += len(b)
        except httpx.HTTPError as exc:
            raise CliError(f"Download failed ({exc.__class__.__name__}). Try again.")
    print(f"Downloaded {args.key} ({_mb(total)} MB) to {out}.")


def _mb(n) -> str:
    return f"{n / 1024 / 1024:.1f}"


def cmd_logs(c, args) -> None:
    a = _find_app(c, args.name)
    params = {"tail": args.tail}
    if args.pod:
        params["pod"] = args.pod
    r = _request(c, "GET", f"/apps/{a['id']}/logs", params=params).json()
    for line in r.get("lines") or []:
        print(line)
    if r.get("note"):
        print(f"note: {r['note']}", file=sys.stderr)
    if len(r.get("pods") or []) > 1 and not args.pod:
        print(f"note: {len(r['pods'])} pods; pick one with --pod ({', '.join(r['pods'])}).", file=sys.stderr)


def _argv(raw: Optional[List[str]]) -> List[str]:
    """The user's command, without a leading `--` (older versions of argparse leave it in)."""
    argv = list(raw or [])
    if argv and argv[0] == "--":
        argv = argv[1:]
    if not argv:
        raise CliError("Give a command after --, for example: picopaas run myapp -- python manage.py migrate")
    return argv


def _run_logs(c, a: dict, run_id: int) -> None:
    body = _request(c, "GET", f"/apps/{a['id']}/runs/{run_id}/logs", params={"tail": 1000}).json()
    if body.get("truncated"):
        print("(output shortened: showing the last lines)", file=sys.stderr)
    for line in body.get("lines") or []:
        print(line)
    if body.get("note") and not body.get("lines"):
        print(f"note: {body['note']}", file=sys.stderr)


def cmd_run(c, args) -> Optional[int]:
    """Start a command once in the app's environment, wait for it and print its output. Exit 0 only if it succeeded."""
    a = _find_app(c, args.name)
    body: dict = {"command": _argv(args.cmd)}
    if args.timeout:
        body["timeout_seconds"] = args.timeout
    run = _request(c, "POST", f"/apps/{a['id']}/runs", json=body).json()
    print(f"Started run {run['id']} on {a['name']} (stops after {run['timeout_seconds']}s).", file=sys.stderr)
    deadline = time.monotonic() + run["timeout_seconds"] + _RUN_GRACE_S
    while run["status"] in ("pending", "running"):
        if time.monotonic() > deadline:
            raise CliError(f"The run is taking too long to report back. Check it with: picopaas logs {a['name']} or "
                           f"GET /apps/{a['id']}/runs/{run['id']}.")
        time.sleep(_POLL_S)
        run = _request(c, "GET", f"/apps/{a['id']}/runs/{run['id']}").json()
    _run_logs(c, a, run["id"])
    if run["status"] == "succeeded":
        return 0
    why = f" ({run['reason']})" if run.get("reason") else ""
    print(f"The run {_STATUS_WORDS.get(run['status'], run['status'])}{why}.", file=sys.stderr)
    code = run.get("exit_code")
    return code if isinstance(code, int) and 0 < code < 256 else 1


def _find_job(c, a: dict, name: str) -> dict:
    for j in _request(c, "GET", f"/apps/{a['id']}/jobs").json():
        if j["name"] == name:
            return j
    raise CliError(f"{a['name']} has no scheduled job named {name}. List them with: picopaas cron ls {a['name']}")


def cmd_cron_ls(c, args) -> None:
    a = _find_app(c, args.name)
    rows = _request(c, "GET", f"/apps/{a['id']}/jobs").json()
    if not rows:
        print("No scheduled jobs.")
        return
    for j in rows:
        last = j.get("last_run")
        seen = f"last: {last['status']}" if last else "not run yet"
        print(f"{j['name']:<20} {j['schedule']:<18} {j['state']:<9} {seen:<16} {' '.join(j['command'])}")


def cmd_cron_add(c, args) -> None:
    a = _find_app(c, args.name)
    j = _request(c, "POST", f"/apps/{a['id']}/jobs",
                 json={"name": args.job, "schedule": args.schedule, "command": _argv(args.cmd)}).json()
    print(f"Added job {j['name']} ({j['schedule']} UTC) to {a['name']}.")


def cmd_cron_rm(c, args) -> None:
    a = _find_app(c, args.name)
    j = _find_job(c, a, args.job)
    _request(c, "DELETE", f"/apps/{a['id']}/jobs/{j['id']}")
    print(f"Removed job {j['name']} from {a['name']}.")


def cmd_cron_logs(c, args) -> None:
    a = _find_app(c, args.name)
    j = _find_job(c, a, args.job)
    body = _request(c, "GET", f"/apps/{a['id']}/jobs/{j['id']}/logs", params={"tail": args.tail}).json()
    for line in body.get("lines") or []:
        print(line)
    if body.get("note") and not body.get("lines"):
        print(f"note: {body['note']}", file=sys.stderr)


def cmd_restart(c, args) -> None:
    a = _find_app(c, args.name)
    _request(c, "POST", f"/apps/{a['id']}/restart")
    print(f"Restarting {a['name']} (pulling the latest image for its tag first).")
    print(f"Check progress: picopaas status {a['name']}")


def cmd_check_image(c, args) -> None:
    a = _find_app(c, args.name)
    r = _request(c, "POST", f"/apps/{a['id']}/check-image").json()
    if r.get("image_update_error"):
        print(f"The new image was skipped, so the old one keeps running: {r['image_update_error']}")
    elif r.get("status") == "pending":
        print(f"{a['name']} is rolling out a new image. Check progress: picopaas status {a['name']}")
    else:
        print(f"{a['name']} is already on the latest image for its tag.")


def cmd_sleep(c, args) -> None:
    a = _find_app(c, args.name)
    _request(c, "POST", f"/apps/{a['id']}/sleep")
    print(f"{a['name']} is going to sleep (its database, storage and domains stay). Wake it with: picopaas wake {a['name']}")


def cmd_wake(c, args) -> None:
    a = _find_app(c, args.name)
    _request(c, "POST", f"/apps/{a['id']}/wake")
    print(f"Waking {a['name']}. Check progress: picopaas status {a['name']}")


def _yaml_str(v: str) -> str:
    return json.dumps(v, ensure_ascii=False)  # a JSON string is a valid YAML double-quoted scalar


def spec_from_app(a: dict) -> str:
    """Render an app (GET /apps) as a picopaas/v1 spec. Secret values are never exported, only their names."""
    env = [e for e in a.get("env") or [] if not e.get("is_secret")]
    secrets = [e["key"] for e in a.get("env") or [] if e.get("is_secret")]
    lines = ["apiVersion: picopaas/v1", f"name: {_yaml_str(a['name'])}", f"image: {_yaml_str(a['image'])}", f"port: {a['port']}"]
    if a.get("health_check_enabled"):
        lines.append(f"healthCheck: {{ enabled: true, path: {_yaml_str(a.get('health_check_path') or '/healthz')} }}")
    vol = a.get("volume")
    if a.get("want_db") or a.get("want_storage") or vol:
        parts = []
        if a.get("want_db"):
            parts.append("db: true")
            if a.get("db_engine") == "pg":
                parts.append("db_engine: pg")
        if a.get("want_storage"):
            parts.append("storage: true")
        if vol:
            parts.append(f"volume: {{ sizeGi: {vol['size_gi']}, mountPath: {_yaml_str(vol['mount_path'])} }}")
        lines.append(f"resources: {{ {', '.join(parts)} }}")
    if env:
        lines.append("env:")
        lines += [f"  {e['key']}: {_yaml_str(e['value'])}" for e in env]
    if secrets:
        lines.append("secrets:")
        lines += [f"  - {k}" for k in secrets]
    return "\n".join(lines) + "\n"


def cmd_export(c, args) -> None:
    text = spec_from_app(_find_app(c, args.name))
    if not args.output:
        print(text, end="")
        return
    try:
        with open(args.output, "w", encoding="utf-8") as f:
            f.write(text)
    except OSError as exc:
        raise CliError(f"Can't write {args.output}: {(exc.strerror or 'unknown error').lower()}.")
    print(f"Wrote {args.output}. Secret values are not exported; pass them with --secret when you apply.")


def cmd_delete(c, args) -> None:
    a = _find_app(c, args.name)
    if not args.yes:
        raise CliError(
            f"This permanently deletes {a['name']} and destroys its database and storage data. "
            f"Run again with --yes to confirm: picopaas delete {a['name']} --yes"
        )
    _request(c, "DELETE", f"/apps/{a['id']}")
    print(f"Deleted {a['name']}.")


def cmd_events(c, args) -> None:
    a = _find_app(c, args.name)
    events = _request(c, "GET", f"/apps/{a['id']}/events").json()
    if not events:
        print("No restart events.")
        return
    for e in events:
        print(f"{_ago_text(e['at']):<10} {e['kind']:<8} {e['message']}")


def cmd_versions(c, args) -> None:
    a = _find_app(c, args.name)
    versions = _request(c, "GET", f"/apps/{a['id']}/image-history").json()
    if not versions:
        print("No earlier versions yet. Versions are recorded once an image has run successfully.")
        return
    for v in versions:
        mark = "  (current)" if v.get("current") else ""
        print(f"{v['digest']}  {_ago_text(v['created_at'])}  {v['image_ref']}{mark}")
    print(f"Roll back with: picopaas rollback {a['name']} DIGEST")


def cmd_rollback(c, args) -> None:
    a = _find_app(c, args.name)
    _request(c, "POST", f"/apps/{a['id']}/rollback", json={"digest": args.digest})
    print(f"Rolling {a['name']} back to {args.digest}. Check progress: picopaas status {a['name']}")


def cmd_usage(c, args) -> None:
    a = _find_app(c, args.name)
    shown = False
    for label, path, want in (("database", "database", a.get("want_db")), ("storage", "storage", a.get("want_storage"))):
        if not want:
            continue
        shown = True
        u = _request(c, "GET", f"/apps/{a['id']}/{path}/usage").json()
        text = f"{_mb(u['size_bytes'])} / {_mb(u['limit_bytes'])} MB"
        if u.get("over_quota"):
            text += "  OVER CAP, read-only"
        print(f"{label + ':':<10} {text}")
        for p in u.get("top_prefixes") or []:
            print(f"  {p['prefix']}  {_mb(p['size_bytes'])} MB, {p['objects']} objects")
    if not shown:
        print(f"{a['name']} has no database or storage bucket.")


def cmd_domain(c, args) -> None:
    a = _find_app(c, args.name)
    base = f"/apps/{a['id']}/domain"
    if args.remove:
        _request(c, "DELETE", base)
        print(f"Removed the custom domain from {a['name']}.")
        return
    if args.host:
        r = _request(c, "PUT", base, json={"host": args.host}).json()
    elif args.verify:
        r = _request(c, "POST", base + "/verify").json()
    else:
        r = a
    d = r.get("custom_domain")
    if not d:
        print(f"{a['name']} has no custom domain. Add one with: picopaas domain {a['name']} --set HOST")
        return
    print(f"domain:   {d['host']} ({d['status']})")
    if d["status"] != "active":
        print(f"TXT:      {d['challenge_host']} = {d['challenge_token']}")
        print(f"CNAME:    {d['host']} -> {d['cname_target']}")
        print(f"Then run: picopaas domain {a['name']} --verify")
    if d.get("error"):
        print(f"problem:  {d['error']}")


def _find_any_app(c: httpx.Client, ref: str) -> dict:
    """Platform admins: an app by name or numeric id across all owners (GET /admin/apps)."""
    apps = _request(c, "GET", "/admin/apps").json()
    hits = [a for a in apps if a["name"] == ref or str(a["id"]) == ref]
    if not hits:
        raise CliError(f"No app named or numbered {ref}.")
    if len(hits) > 1:
        ids = ", ".join(f"{a['id']} ({a['owner_email']})" for a in hits)
        raise CliError(f"More than one app is named {ref}: {ids}. Pass the numeric id.")
    return hits[0]


def cmd_admin_backup_restore(c, args) -> None:
    target = _find_any_app(c, args.to)
    body = {"target_app_id": target["id"], "overwrite_source": bool(args.overwrite_source)}
    run = _request(c, "POST", f"/admin/backups/{args.run_id}/restore", json=body).json()
    print(f"Restore queued as run {run['id']} into {target['name']} (app {target['id']}); it starts within a minute and "
          f"replaces what is there. Watch it: GET /apps/{target['id']}/backups")


def _backups(c, a: dict) -> dict:
    return _request(c, "GET", f"/apps/{a['id']}/backups").json()


def _need_backups(b: dict) -> None:
    if not b.get("feature_enabled"):
        raise CliError("Backups aren't enabled on this platform.")


def cmd_backup_list(c, args) -> None:
    a = _find_app(c, args.name)
    b = _backups(c, a)
    _need_backups(b)
    sched = f"{b['schedule']}" if b.get("enabled") else "off (scheduled backups are opt-in: picopaas backup enable " + a["name"] + ")"
    print(f"{a['name']}: scheduled backups {sched}; state {b['state']}")
    if b.get("last_success_at"):
        print(f"last success: {_ago_text(b['last_success_at'])}")
    if b.get("enabled") and b.get("next_backup_at"):
        print(f"next backup: {b['next_backup_at']}")
    vb = b.get("volume_backups") or {}
    if vb.get("note"):
        print(f"volume: not backed up. {vb['note']}")
    sets = b.get("backups")
    if sets is None:  # an older server: only the flat list of runs
        _print_runs(a, b.get("runs") or [])
        return
    runs = b.get("runs") or []
    if not sets:
        print("No backups yet. Run one with: picopaas backup run " + a["name"])
        _print_restores(runs)
        return
    print(f"{'ID':>6}  {'HOW':<10} {'STATUS':<10} {'PARTS':<22} {'SIZE':>9}  WHEN")
    for st in sets:
        parts = ",".join(f"{p['kind']}{' (expired)' if p['status'] == 'succeeded' and p.get('snapshot_expired_at') else '' if p['status'] == 'succeeded' else ' (' + p['status'] + ')'}" for p in st["parts"])
        print(f"{st['id']:>6}  {st['trigger']:<10} {st['status']:<10} {parts:<22} {_mb(st.get('size_bytes') or 0):>6} MB  {_ago_text(st['created_at'])}")
        for p in st["parts"]:
            if p.get("error"):
                print(f"{'':>8}{p['kind']}: {p['error']}")
    print(f"Download one with: picopaas backup download {shlex.quote(a['name'])} [ID]")
    _print_restores(runs)
    parts = [(p["run_id"], p["kind"], st["id"]) for st in sets for p in st["parts"]
             if p["status"] == "succeeded" and not p.get("snapshot_expired_at") and p["kind"] in ("db", "bucket")]
    if parts:
        print("Restorable parts (run id, kind, backup): " + "; ".join(f"{r} {k} (backup {i})" for r, k, i in parts))
        print(f"Restore one with: picopaas backup restore {shlex.quote(a['name'])} RUN_ID")
    if any(p["status"] == "succeeded" and p.get("snapshot_expired_at") for st in sets for p in st["parts"]):
        print("(expired) = retention removed that backup's snapshot, so it can't be restored.")


def _print_restores(runs: list) -> None:
    """Restores are runs with trigger "restore"; they belong to no backup, so they get their own rows."""
    rs = [r for r in runs if r.get("trigger") == "restore"]
    if not rs:
        return
    print("Restores:")
    for r in rs:
        src = f" from run {r['source_run_id']}" if r.get("source_run_id") else ""
        print(f"{r['id']:>6}  restore {r['kind']:<7}{src}  {_word(r['status'])}  {_ago_text(r['created_at'])}"
              + (f"  ({r['error']})" if r.get("error") else ""))


def _print_runs(a: dict, runs: list) -> None:
    if not runs:
        print("No backups yet. Run one with: picopaas backup run " + a["name"])
        return
    print(f"{'RUN':>6}  {'KIND':<8} {'HOW':<10} {'STATUS':<10} {'SIZE':>9}  WHEN")
    for r in runs:
        size = f"{_mb(r['bytes_added'])} MB" if r.get("bytes_added") is not None else "-"
        status = "expired" if r["status"] == "succeeded" and r.get("snapshot_expired_at") else r["status"]
        line = f"{r['id']:>6}  {r['kind']:<8} {r['trigger']:<10} {status:<10} {size:>9}  {_ago_text(r['created_at'])}"
        print(line + (f"  ({r['error']})" if r.get("error") else ""))


def cmd_backup_restore(c, args) -> None:
    a = _find_app(c, args.name)
    print(f"Restoring backup run {args.run_id} into {a['name']}:\n"
          "  1. A safety backup of the current data is taken first.\n"
          "  2. Then the backup replaces the app's current database or blob storage.\n"
          "  3. If the safety backup fails, nothing changes.")
    confirm = args.confirm
    if confirm is None:
        if not sys.stdin.isatty():
            raise CliError(f"Not a terminal: pass --confirm {a['name']} to confirm the restore.")
        confirm = input(f"Type the app's name ({a['name']}) to confirm: ").strip()
    if confirm != a["name"]:
        raise CliError("The name doesn't match the app's name; nothing was restored.")
    r = _request(c, "POST", f"/apps/{a['id']}/backups/{args.run_id}/restore", json={"confirm": confirm}).json()
    print(f"Restore queued as run {r['id']} (safety backup: run {r.get('safety_run_id')}); it starts once the safety backup succeeds.\n"
          f"Follow it with: picopaas backup list {shlex.quote(a['name'])}")


def cmd_wiring(c, args) -> None:
    a = _find_app(c, args.name)
    w = _request(c, "GET", f"/apps/{a['id']}/wiring").json()
    if args.json:
        print(json.dumps(w, indent=2))
        return
    ap = w["app"]
    num = lambda n: "-" if n is None else f"{n}"  # noqa: E731
    print(f"{ap['name']}: {ap['health']}, {ap['replicas']} replica(s), cpu {num(ap.get('latest_cpu_m_per_pod', ap.get('latest_cpu_m')))}/{ap['cpu_m_limit']}m, "
          f"memory {num(ap.get('latest_memory_mb_per_pod', ap.get('latest_memory_mb')))}/{ap['memory_mb_limit']} MB per pod, {ap.get('restarts') or 0} restarts")
    nodes = {n["id"]: n for n in w.get("nodes") or []}
    order = ("routes", "service", "uses", "backed_up_to", "references")
    edges = sorted(w.get("edges") or [], key=lambda e: order.index(e["kind"]) if e["kind"] in order else len(order))
    for e in edges:
        kind, src, dst = e["kind"], nodes.get(e["from"]) or {}, nodes.get(e["to"]) or {}
        det = dst.get("detail") or {}
        if kind == "routes" and e["from"] == "service":
            kind = "service"  # the Service in front of the pods: port and endpoints, not a route of its own
            sd = src.get("detail") or {}
            ready = sd.get("ready")
            text = f"{sd.get('port')} -> {sd.get('target_port')}, " + (
                f"{ready} of {sd.get('desired')} endpoints ready (latest sample)" if ready is not None else f"{sd.get('desired')} desired, running count unknown")
        elif kind == "routes":
            text = f"{src.get('label', e['from'])}" + (f" ({src['status']})" if src.get("status") else "")
        elif kind == "uses":
            text = f"{dst.get('label', e['to'])} [{dst.get('kind', '')}] {dst.get('status', '')}"
            if det.get("cap_bytes"):
                text += f", {_mb(det.get('used_bytes') or 0)} / {_mb(det['cap_bytes'])} MB"
            elif det.get("size_gi"):
                text += f", {det['size_gi']} GiB at {det.get('mount_path')}"
        elif kind == "backed_up_to":  # resource -> backups: data flows into the backup repository
            last = (dst.get("detail") or {}).get("last_success_at")
            text = f"{src.get('label', e['from'])}: backups {dst.get('status', '?')}, " + (
                f"last success {_ago_text(last)}" if last else "no successful backup yet")
        else:
            text = f"{dst.get('label', e['to'])} ({det.get('url') or '-'}) via {e.get('label')}"
        print(f"  {kind.replace('_', ' ')}: {text}")


def cmd_backup_run(c, args) -> None:
    a = _find_app(c, args.name)
    runs = _request(c, "POST", f"/apps/{a['id']}/backups").json()
    kinds = ", ".join(r["kind"] for r in runs)
    set_id = next((r["set_id"] for r in runs if r.get("set_id")), None)
    print(f"Backup{f' {set_id}' if set_id else ''} queued for {a['name']} ({kinds}); it starts within a minute. Check it with: picopaas backup list {shlex.quote(a['name'])}")


def cmd_backup_enable(c, args) -> None:
    a = _find_app(c, args.name)
    on = args.backup_cmd == "enable"
    b = _request(c, "PATCH", f"/apps/{a['id']}/backups", json={"enabled": on}).json()
    if on:
        print(f"Scheduled backups are on for {a['name']} ({b['schedule']}). The first one starts within a minute or two.")
    else:
        print(f"Scheduled backups are off for {a['name']}. You can still run one with: picopaas backup run {shlex.quote(a['name'])}")


def _wait_export(c, a: dict, export_id: int) -> dict:
    deadline = time.monotonic() + _DOWNLOAD_WAIT_S
    shown = None
    while True:
        e = _request(c, "GET", f"/apps/{a['id']}/backups/exports/{export_id}").json()
        if e["status"] == "ready":
            return e
        if e["status"] in ("failed", "expired"):
            raise CliError(f"Preparing the download {e['status']}" + (f": {e['error']}" if e.get("error") else ".") + " Try again.")
        if e["status"] != shown:
            print(f"Preparing the download ({e['status']})...", file=sys.stderr)
            shown = e["status"]
        if time.monotonic() > deadline:
            raise CliError("The download is taking too long to prepare. Try again in a few minutes.")
        time.sleep(_POLL_S)


def _fetch(url: str, out: str) -> int:
    total = 0
    with httpx.Client(timeout=None, transport=_TRANSPORT) as raw:
        try:
            with raw.stream("GET", url) as resp:
                if resp.status_code >= 300:
                    raise CliError(f"The storage service refused the download ({resp.status_code}). Run the command again.")
                with open(out, "wb") as f:
                    for b in resp.iter_bytes():
                        f.write(b)
                        total += len(b)
        except httpx.HTTPError as exc:
            raise CliError(f"Download failed ({exc.__class__.__name__}). Try again.")
    return total


def cmd_backup_download(c, args) -> None:
    a = _find_app(c, args.name)
    b = _backups(c, a)
    _need_backups(b)
    if args.run is not None:
        if args.set_id is not None:
            raise CliError("Pass either a backup ID or --run, not both.")
        return _download_runs(c, a, b, args)
    sets = [st for st in b.get("backups") or [] if st["status"] in ("succeeded", "partial")]
    if args.set_id is not None:
        picks = [st for st in b.get("backups") or [] if st["id"] == args.set_id]
        if not picks or picks[0]["status"] not in ("succeeded", "partial"):
            raise CliError(f"Backup {args.set_id} is not a finished backup of {a['name']}. "
                           f"See: picopaas backup list {shlex.quote(a['name'])}")
        st = picks[0]
    elif sets:
        st = sets[0]  # newest first
    else:
        raise CliError(f"{a['name']} has no successful backup yet. Run one with: picopaas backup run {shlex.quote(a['name'])}")
    if st["status"] == "partial":
        bad = ", ".join(p["kind"] for p in st["parts"] if p["status"] != "succeeded")
        print(f"Note: backup {st['id']} is partial ({bad} failed); the package holds the parts that succeeded.", file=sys.stderr)
    e = _request(c, "POST", f"/apps/{a['id']}/backups/sets/{st['id']}/download").json()
    e = _wait_export(c, a, e["export_id"])
    out = args.output or os.path.basename(e.get("filename") or "") or f"backup-{st['id']}.tar.gz"
    total = _fetch(e["url"], out)
    print(f"Downloaded backup {st['id']} ({_mb(total)} MB) to {out}.")


def _download_runs(c, a: dict, b: dict, args) -> None:
    ok = [r for r in b.get("runs") or [] if r["status"] == "succeeded" and r["trigger"] != "restore" and r["kind"] in ("db", "bucket", "volume")]
    picks = [r for r in ok if r["id"] == args.run]
    if not picks:
        raise CliError(f"Run {args.run} is not a successful backup part of {a['name']}. "
                       f"See: picopaas backup list {shlex.quote(a['name'])}")
    for r in picks:
        e = _request(c, "POST", f"/apps/{a['id']}/backups/{r['id']}/download").json()
        e = _wait_export(c, a, e["export_id"])
        out = args.output or os.path.basename(e.get("filename") or "") or f"backup-{r['id']}"
        total = _fetch(e["url"], out)
        print(f"Downloaded {r['kind']} backup {r['id']} ({_mb(total)} MB) to {out}.")


# --- kaisen -----------------------------------------------------------------------------------------------------
_KAISEN_POLL_S = 5  # seconds between checks while `kaisen status --watch` waits
_KAISEN_TERMINAL = {"done", "stopped", "error", "idle"}  # build statuses that end a --watch (besides open questions)


def _kaisen_builds(c: httpx.Client) -> list:
    path = "/kaisen/builds"
    if _PROJECT:
        path += f"?project_id={_resolve_project(c, _PROJECT)['id']}"
    return _request(c, "GET", path).json()


def _find_build(c: httpx.Client, ref: str) -> dict:
    """The build's detail, by numeric id or by name/slug (listed with GET /kaisen/builds)."""
    if ref.isdigit():
        return _request(c, "GET", f"/kaisen/builds/{int(ref)}").json()
    hits = [b for b in _kaisen_builds(c) if ref in (b["name"], b["slug"])]
    if not hits:
        hits = [b for b in _kaisen_builds(c) if b["name"].lower() == ref.lower()]
    if len(hits) > 1:
        ids = ", ".join(f"{b['id']} ({b['name']})" for b in hits)
        raise CliError(f"More than one build matches {ref}: {ids}. Use the numeric id, or pick a project with --project <slug>.")
    if not hits:
        raise CliError(f"No build named {ref}. Run `picopaas kaisen ls` to see your builds.")
    return _request(c, "GET", f"/kaisen/builds/{hits[0]['id']}").json()


def _open_questions(b: dict) -> list:
    return sorted((i for i in b.get("inbox", []) if i.get("kind") == "question" and i.get("status") == "open"),
                  key=lambda i: i["id"])


def _active_run(b: dict) -> Optional[dict]:
    live = [r for r in b.get("runs", []) if r.get("status") in ("queued", "running", "waiting")]
    return max(live, key=lambda r: r["id"]) if live else None


def _print_build(b: dict) -> None:
    app = b.get("app")
    lines = [
        f"build:  {b['name']} (id {b['id']})",
        f"status: {_word(b['status'])}",
        f"app:    https://{app['hostname']} ({_word(app['status'])})" if app else "app:    not deployed",
        f"cost:   ${b.get('cost_usd', 0):.2f}",
    ]
    if b.get("last_error"):
        lines.append(f"error:  {b['last_error']}")
    qs = _open_questions(b)
    if qs:
        lines.append("open questions (answer with `picopaas kaisen answer <build> <text>`" +
                     (", --item ID to pick one):" if len(qs) > 1 else "):"))
        for q in qs:
            lines.append(f"  [{q['id']}] {q['text']}")
    print("\n".join(lines))


def cmd_kaisen_ls(c, args) -> None:
    builds = _kaisen_builds(c)
    if not builds:
        print("No builds yet. Create one with: picopaas kaisen new NAME --brief-file brief.md")
        return
    rows = [("ID", "NAME", "STATUS", "APP", "COST", "QUESTIONS")] + [
        (str(b["id"]), b["name"], _word(b["status"]), f"https://{b['app_hostname']}" if b.get("app_hostname") else "-",
         f"${b.get('cost_usd', 0):.2f}", str(b.get("open_questions", 0))) for b in builds]
    widths = [max(len(r[i]) for r in rows) for i in range(len(rows[0]))]
    for r in rows:
        print("  ".join(v.ljust(w) for v, w in zip(r, widths)).rstrip())


def cmd_kaisen_new(c, args) -> None:
    try:
        brief = sys.stdin.read() if args.brief_file == "-" else open(args.brief_file, encoding="utf-8").read()
    except OSError as exc:
        raise CliError(f"Can't read the brief file {args.brief_file}: {exc.strerror or exc}.")
    body: dict = {"name": args.name, "brief": brief, "start": not args.no_start}
    if _PROJECT:
        body["project_id"] = _resolve_project(c, _PROJECT)["id"]
    if args.plan_first is not None:
        body["plan_first"] = args.plan_first
    b = _request(c, "POST", "/kaisen/builds", json=body).json()
    print(f"Created build {b['name']} (id {b['id']}), status {_word(b['status'])}.")
    if b.get("start_error"):
        raise CliError(b["start_error"])
    if args.no_start:
        print(f"Not started. Start it with: picopaas kaisen resume {b['id']}")


def _signature(b: dict) -> tuple:
    run = _active_run(b) or {}
    app = b.get("app") or {}
    return (b["status"], run.get("step"), run.get("last_tool"), tuple(q["id"] for q in _open_questions(b)), app.get("status"))


def _watch_code(b: dict) -> Optional[int]:
    if _open_questions(b) or b["status"] == "waiting":
        return 2
    if b["status"] == "done":
        return 0
    if b["status"] in _KAISEN_TERMINAL:
        return 1
    return None


def cmd_kaisen_status(c, args) -> Optional[int]:
    b = _find_build(c, args.build)
    if not args.watch:
        _print_build(b)
        return None
    _print_build(b)
    last, changed = _signature(b), False
    try:
        while (code := _watch_code(b)) is None:
            time.sleep(_KAISEN_POLL_S)
            b = _request(c, "GET", f"/kaisen/builds/{b['id']}").json()
            sig = _signature(b)
            if sig != last:
                last, changed = sig, True
                run = _active_run(b) or {}
                extra = f" (step {run['step']}" + (f", {run['last_tool']}" if run.get("last_tool") else "") + ")" if run.get("step") else ""
                print(f"status: {_word(b['status'])}{extra}")
    except KeyboardInterrupt:
        print("Stopped watching. The build keeps going; check it with `picopaas kaisen status`.", file=sys.stderr)
        return 130
    if changed or b["status"] != "done":
        _print_build(b)
    return code


def cmd_kaisen_answer(c, args) -> None:
    b = _find_build(c, args.build)
    qs = _open_questions(b)
    if not qs:
        raise CliError(f"Build {b['name']} has no open question to answer.")
    if args.item is not None:
        q = next((q for q in qs if q["id"] == args.item), None)
        if q is None:
            raise CliError(f"Question {args.item} is not open on build {b['name']}. Open: {', '.join(str(q['id']) for q in qs)}.")
    elif len(qs) > 1:
        listing = "; ".join(f"[{q['id']}] {q['text'][:60]}" for q in qs)
        raise CliError(f"Build {b['name']} has {len(qs)} open questions ({listing}). Pick one with --item ID.")
    else:
        q = qs[0]
    _request(c, "POST", f"/kaisen/builds/{b['id']}/inbox/{q['id']}/answer", json={"text": args.text})
    print(f"Answered question {q['id']} on build {b['name']}.")


def cmd_kaisen_change(c, args) -> None:
    b = _find_build(c, args.build)
    r = _request(c, "POST", f"/kaisen/builds/{b['id']}/feedback", json={"text": args.text}).json()
    print(f"Change requested on build {r['name']}; status {_word(r['status'])}.")


def cmd_kaisen_deploy(c, args) -> None:
    b = _find_build(c, args.build)
    _request(c, "POST", f"/kaisen/builds/{b['id']}/deploy")
    print(f"Deploying build {b['name']}. Follow it with: picopaas kaisen status {b['id']}")


def cmd_kaisen_stop(c, args) -> None:
    b = _find_build(c, args.build)
    run = _active_run(b)
    if run is None:
        raise CliError(f"Build {b['name']} has no active run to stop (status {_word(b['status'])}).")
    if run["status"] != "waiting":
        raise CliError(f"Run {run['id']} is {run['status']}, and the API only stops a run that is waiting on a question "
                       "(there is no route to stop a queued or running one). Let it finish, or answer/stop it once it asks.")
    _request(c, "POST", f"/kaisen/builds/{b['id']}/runs/{run['id']}/stop")
    print(f"Stopped run {run['id']} on build {b['name']}. Continue later with: picopaas kaisen resume {b['id']}")


def cmd_kaisen_resume(c, args) -> None:
    b = _find_build(c, args.build)
    r = _request(c, "POST", f"/kaisen/builds/{b['id']}/run").json()
    print(f"Started a run on build {r['name']}; status {_word(r['status'])}.")


def _add_command(p: argparse.ArgumentParser) -> None:
    """The user's command: from the first word that isn't one of our options, or from `--`, everything is its own."""
    # REMAINDER would also take our options between the app's name and the command.
    p.add_argument("cmd", nargs=argparse.PARSER, help="-- followed by the command and its arguments").required = False


def build_parser() -> argparse.ArgumentParser:
    p = argparse.ArgumentParser(
        prog="picopaas",
        description="Deploy and manage PicoPaaS apps.",
        epilog=(
            "environment:\n"
            "  PICOPAAS_TOKEN  your pp_sk_ API key (create one at <PICOPAAS_URL>/keys)\n"
            f"  PICOPAAS_URL    PicoPaaS address (default {DEFAULT_URL})"
        ),
        formatter_class=argparse.RawDescriptionHelpFormatter,
    )
    p.add_argument("-v", "--verbose", action="store_true", help="show HTTP status codes in error messages")
    p.add_argument("--project", default=None, metavar="SLUG",
                   help="work inside this project (slug, name or id; default env PICOPAAS_PROJECT; apply defaults to your personal project)")
    sub = p.add_subparsers(dest="command", required=True)
    ap = sub.add_parser("apply", help="create or update an app from a YAML spec")
    ap.add_argument("-f", "--file", required=True, help="path to the YAML spec")
    ap.add_argument("--secret", action="append", default=[], metavar="NAME=value",
                    help="supply a secret declared in the spec (repeatable)")
    ap.set_defaults(fn=cmd_apply)
    sub.add_parser("apps", help="list your apps (all projects, or one with --project)").set_defaults(fn=cmd_apps)
    sub.add_parser("projects", help="list your projects with their slugs, roles and app usage").set_defaults(fn=cmd_projects)
    st = sub.add_parser("status", help="show an app's state, URL and, if it failed, why")
    st.add_argument("name", help="the app's name")
    st.set_defaults(fn=cmd_status)
    ro = sub.add_parser("rotate", help="rotate an app's database or storage credentials")
    ro.add_argument("name", help="the app's name")
    g = ro.add_mutually_exclusive_group(required=True)
    g.add_argument("--db", action="store_true", help="rotate the database password")
    g.add_argument("--storage", action="store_true", help="rotate the storage bucket keys")
    ro.set_defaults(fn=cmd_rotate)
    sd = sub.add_parser("storage-delete", help="delete objects from an app's storage bucket (frees an over-cap bucket)")
    sd.add_argument("name", help="the app's name")
    g2 = sd.add_mutually_exclusive_group(required=True)
    g2.add_argument("--prefix", help="delete only objects whose key starts with this")
    g2.add_argument("--all", action="store_true", help="delete every object in the bucket")
    sd.set_defaults(fn=cmd_storage_delete)
    sg = sub.add_parser("storage", help="upload to or download from an app's storage bucket")
    ssub = sg.add_subparsers(dest="storage_command", required=True)
    up = ssub.add_parser("upload", help="upload a local file (streamed; limited by the bucket's remaining quota)")
    up.add_argument("name", help="the app's name")
    up.add_argument("file", help="local file to upload")
    up.add_argument("--key", help="object key (default: the file's name)")
    up.set_defaults(fn=cmd_storage_upload)
    dl = ssub.add_parser("download", help="download one object")
    dl.add_argument("name", help="the app's name")
    dl.add_argument("key", help="object key")
    dl.add_argument("-o", "--output", help="local file (default: the key's last segment)")
    dl.set_defaults(fn=cmd_storage_download)
    rn = sub.add_parser("run", help="run a command once in an app's environment and print its output (picopaas run APP -- CMD...)")
    rn.add_argument("name", help="the app's name")
    rn.add_argument("--timeout", type=int, default=None, metavar="SECONDS", help="stop the command after this long (default and maximum set by the platform)")
    _add_command(rn)
    rn.set_defaults(fn=cmd_run)
    cr = sub.add_parser("cron", help="scheduled jobs of an app (schedules are UTC)")
    csub = cr.add_subparsers(dest="cron_command", required=True)
    cl = csub.add_parser("ls", help="list an app's scheduled jobs")
    cl.add_argument("name", help="the app's name")
    cl.set_defaults(fn=cmd_cron_ls)
    ca = csub.add_parser("add", help='add a job: picopaas cron add APP JOB "*/15 * * * *" -- CMD...')
    ca.add_argument("name", help="the app's name")
    ca.add_argument("job", help="job name (lowercase letters, digits, hyphens)")
    ca.add_argument("schedule", help='five-field cron schedule in quotes, for example "0 3 * * *"')
    ca.add_argument("--project", default=argparse.SUPPRESS, metavar="SLUG", help="work inside this project (slug, name or id)")
    _add_command(ca)
    ca.set_defaults(fn=cmd_cron_add)
    cd = csub.add_parser("rm", help="remove a scheduled job")
    cd.add_argument("name", help="the app's name")
    cd.add_argument("job", help="job name")
    cd.set_defaults(fn=cmd_cron_rm)
    cg = csub.add_parser("logs", help="print the output of a job's latest run")
    cg.add_argument("name", help="the app's name")
    cg.add_argument("job", help="job name")
    cg.add_argument("--tail", type=int, default=200, help="lines (1 to 1000, default 200)")
    cg.set_defaults(fn=cmd_cron_logs)
    lg = sub.add_parser("logs", help="print an app's recent logs")
    lg.add_argument("name", help="the app's name")
    lg.add_argument("--tail", type=int, default=200, help="lines per pod (1 to 1000, default 200)")
    lg.add_argument("--pod", help="only this pod (see the note printed when an app has several)")
    lg.set_defaults(fn=cmd_logs)
    for cmd, fn, h in (
        ("restart", cmd_restart, "restart an app, pulling the latest image for its tag"),
        ("check-image", cmd_check_image, "re-check the image tag now and roll out a new image if there is one"),
        ("sleep", cmd_sleep, "scale an app to zero pods; its database, storage and domains stay"),
        ("wake", cmd_wake, "wake a sleeping app"),
        ("events", cmd_events, "show recent restart events (out of memory, crash, disk)"),
        ("versions", cmd_versions, "list the app's recent image versions"),
        ("usage", cmd_usage, "show database and storage usage"),
    ):
        sp = sub.add_parser(cmd, help=h)
        sp.add_argument("name", help="the app's name")
        sp.set_defaults(fn=fn)
    ex = sub.add_parser("export", help="print an app as a YAML spec (secret values are not exported)")
    ex.add_argument("name", help="the app's name")
    ex.add_argument("-o", "--output", help="write to this file instead of stdout")
    ex.set_defaults(fn=cmd_export)
    de = sub.add_parser("delete", help="permanently delete an app and its data")
    de.add_argument("name", help="the app's name")
    de.add_argument("--yes", action="store_true", help="confirm the deletion")
    de.set_defaults(fn=cmd_delete)
    rb = sub.add_parser("rollback", help="redeploy an earlier image version (see `versions`)")
    rb.add_argument("name", help="the app's name")
    rb.add_argument("digest", help="the version's digest, from `picopaas versions`")
    rb.set_defaults(fn=cmd_rollback)
    dm = sub.add_parser("domain", help="show, set, verify or remove an app's custom domain")
    dm.add_argument("name", help="the app's name")
    g3 = dm.add_mutually_exclusive_group()
    g3.add_argument("--set", dest="host", metavar="HOST", help="attach this domain and print the DNS records to add")
    g3.add_argument("--verify", action="store_true", help="check the DNS records and activate the domain")
    g3.add_argument("--remove", action="store_true", help="detach the custom domain")
    dm.set_defaults(fn=cmd_domain)
    bk = sub.add_parser("backup", help="list, run, enable, download or restore an app's backups")
    bsub = bk.add_subparsers(dest="backup_cmd", required=True)
    bl = bsub.add_parser("list", help="show backup settings and recent backups")
    bl.add_argument("name", help="the app's name")
    bl.set_defaults(fn=cmd_backup_list)
    br = bsub.add_parser("run", help="start a backup now (one per app per hour)")
    br.add_argument("name", help="the app's name")
    br.set_defaults(fn=cmd_backup_run)
    for word, h in (("enable", "turn on scheduled (daily) backups"), ("disable", "turn off scheduled backups (manual backups still work)")):
        be = bsub.add_parser(word, help=h)
        be.add_argument("name", help="the app's name")
        be.set_defaults(fn=cmd_backup_enable)
    bre = bsub.add_parser("restore", help="restore a database or blob storage backup run into the app (replaces its data)")
    bre.add_argument("name", help="the app's name")
    bre.add_argument("run_id", type=int, help="a succeeded db or bucket run id (see `backup list`)")
    bre.add_argument("--confirm", metavar="APP_NAME", help="the app's name, instead of typing it (for scripts)")
    bre.set_defaults(fn=cmd_backup_restore)
    bd = bsub.add_parser("download", help="download a backup as one .tar.gz package (default: the newest finished backup)")
    bd.add_argument("name", help="the app's name")
    bd.add_argument("set_id", nargs="?", type=int, help="a backup ID from `backup list` (default: the newest finished one)")
    bd.add_argument("--run", type=int, metavar="RUN_ID", help="download one part (a single run) instead of the whole package")
    bd.add_argument("-o", "--output", help="local file (default: the name the platform suggests)")
    bd.set_defaults(fn=cmd_backup_download)
    wi = sub.add_parser("wiring", help="show what an app is wired to: domains, database, storage, volume, backups, other apps")
    wi.add_argument("name", help="the app's name")
    wi.add_argument("--json", action="store_true", help="print the raw API response")
    wi.set_defaults(fn=cmd_wiring)
    ka = sub.add_parser("kaisen", help="drive Kaisen builds (Preview): list, create, watch, answer, change, deploy, stop, resume")
    ksub = ka.add_subparsers(dest="kaisen_command", required=True)
    kp = argparse.ArgumentParser(add_help=False)
    kp.add_argument("--project", default=argparse.SUPPRESS, metavar="SLUG", help="work inside this project (slug, name or id)")
    ksub.add_parser("ls", parents=[kp], help="list your builds").set_defaults(fn=cmd_kaisen_ls)
    kn = ksub.add_parser("new", parents=[kp], help="create a build from a brief and start it")
    kn.add_argument("name", help="the build's name")
    kn.add_argument("--brief-file", required=True, metavar="PATH", help="file holding the brief, or - for stdin")
    kn.add_argument("--plan-first", action=argparse.BooleanOptionalAction, default=None,
                    help="ask Kaisen to confirm its plan before building (default: the project setting)")
    kn.add_argument("--no-start", action="store_true", help="create the build without starting it (start later with `kaisen resume`)")
    kn.set_defaults(fn=cmd_kaisen_new)
    ks = ksub.add_parser("status", parents=[kp], formatter_class=argparse.RawDescriptionHelpFormatter,
                         help="show a build's status, app, cost, last error and open questions",
                         description="Show a build's status, app URL and state, cost, last error and open questions.",
                         epilog=("with --watch, poll until the build finishes or needs you. Exit codes:\n"
                                 "  0  done (build finished; the app is deployed if it was set to deploy)\n"
                                 "  1  failed, stopped, or never started (idle)\n"
                                 "  2  waiting on an open question (see `kaisen answer`)\n"
                                 "  130  interrupted with Ctrl-C (the build keeps running)\n"
                                 "Without --watch the exit code is 0 whatever the status."))
    ks.add_argument("build", help="build id, name or slug")
    ks.add_argument("--watch", action="store_true", help="poll every few seconds, print changes, exit 0/1/2 as below")
    ks.set_defaults(fn=cmd_kaisen_status)
    for word, fn, h in (("answer", cmd_kaisen_answer, "answer the build's open question"),
                        ("change", cmd_kaisen_change, "ask for a change to a finished build")):
        kx = ksub.add_parser(word, parents=[kp], help=h)
        kx.add_argument("build", help="build id, name or slug")
        kx.add_argument("text", help="your answer" if word == "answer" else "what to change")
        if word == "answer":
            kx.add_argument("--item", type=int, metavar="ID", help="the question's inbox id (needed when several are open)")
        kx.set_defaults(fn=fn)
    for word, fn, h in (("deploy", cmd_kaisen_deploy, "deploy the build's files to its app"),
                        ("stop", cmd_kaisen_stop, "stop a run that is waiting on a question"),
                        ("resume", cmd_kaisen_resume, "start, or resume a stopped or failed build")):
        kx = ksub.add_parser(word, parents=[kp], help=h)
        kx.add_argument("build", help="build id, name or slug")
        kx.set_defaults(fn=fn)
    ad = sub.add_parser("admin", help="platform administrator commands")
    asub = ad.add_subparsers(dest="admin_command", required=True)
    ab = asub.add_parser("backup", help="backup helpers").add_subparsers(dest="backup_command", required=True)
    rs = ab.add_parser("restore", help="restore a database or blob storage backup into an app (replaces its data)")
    rs.add_argument("run_id", type=int, help="the backup run's id (GET /apps/ID/backups lists them)")
    rs.add_argument("--to", required=True, metavar="APP", help="target app (name or id); never the source unless --overwrite-source")
    rs.add_argument("--overwrite-source", action="store_true", help="allow restoring over the source app (it must be suspended)")
    rs.set_defaults(fn=cmd_admin_backup_restore)
    for name, sp in sub.choices.items():  # also accept `picopaas apps --project x`
        sp.add_argument("--project", default=argparse.SUPPRESS, metavar="SLUG", help="work inside this project (slug, name or id)")
    return p


def main(argv: Optional[List[str]] = None, transport: Optional[httpx.BaseTransport] = None) -> int:
    global _VERBOSE, _TRANSPORT, _PROJECT
    _TRANSPORT = transport
    args = build_parser().parse_args(argv)
    _VERBOSE = args.verbose
    _PROJECT = args.project or os.environ.get("PICOPAAS_PROJECT") or None
    try:
        with _client(transport) as c:
            code = args.fn(c, args)
    except CliError as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 1
    return code or 0


if __name__ == "__main__":
    sys.exit(main())
