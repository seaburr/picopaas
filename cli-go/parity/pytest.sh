#!/bin/bash
# Run Python's tests of the command line against the Go binary: cli-go/parity/pytest.sh [pytest arguments]
# Without arguments: every test that runs the command line, which takes about a minute because the polling is real.
set -euo pipefail
cd "$(dirname "$0")/../.."
(cd cli-go && go build -o .build/picopaas .)
if [ $# = 0 ]; then
  while read -r f; do set -- "$@" "$f"; done < <(grep -rlE --include='*.py' 'import picopaas|test_cli' tests)
fi
PYTHONPATH="$PWD:$PWD/cli-go/parity" PYTHONDONTWRITEBYTECODE=1 exec .venv/bin/python -m pytest -q -p no:cacheprovider -p pytest_cli -n 4 "$@"
