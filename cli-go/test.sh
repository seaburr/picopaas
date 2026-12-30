#!/bin/bash
# The Go tests of the command line, with their coverage: cli-go/test.sh [go test flags, such as -race]
# MIN_COVERAGE (default 96) is the floor, in percent.
set -euo pipefail
cd "$(dirname "$0")"
out=$(mktemp); trap 'rm -f "$out"' EXIT
go test -count=1 -coverpkg=./... -coverprofile="$out" "$@" ./... | sed 's/coverage: .*//'
total=$(go tool cover -func="$out" | awk '/^total:/ {print $3 + 0}')
echo "coverage: $total%"
awk -v t="$total" -v min="${MIN_COVERAGE:-96}" 'BEGIN {exit t < min}' || { echo "::error::Go coverage is below ${MIN_COVERAGE:-96}%"; exit 1; }
