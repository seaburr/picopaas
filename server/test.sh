#!/bin/bash
# All Go tests, the database ones on SQLite, PostgreSQL and MySQL at once, and the ones that manage apps' databases and
# buckets on real servers (MySQL, a PostgreSQL as strict as a managed one, Garage), with the coverage of all runs together:
#   server/test.sh [go test flags, such as -race]
# Needs Docker. MIN_COVERAGE (default 96) is the floor, in percent. RUNS="lite live" or "pg my" does a part, as the two CI jobs do.
set -euo pipefail
cd "$(dirname "$0")"
work=$(mktemp -d) pg=picopaas-test-pg-$$ my=picopaas-test-my-$$
port() { python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1])'; }
export POSTGRES_CONTAINER=picopaas-test-strict-$$ POSTGRES_DEV_DIR=$work/strict GARAGE_CONTAINER=picopaas-test-garage-$$ GARAGE_DEV_DIR=$work/garage
POSTGRES_DEV_PORT=$(port) GARAGE_S3_PORT=$(port) GARAGE_ADMIN_PORT=$(port); export POSTGRES_DEV_PORT GARAGE_S3_PORT GARAGE_ADMIN_PORT
cleanup() {
  docker rm -fv "$pg" "$my" >/dev/null 2>&1 || true
  ../scripts/dev/postgres-up.sh down >/dev/null 2>&1 || true
  ../scripts/dev/garage-up.sh down >/dev/null 2>&1 || true
  rm -rf "$work"
}
trap cleanup EXIT
mkdir "$work"/{lite,pg,my,live}
../scripts/dev/postgres-up.sh >"$work/strict.log" 2>&1 & strict=$!
../scripts/dev/garage-up.sh >"$work/garage.log" 2>&1 & garage=$!
docker run -d --name "$pg" --tmpfs /var/lib/postgresql/data -e POSTGRES_HOST_AUTH_METHOD=trust -p 127.0.0.1::5432 postgres:17 -c max_connections=300 >/dev/null
docker run -d --name "$my" --tmpfs /var/lib/mysql -e MYSQL_ALLOW_EMPTY_PASSWORD=1 -p 127.0.0.1::3306 mysql:8.4 --max-connections=400 >/dev/null
wait "$strict" || { cat "$work/strict.log"; exit 1; }
wait "$garage" || { cat "$work/garage.log"; exit 1; }
for _ in $(seq 90); do
  docker exec "$pg" pg_isready -h127.0.0.1 -q && docker exec "$my" mysql -h127.0.0.1 -uroot -e 'select 1' >/dev/null 2>&1 && break
  sleep 1
done
pkgs=$(go list ./internal/... | grep -vE 'storetest|registrytest|kubetest|servicetest' | paste -sd, -)
db=(./internal/alerts ./internal/backup ./internal/httpapi ./internal/kaisen ./internal/manage ./internal/store ./internal/ratelimit ./internal/reconciler)
run() { # name, packages...
  local name=$1 code=0; shift
  go test -count=1 -timeout=20m -cover -coverpkg="$pkgs" "${flags[@]+"${flags[@]}"}" "$@" -args -test.gocoverdir="$work/$name" >"$work/$name.txt" 2>&1 || code=$?
  echo "== $name"; grep -vE 'level=|^[0-9/]+ [0-9:]+ (INFO|WARN|ERROR)|no test files' "$work/$name.txt" | sed 's/coverage: .*//' || true
  return "$code"
}
flags=("$@") pids=() failed=0 runs=${RUNS:-lite pg my live}
has() { [[ " $runs " == *" $1 "* ]]; }
has lite && { run lite ./... & pids+=($!); }
has pg && { TEST_DATABASE_URL=postgresql://postgres@$(docker port "$pg" 5432 | head -1)/postgres run pg "${db[@]}" & pids+=($!); }
has my && { TEST_DATABASE_URL=mysql+pymysql://root@$(docker port "$my" 3306 | head -1)/ run my "${db[@]}" & pids+=($!); }
has live && { ( # shellcheck source=/dev/null
  . "$POSTGRES_DEV_DIR/postgres.env"
  # shellcheck source=/dev/null
  . "$GARAGE_DEV_DIR/garage.env"
  export TEST_DATABASE_URL; TEST_DATABASE_URL=mysql+pymysql://root@$(docker port "$my" 3306 | head -1)/
  run live ./internal/dbadmin ./internal/objectstore ./internal/s3 ) & pids+=($!); }
for p in "${pids[@]}"; do wait "$p" || failed=1; done
go tool covdata textfmt -i="$work/lite,$work/pg,$work/my,$work/live" -o="$work/c.out"
[ -z "${COVER_OUT:-}" ] || cp "$work/c.out" "$COVER_OUT"
total=$(go tool cover -func="$work/c.out" | awk '/^total:/ {print $3 + 0}')
echo "coverage: $total% of internal/"
awk -v t="$total" -v min="${MIN_COVERAGE:-96}" 'BEGIN {exit t < min}' || { echo "::error::Go coverage is below ${MIN_COVERAGE:-96}%"; failed=1; }
[ "$failed" = 0 ]
