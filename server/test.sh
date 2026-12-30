#!/bin/bash
# All Go tests, the database ones on SQLite, PostgreSQL and MySQL at once, with the coverage of the three runs together:
#   server/test.sh [go test flags, such as -race]
# Needs Docker. MIN_COVERAGE (default 96) is the floor, in percent.
set -euo pipefail
cd "$(dirname "$0")"
work=$(mktemp -d) pg=picopaas-test-pg-$$ my=picopaas-test-my-$$
trap 'docker rm -fv "$pg" "$my" >/dev/null 2>&1 || true; rm -rf "$work"' EXIT
mkdir "$work"/{lite,pg,my}
docker run -d --name "$pg" --tmpfs /var/lib/postgresql/data -e POSTGRES_HOST_AUTH_METHOD=trust -p 127.0.0.1::5432 postgres:17 -c max_connections=300 >/dev/null
docker run -d --name "$my" --tmpfs /var/lib/mysql -e MYSQL_ALLOW_EMPTY_PASSWORD=1 -p 127.0.0.1::3306 mysql:8.4 --max-connections=400 >/dev/null
for _ in $(seq 90); do
  docker exec "$pg" pg_isready -h127.0.0.1 -q && docker exec "$my" mysql -h127.0.0.1 -uroot -e 'select 1' >/dev/null 2>&1 && break
  sleep 1
done
pkgs=$(go list ./internal/... | grep -vE 'storetest|registrytest' | paste -sd, -)
db=(./internal/httpapi ./internal/store ./internal/ratelimit)
run() { # name, packages...
  local name=$1 code=0; shift
  go test -count=1 -cover -coverpkg="$pkgs" "${flags[@]+"${flags[@]}"}" "$@" -args -test.gocoverdir="$work/$name" >"$work/$name.txt" 2>&1 || code=$?
  echo "== $name"; grep -vE 'level=|^[0-9/]+ [0-9:]+ (INFO|WARN|ERROR)|no test files' "$work/$name.txt" | sed 's/coverage: .*//' || true
  return "$code"
}
flags=("$@") pids=() failed=0
run lite ./... & pids+=($!)
TEST_DATABASE_URL=postgresql://postgres@$(docker port "$pg" 5432 | head -1)/postgres run pg "${db[@]}" & pids+=($!)
TEST_DATABASE_URL=mysql+pymysql://root@$(docker port "$my" 3306 | head -1)/ run my "${db[@]}" & pids+=($!)
for p in "${pids[@]}"; do wait "$p" || failed=1; done
go tool covdata textfmt -i="$work/lite,$work/pg,$work/my" -o="$work/c.out"
[ -z "${COVER_OUT:-}" ] || cp "$work/c.out" "$COVER_OUT"
total=$(go tool cover -func="$work/c.out" | awk '/^total:/ {print $3 + 0}')
echo "coverage: $total% of internal/"
awk -v t="$total" -v min="${MIN_COVERAGE:-96}" 'BEGIN {exit t < min}' || { echo "::error::Go coverage is below ${MIN_COVERAGE:-96}%"; failed=1; }
exit "$failed"
