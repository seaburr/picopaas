#!/bin/bash
# Compare the Go server with the Python one on fresh databases. Run from anywhere:
#   server/parity/run.sh          SQLite
#   server/parity/run.sh mysql    MySQL 8.4 in Docker (what production runs); the container is removed afterwards
#   server/parity/run.sh postgres PostgreSQL 17, likewise. Its schema comes from the models: alembic's chain is MySQL's
set -euo pipefail
cd "$(dirname "$0")/../.."
export ENVIRONMENT=dev PYTHONDONTWRITEBYTECODE=1 VOLUMES_ENABLED=1 FAKE_REGISTRY=$PWD/server/parity/registry.json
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
  docker exec "$box" mysql -h127.0.0.1 -uroot -e 'create database py; create database go'
  py_url="mysql+pymysql://root@127.0.0.1:$db/py" go_url="mysql+pymysql://root@127.0.0.1:$db/go"
elif [ "${1:-}" = postgres ]; then
  db=$(port)
  docker run -d --name "$box" -e POSTGRES_HOST_AUTH_METHOD=trust -p "127.0.0.1:$db:5432" postgres:17 >/dev/null
  for _ in $(seq 90); do docker exec "$box" pg_isready -h127.0.0.1 -q && break; sleep 1; done
  docker exec "$box" createdb -U postgres py
  docker exec "$box" createdb -U postgres go
  py_url="postgresql+psycopg://postgres@127.0.0.1:$db/py" go_url="postgresql+psycopg://postgres@127.0.0.1:$db/go"
else
  py_url="sqlite:///$work/py.db" go_url="sqlite:///$work/go.db"
fi
upgrade=(upgrade head)
if [ "${1:-}" = postgres ]; then
  upgrade=(stamp head)
  for u in "$py_url" "$go_url"; do DATABASE_URL=$u .venv/bin/python -c 'from app import models; from app.db import Base, engine; Base.metadata.create_all(engine)'; done
fi
for u in "$py_url" "$go_url"; do DATABASE_URL=$u .venv/bin/alembic "${upgrade[@]}" >"$work/alembic.log" 2>&1 || { tail -20 "$work/alembic.log"; exit 1; }; done
(cd server && go build -tags parity -o "$work/api" ./cmd/api)

p=$(port) g=$(port)
PYTHONPATH=$PWD DATABASE_URL=$py_url .venv/bin/uvicorn --app-dir server/parity pyserver:app --port "$p" --log-level warning >"$work/py.log" 2>&1 & pids+=($!)
DATABASE_URL=$go_url "$work/api" -addr "127.0.0.1:$g" >"$work/go.log" 2>&1 & pids+=($!)
logs() { for l in py go; do echo "--- $l log"; tail -5 "$work/$l.log"; done; exit 1; }
for x in "$p" "$g"; do curl -s -o /dev/null --retry 40 --retry-delay 1 --retry-connrefused "http://127.0.0.1:$x/healthz" || logs; done
.venv/bin/python server/parity/parity.py "http://127.0.0.1:$p" "http://127.0.0.1:$g" "$py_url" "$go_url" || logs
