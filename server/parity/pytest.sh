#!/bin/bash
# Run Python's tests against the Go server: server/parity/pytest.sh tests/test_auth.py ...
# Without arguments: the files in ported_tests.txt, which are the ones that reach a ported route today. At least MIN_PASSED
# of their tests must pass, so a test that starts being skipped is noticed. To refresh both after porting routes, run
#   server/parity/pytest.sh tests --ignore=tests/e2e --ignore=tests/pentest --junitxml=out.xml
# Tests about routes that aren't ported yet are skipped and counted. Coverage of the Go code is printed at the end.
set -euo pipefail
cd "$(dirname "$0")/../.."
MIN_PASSED=2150
work=$(mktemp -d); trap 'rm -rf "$work"' EXIT
mkdir "$work/cov"
(cd server && go build -tags parity -cover -coverpkg=./... -o .build/api ./cmd/api)
all=("$@")
if [ $# = 0 ]; then
  while read -r f; do all+=("$f"); done <server/parity/ported_tests.txt
fi
code=0
PICOPAAS_GO=1 GOCOVERDIR="$work/cov" .venv/bin/python -m pytest -q -p no:cacheprovider -n "${JOBS:-4}" "${all[@]}" 2>&1 | tee "$work/out" || code=$?
(cd server && go tool covdata textfmt -i="$work/cov" -o="$work/c.out" && go tool cover -func="$work/c.out" | tail -1)
if [ $# = 0 ]; then
  passed=$(grep -oE '[0-9]+ passed' "$work/out" | tail -1 | cut -d' ' -f1)
  [ "${passed:-0}" -ge "$MIN_PASSED" ] || { echo "::error::only ${passed:-0} tests passed against Go; at least $MIN_PASSED did before"; code=1; }
fi
exit "$code"
