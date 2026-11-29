"""CLI: owner restore (`backup restore`) and `wiring`, against an httpx MockTransport."""
import io
import json

import httpx

from cli import picopaas
from tests.test_cli_commands import APP, run


class _Tty(io.StringIO):
    def __init__(self, text: str, tty: bool):
        super().__init__(text)
        self._tty = tty

    def isatty(self):
        return self._tty


def _stdin(monkeypatch, text="", tty=True):
    monkeypatch.setattr("sys.stdin", _Tty(text, tty))


OK = httpx.Response(202, json={"id": 77, "kind": "db", "trigger": "restore", "status": "queued", "safety_run_id": 76})
RESTORE = ("POST", "/apps/5/backups/31/restore")


def test_restore_with_confirm(monkeypatch, capsys):
    _stdin(monkeypatch, tty=False)
    code, out, _, seen = run(["backup", "restore", "demo", "31", "--confirm", "demo"], {RESTORE: OK}, monkeypatch, capsys)
    assert code == 0
    assert json.loads(seen[-1].content) == {"confirm": "demo"}
    assert "safety backup of the current data is taken first" in out and "nothing changes" in out
    assert "run 77" in out and "run 76" in out and "picopaas backup list demo" in out


def test_restore_interactive_confirm(monkeypatch, capsys):
    _stdin(monkeypatch, "demo\n", tty=True)
    code, out, _, seen = run(["backup", "restore", "demo", "31"], {RESTORE: OK}, monkeypatch, capsys)
    assert code == 0 and seen[-1].method == "POST" and "Restore queued as run 77" in out


def test_restore_interactive_mismatch_sends_nothing(monkeypatch, capsys):
    _stdin(monkeypatch, "other\n", tty=True)
    code, _, err, seen = run(["backup", "restore", "demo", "31"], {RESTORE: OK}, monkeypatch, capsys)
    assert code == 1 and "nothing was restored" in err
    assert all(r.method == "GET" for r in seen)


def test_restore_wrong_confirm_flag_sends_nothing(monkeypatch, capsys):
    _stdin(monkeypatch, tty=False)
    code, _, err, seen = run(["backup", "restore", "demo", "31", "--confirm", "nope"], {RESTORE: OK}, monkeypatch, capsys)
    assert code == 1 and "nothing was restored" in err and all(r.method == "GET" for r in seen)


def test_restore_non_tty_requires_confirm(monkeypatch, capsys):
    _stdin(monkeypatch, "demo\n", tty=False)
    code, _, err, seen = run(["backup", "restore", "demo", "31"], {RESTORE: OK}, monkeypatch, capsys)
    assert code == 1 and "--confirm demo" in err and all(r.method == "GET" for r in seen)


def test_restore_error_passthrough(monkeypatch, capsys):
    _stdin(monkeypatch, tty=False)
    for status, text in ((409, "A backup or restore is already queued or running for this app."),
                         (429, "You can restore 3 times per day for this app. Try again in 42 minutes."),
                         (410, "That backup was purged.")):
        r = {RESTORE: httpx.Response(status, json={"detail": text})}
        code, _, err, _ = run(["backup", "restore", "demo", "31", "--confirm", "demo"], r, monkeypatch, capsys)
        assert code == 1 and text in err


def test_restore_unknown_app(monkeypatch, capsys):
    _stdin(monkeypatch, tty=False)
    code, _, err, _ = run(["backup", "restore", "ghost", "31", "--confirm", "ghost"], {}, monkeypatch, capsys)
    assert code == 1 and "No app named ghost" in err


def test_backup_list_shows_restore_runs_and_restorable_parts(monkeypatch, capsys):
    b = {"feature_enabled": True, "enabled": True, "schedule": "daily", "state": "ok", "last_success_at": None,
         "next_backup_at": None,
         "backups": [{"id": 12, "trigger": "manual", "status": "succeeded", "created_at": "2026-11-28T01:00:00",
                      "size_bytes": 2048, "parts": [{"run_id": 31, "kind": "db", "status": "succeeded"}]}],
         "runs": [{"id": 77, "kind": "db", "trigger": "restore", "status": "running", "source_run_id": 31,
                   "created_at": "2026-11-29T01:00:00"},
                  {"id": 31, "kind": "db", "trigger": "manual", "status": "succeeded", "created_at": "2026-11-28T01:00:00"}]}
    code, out, _, _ = run(["backup", "list", "demo"], {("GET", "/apps/5/backups"): httpx.Response(200, json=b)}, monkeypatch, capsys)
    assert code == 0
    assert "Restores:" in out and "restore db" in out and "from run 31" in out
    assert "31 db (backup 12)" in out and "picopaas backup restore demo RUN_ID" in out


def test_backup_list_marks_expired_parts_and_offers_no_restore_for_them(monkeypatch, capsys):
    b = {"feature_enabled": True, "enabled": True, "schedule": "daily", "state": "ok", "last_success_at": None,
         "next_backup_at": None,
         "backups": [{"id": 12, "trigger": "manual", "status": "succeeded", "created_at": "2026-11-28T01:00:00", "size_bytes": 1,
                      "parts": [{"run_id": 31, "kind": "db", "status": "succeeded", "snapshot_expired_at": "2026-11-29T01:00:00"}]},
                     {"id": 13, "trigger": "manual", "status": "succeeded", "created_at": "2026-11-29T01:00:00", "size_bytes": 1,
                      "parts": [{"run_id": 41, "kind": "db", "status": "succeeded", "snapshot_expired_at": None}]}],
         "runs": []}
    code, out, _, _ = run(["backup", "list", "demo"], {("GET", "/apps/5/backups"): httpx.Response(200, json=b)}, monkeypatch, capsys)
    assert code == 0
    assert "db (expired)" in out and "retention removed" in out
    assert "41 db (backup 13)" in out and "31 db (backup 12)" not in out


def test_backup_restore_of_an_expired_run_prints_the_409_detail(monkeypatch, capsys):
    detail = "This backup's snapshot has been removed by retention; pick a newer one."
    code, out, err, _ = run(["backup", "restore", "demo", "31", "--confirm", "demo"],
                            {("POST", "/apps/5/backups/31/restore"): httpx.Response(409, json={"detail": detail})}, monkeypatch, capsys)
    assert code == 1 and "removed by retention" in err


WIRING = {
    "app": {"id": 5, "name": "demo", "health": "healthy", "replicas": 2, "cpu_m_limit": 500, "memory_mb_limit": 384,
            "latest_cpu_m": 120, "latest_memory_mb": 200, "restarts": 3},
    "nodes": [
        {"id": "db", "kind": "db", "label": "Database (postgres)", "status": "ok",
         "detail": {"used_bytes": 10 * 1024 * 1024, "cap_bytes": 50 * 1024 * 1024}},
        {"id": "volume", "kind": "volume", "label": "Volume", "status": "Bound",
         "detail": {"size_gi": 1, "mount_path": "/data"}},
        {"id": "backups", "kind": "backups", "label": "Backups", "status": "stale", "detail": {"last_success_at": None}},
        {"id": "domain:a.x.y", "kind": "domain", "label": "a.x.y", "status": "serving", "detail": {}},
        {"id": "service", "kind": "service", "label": "Service", "status": "scaling",
         "detail": {"port": 8080, "target_port": 8080, "desired": 2, "ready": 1}},
        {"id": "app:9", "kind": "app", "label": "api", "status": "healthy", "detail": {"url": "https://api.x.y"}}],
    "edges": [
        {"from": "app:5", "to": "app:9", "kind": "references", "label": "API_URL"},
        {"from": "db", "to": "backups", "kind": "backed_up_to", "label": "daily"},
        {"from": "app:5", "to": "db", "kind": "uses", "label": "postgres"},
        {"from": "app:5", "to": "volume", "kind": "uses", "label": "1 GiB"},
        {"from": "domain:a.x.y", "to": "service", "kind": "routes", "label": ""},
        {"from": "service", "to": "app:5", "kind": "routes", "label": ""}]}
MINIMAL = {"app": {**WIRING["app"], "replicas": 1, "latest_cpu_m": None, "latest_memory_mb": None, "restarts": 0},
           "nodes": [{"id": "domain:a.x.y", "kind": "domain", "label": "a.x.y", "status": "serving", "detail": {}}],
           "edges": [{"from": "domain:a.x.y", "to": "app:5", "kind": "routes", "label": ""}]}
PATH = ("GET", "/apps/5/wiring")


def test_wiring_text_full(monkeypatch, capsys):
    code, out, _, _ = run(["wiring", "demo"], {PATH: httpx.Response(200, json=WIRING)}, monkeypatch, capsys)
    lines = out.splitlines()
    assert code == 0
    assert lines[0] == "demo: healthy, 2 replica(s), cpu 120/500m, memory 200/384 MB per pod, 3 restarts"
    assert lines[1] == "  routes: a.x.y (serving)"
    assert lines[2] == "  service: 8080 -> 8080, 1 of 2 endpoints ready (latest sample)"  # grouped: routes, uses, backed up to, references
    assert "  uses: Database (postgres) [db] ok, 10.0 / 50.0 MB" in lines
    assert "  uses: Volume [volume] Bound, 1 GiB at /data" in lines
    assert "  backed up to: Database (postgres): backups stale, no successful backup yet" in lines
    assert lines[-1] == "  references: api (https://api.x.y) via API_URL"


def test_wiring_minimal(monkeypatch, capsys):
    code, out, _, _ = run(["wiring", "demo"], {PATH: httpx.Response(200, json=MINIMAL)}, monkeypatch, capsys)
    assert code == 0 and out.splitlines() == [
        "demo: healthy, 1 replica(s), cpu -/500m, memory -/384 MB per pod, 0 restarts", "  routes: a.x.y (serving)"]


def test_wiring_json(monkeypatch, capsys):
    code, out, _, _ = run(["wiring", "demo", "--json"], {PATH: httpx.Response(200, json=WIRING)}, monkeypatch, capsys)
    assert code == 0 and json.loads(out) == WIRING


def test_wiring_errors(monkeypatch, capsys):
    code, _, err, _ = run(["wiring", "ghost"], {}, monkeypatch, capsys)
    assert code == 1 and "No app named ghost" in err
    code, _, err, _ = run(["wiring", "demo"], {PATH: httpx.Response(404, json={"detail": "App not found."})}, monkeypatch, capsys)
    assert code == 1 and "App not found." in err


def test_app_fixture_is_demo():
    assert APP["name"] == "demo" and picopaas.build_parser()
