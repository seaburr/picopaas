#!/bin/bash
# Compare the Go server with the Python one on fresh databases. Run from anywhere:
#   server/parity/run.sh          SQLite
#   server/parity/run.sh mysql    MySQL 8.4 in Docker (what production runs); the container is removed afterwards
#   server/parity/run.sh postgres PostgreSQL 17, likewise. Python's tables come from the models: alembic's chain is MySQL's
set -euo pipefail
cd "$(dirname "$0")/../.."
export ENVIRONMENT=dev PYTHONDONTWRITEBYTECODE=1 VOLUMES_ENABLED=1 KAISEN_RUNTIME_IMAGE=reg.example.com/kaisen-runtime:1 FAKE_REGISTRY=$PWD/server/parity/registry.json FAKE_SERVICES=$PWD/server/parity/services.json
unset FERNET_KEY SECRET_KEY RECONCILER_ENABLED
ROOT_MANAGEMENT_KEY=$(openssl rand -hex 24); export ROOT_MANAGEMENT_KEY
work=$(mktemp -d) mode=${1:-}
box=picopaas-parity-$$
pids=()
cleanup() {
  for p in ${pids[@]+"${pids[@]}"}; do kill "$p" 2>/dev/null || true; done
  if [ -n "$mode" ]; then docker rm -fv "$box" >/dev/null 2>&1 || true; fi
  rm -rf "$work"
}
trap cleanup EXIT

port() { .venv/bin/python -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1])'; }
if [ "${1:-}" = mysql ]; then
  db=$(port)
  docker run -d --name "$box" -e MYSQL_ALLOW_EMPTY_PASSWORD=1 -p "127.0.0.1:$db:3306" mysql:8.4 >/dev/null
  for _ in $(seq 90); do docker exec "$box" mysql -h127.0.0.1 -uroot -e 'select 1' >/dev/null 2>&1 && break; sleep 1; done
  docker exec "$box" mysql -h127.0.0.1 -uroot -e 'create database py; create database go; create database py2; create database go2; create database py3; create database go3; create database py4; create database go4; create database py5; create database go5'
  base="mysql+pymysql://root@127.0.0.1:$db/" end=
elif [ "${1:-}" = postgres ]; then
  db=$(port)
  docker run -d --name "$box" -e POSTGRES_HOST_AUTH_METHOD=trust -p "127.0.0.1:$db:5432" postgres:17 >/dev/null
  for _ in $(seq 90); do docker exec "$box" pg_isready -h127.0.0.1 -q && break; sleep 1; done
  for d in py go py2 go2 py3 go3 py4 go4 py5 go5; do docker exec "$box" createdb -U postgres "$d"; done
  base="postgresql+psycopg://postgres@127.0.0.1:$db/" end=
else
  base="sqlite:///$work/" end=.db
fi
py_url=${base}py$end go_url=${base}go$end
(cd server && go build -tags parity -o "$work/api" ./cmd/api && go build -o "$work/cluster" ./parity/cluster && go test -c -o "$work/reconcile" ./internal/reconciler && go test -c -o "$work/alerts" ./internal/alerts && go test -c -o "$work/backup" ./internal/backup)
tables() { DATABASE_URL=$1 .venv/bin/python -c 'from app import models; from app.db import Base, engine; import app.kaisen.models; Base.metadata.create_all(engine)'; }
migrate() { DATABASE_URL=$1 "$work/api" migrate; }
# Go starts from the tables that Alembic made, as at the switch. On PostgreSQL there's nothing to switch from
if [ "${1:-}" = postgres ]; then
  tables "$py_url"
else
  for u in "$py_url" "$go_url"; do DATABASE_URL=$u .venv/bin/alembic upgrade head >"$work/alembic.log" 2>&1 || { tail -20 "$work/alembic.log"; exit 1; }; done
fi
migrate "$go_url"

# The reconcilers, on databases of their own, while the servers are compared
{
  tables "${base}py2$end" && migrate "${base}go2$end" &&
    env BACKUPS_ENABLED=1 BACKUP_KEY_SCOPED=1 BACKUP_BUCKET=b BACKUP_REGION=nyc3 BACKUP_ACCESS_KEY_ID=k BACKUP_SECRET_ACCESS_KEY=not-the-password PG_EGRESS_CIDR=10.9.0.0/16 \
      .venv/bin/python -W ignore server/parity/reconcile.py "${base}py2$end" "${base}go2$end" "$work/reconcile" "${ROUNDS:-60}"
} >"$work/reconcile.log" 2>&1 & reconcile=$!; pids+=("$reconcile")
{
  tables "${base}py3$end" && migrate "${base}go3$end" &&
    .venv/bin/python -W ignore server/parity/alerts.py "${base}py3$end" "${base}go3$end" "$work/alerts" "${ROUNDS:-60}"
} >"$work/alerts.log" 2>&1 & alerts=$!; pids+=("$alerts")
{ # MySQL and PostgreSQL take minutes for all rounds; SQLite covers the variety
  tables "${base}py4$end" && migrate "${base}go4$end" &&
    env BACKUPS_ENABLED=1 BACKUP_KEY_SCOPED=1 BACKUP_BUCKET=the-bucket BACKUP_REGION=nyc3 BACKUP_ACCESS_KEY_ID=k BACKUP_SECRET_ACCESS_KEY=not-the-password BACKUP_MAX_CONCURRENT=3 \
      .venv/bin/python -W ignore server/parity/backups.py "${base}py4$end" "${base}go4$end" "$work/backup" $((${ROUNDS:-60} / (${#mode} > 0 ? 3 : 1)))
} >"$work/backups.log" 2>&1 & backups=$!; pids+=("$backups")

p=$(port) g=$(port) pk=$(port) gk=$(port)
# a cluster for each, with the same in it. Python's client takes its address from a file
for k in "$pk" "$gk"; do "$work/cluster" "127.0.0.1:$k" "$FAKE_SERVICES" & pids+=($!); done
export BACKUPS_ENABLED=1 BACKUP_BUCKET=the-bucket BACKUP_REGION=nyc3 BACKUP_ACCESS_KEY_ID=k BACKUP_SECRET_ACCESS_KEY=not-the-password
export PY_CLUSTER=http://127.0.0.1:$pk GO_CLUSTER=http://127.0.0.1:$gk KUBECONFIG=$work/kubeconfig
printf 'apiVersion: v1\nkind: Config\ncurrent-context: c\nclusters: [{name: c, cluster: {server: "%s"}}]\ncontexts: [{name: c, context: {cluster: c, user: u}}]\nusers: [{name: u, user: {}}]\n' "$PY_CLUSTER" >"$KUBECONFIG"
PYTHONPATH=$PWD DATABASE_URL=$py_url .venv/bin/uvicorn --app-dir server/parity pyserver:app --port "$p" --log-level warning >"$work/py.log" 2>&1 & pids+=($!)
KUBE_API_URL=$GO_CLUSTER DATABASE_URL=$go_url "$work/api" -addr "127.0.0.1:$g" >"$work/go.log" 2>&1 & pids+=($!)
logs() { [ -z "${KEEP_LOGS:-}" ] || cp "$work"/*.log "$KEEP_LOGS"; for l in py go; do echo "--- $l log"; tail -5 "$work/$l.log"; done; exit 1; }
for x in "$p" "$g"; do curl -s -o /dev/null --retry 40 --retry-delay 1 --retry-connrefused "http://127.0.0.1:$x/healthz" || logs; done
PYTHONPATH=$PWD .venv/bin/python -W ignore server/parity/parity.py "http://127.0.0.1:$p" "http://127.0.0.1:$g" "$py_url" "$go_url" || logs

# Once more with a frontend and the guides, for what browsers and search engines get
export PARITY_STATIC=$work/static METRICS_TOKEN=not-the-token-of-prometheus MAX_NODES=3 BLOG_URL=https://blog.example.com LEGACY_HOSTS=old.example.com
cp -R frontend/public "$PARITY_STATIC" && mkdir "$PARITY_STATIC/assets"
echo '<!doctype html><title>The app</title><script src="/static/assets/app-abc123.js"></script>' >"$PARITY_STATIC/index.html"
.venv/bin/python -c 'print("\n".join(f"let x{i} = {i};" for i in range(9000)))' >"$PARITY_STATIC/assets/app-abc123.js"
echo 'a { color: red }' >"$PARITY_STATIC/small.css"
py_url=${base}py5$end go_url=${base}go5$end
tables "$py_url" && migrate "$go_url"
p=$(port) g=$(port)
PYTHONPATH=$PWD DATABASE_URL=$py_url .venv/bin/uvicorn --app-dir server/parity pyserver:app --port "$p" --log-level warning >"$work/py-pages.log" 2>&1 & pids+=($!)
KUBE_API_URL=$GO_CLUSTER DATABASE_URL=$go_url "$work/api" -addr "127.0.0.1:$g" -static "$PARITY_STATIC" >"$work/go-pages.log" 2>&1 & pids+=($!)
for x in "$p" "$g"; do curl -s -o /dev/null --retry 40 --retry-delay 1 --retry-connrefused "http://127.0.0.1:$x/healthz" || logs; done
PYTHONPATH=$PWD .venv/bin/python -W ignore server/parity/pages.py "http://127.0.0.1:$p" "http://127.0.0.1:$g" "$py_url" "$go_url" || logs

for l in reconcile alerts backups; do
  wait "${!l}" || { tail -40 "$work/$l.log"; exit 1; }
  tail -1 "$work/$l.log" | cut -d';' -f1
done
