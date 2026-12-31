"""Measure the Python and the Go server side by side: same MySQL, same rows, production's limits (1 CPU, 384 MB).

    docker build -t picopaas-bench:py . && docker build --target api -t picopaas-bench:go server \
      && docker build --target load -t picopaas-bench:load server
    .venv/bin/python server/parity/bench.py [seconds per case, default 3]

CPU and memory come from the container's cgroup. "anon" is the process's own memory, without file cache. The servers
run one at a time. Only ported routes are measured, and the Python process carries the whole platform while the Go one
carries a slice, so its idle memory is a floor, not a forecast.
"""
import http.client
import json
import os
import socket
import subprocess
import sys
import time

SECS = float(sys.argv[1]) if len(sys.argv) > 1 else 3
NET = f"picopaas-bench-{os.getpid()}"
PW = "not-the-password"


def docker(*a, check=True):
    r = subprocess.run(["docker", *a], capture_output=True, text=True)
    if check and r.returncode:
        sys.exit(f"docker {a[0]}: {r.stderr[-800:]}")
    return r.stdout.strip()


class Docker(http.client.HTTPConnection):
    def connect(self):
        path = docker("context", "inspect", "--format", "{{.Endpoints.docker.Host}}").removeprefix("unix://")
        self.sock = socket.socket(socket.AF_UNIX)
        self.sock.connect(path)


def stats(name):
    c = Docker("localhost")
    c.request("GET", f"/containers/{name}/stats?stream=false&one-shot=true")
    s = json.loads(c.getresponse().read())
    c.close()
    return s["cpu_stats"]["cpu_usage"]["total_usage"] / 1e6, s["memory_stats"]["stats"]["anon"] / 2**20


def call(port, method, path, body=None, headers=None):
    c = http.client.HTTPConnection("127.0.0.1", port, timeout=5)
    c.request(method, path, json.dumps(body) if body else None, {"Content-Type": "application/json", **(headers or {})})
    r = c.getresponse()
    r.read()
    c.close()
    return r


def serve(kind, db):
    """Start a server and return its name, port and seconds until it answered."""
    name = f"{NET}-{kind}"
    cmd = ["run", "-d", "--name", name, "--network", NET, "--cpus", "1", "--memory", "384m", "-p", "127.0.0.1::8000",
           "-e", "ENVIRONMENT=dev", "-e", f"DATABASE_URL=mysql+pymysql://root@{NET}-db/{db}", "-e", "RATE_LIMIT_ENABLED=1"]
    if kind == "py":  # without the migration step, which only happens on deploys
        cmd += ["--entrypoint", "uvicorn", "picopaas-bench:py", "app.main:app", "--host", "0.0.0.0", "--port", "8000"]
    else:
        cmd += ["picopaas-bench:go"]
    t = time.time()
    docker(*cmd)
    port = int(docker("port", name, "8000").splitlines()[0].rsplit(":", 1)[1])
    while time.time() - t < 60:
        try:
            if call(port, "GET", "/healthz").status == 200:
                return name, port, time.time() - t
        except OSError:
            time.sleep(0.01)
        except http.client.HTTPException:
            time.sleep(0.01)
    sys.exit(f"{kind} did not start: {docker('logs', '--tail', '20', name, check=False)}")


def load(name, path, n, *extra):
    cpu, _ = stats(name)
    out = json.loads(docker("run", "--rm", "--network", NET, "picopaas-bench:load", "-url", f"http://{name}:8000{path}", "-n", str(n), "-d", f"{SECS}s", *extra))
    after, mem = stats(name)
    out["cpu_ms"], out["mem"] = (after - cpu) / out["requests"], mem
    return out


def main():
    docker("network", "create", NET)
    try:
        docker("run", "-d", "--name", f"{NET}-db", "--network", NET, "-e", "MYSQL_ALLOW_EMPTY_PASSWORD=1", "mysql:8.4")
        for _ in range(120):
            if subprocess.run(["docker", "exec", f"{NET}-db", "mysql", "-h127.0.0.1", "-uroot", "-e", "create database if not exists bench"], capture_output=True).returncode == 0:
                break
            time.sleep(0.5)
        docker("run", "--rm", "--network", NET, "-e", "ENVIRONMENT=dev", "-e", f"DATABASE_URL=mysql+pymysql://root@{NET}-db/bench",
               "--entrypoint", "alembic", "picopaas-bench:py", "upgrade", "head")
        cookie = None
        result = {}
        for kind in ("py", "go"):
            name, port, started = serve(kind, "bench")
            time.sleep(1)
            idle = stats(name)[1]
            if cookie is None:
                r = call(port, "POST", "/auth/register", {"email": "admin@example.com", "password": PW, "accept_terms": True})
                cookie = r.getheader("set-cookie").split(";")[0]
                apps = ", ".join(f"(1, 1, 'app {i}', 'bench-{i}', 'reg.example.com/app:1', 8080, true, true, 'running', '2026-01-01 00:00:00')" for i in range(25))
                docker("exec", f"{NET}-db", "mysql", "-h127.0.0.1", "-uroot", "bench", "-e",
                       "INSERT INTO apps (owner_id, project_id, name, hostname, image, port, want_db, want_storage, status, created_at) VALUES " + apps)
            auth = ["-H", f"Cookie: {cookie}"]
            me = call(port, "GET", "/auth/me", headers={"Cookie": cookie})
            assert me.status == 200, me.status
            rows = {}
            for case, path, n, extra in [
                ("healthz", "/healthz", 1, []), ("healthz", "/healthz", 32, []),
                ("auth/me", "/auth/me", 1, auth), ("auth/me", "/auth/me", 32, auth),
                ("auth/me 304", "/auth/me", 32, [*auth, "-H", f"If-None-Match: {me.getheader('etag')}"]),
                ("api/keys", "/api/keys", 32, auth), ("projects", "/projects", 32, auth), ("25 apps", "/apps", 1, auth), ("25 apps", "/apps", 32, auth),
                ("login", "/auth/login", 4, ["-post", json.dumps({"email": "admin@example.com", "password": PW})]),
            ]:
                rows[f"{case} x{n}"] = load(name, path, n, *extra)
            result[kind] = {"start": started, "idle": idle, "peak": max(r["mem"] for r in rows.values()), "rows": rows}
            docker("rm", "-f", name)
    finally:
        for k in ("py", "go", "db"):
            docker("rm", "-f", f"{NET}-{k}", check=False)
        docker("network", "rm", NET, check=False)

    p, g = result["py"], result["go"]
    print(f"start to first answer   python {p['start']:.2f} s   go {g['start']:.2f} s")
    print(f"idle memory (anon)      python {p['idle']:.0f} MB   go {g['idle']:.0f} MB")
    print(f"highest after a case    python {p['peak']:.0f} MB   go {g['peak']:.0f} MB")
    print(f"{'case x connections':20}{'':8}{'req/s':>9}{'p50 ms':>9}{'p95 ms':>9}{'p99 ms':>9}{'CPU ms/req':>12}  statuses")
    for case in p["rows"]:
        for kind, r in (("python", p["rows"][case]), ("go", g["rows"][case])):
            print(f"{case:20}{kind:8}{r['rps']:9.0f}{r['p50_ms']:9.2f}{r['p95_ms']:9.2f}{r['p99_ms']:9.2f}{r['cpu_ms']:12.3f}  {r['codes']}")


if __name__ == "__main__":
    main()
