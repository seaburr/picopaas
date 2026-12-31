#!/bin/bash
# Look for new inputs that break something: server/fuzz.sh [seconds for each target, default 20]
# go test already replays the known inputs (the seeds, and testdata/fuzz/). An input found here is written to the package's
# testdata/fuzz/: fix the bug and commit the file, and it's a regression test from then on.
set -euo pipefail
cd "$(dirname "$0")"
seconds=${1:-20} parallel=${JOBS:-3}
work=$(mktemp -d); trap 'rm -rf "$work"' EXIT
targets=() pids=() failed=0
while read -r file name; do targets+=("$(dirname "$file") $name"); done < <(grep -roE --include='*_test.go' '^func Fuzz[A-Za-z]+' internal | sed 's/:func / /')
[ "${#targets[@]}" -ge 24 ] || { echo "only ${#targets[@]} fuzz targets found"; exit 1; }
n=0
for t in "${targets[@]}"; do
  read -r dir name <<<"$t"
  (go test -run '^$' -fuzz "^$name\$" -fuzztime "${seconds}s" -parallel 2 "./$dir" >"$work/$name" 2>&1 || { echo FAILED >>"$work/$name"; exit 1; }) & pids+=($!)
  n=$((n + 1))
  if [ $((n % parallel)) = 0 ]; then
    for p in "${pids[@]}"; do wait "$p" || failed=1; done
    pids=()
  fi
done
for p in ${pids[@]+"${pids[@]}"}; do wait "$p" || failed=1; done
for t in "${targets[@]}"; do
  read -r dir name <<<"$t"
  echo "$name: $(grep -oE 'execs: [0-9]+' "$work/$name" | tail -1)$(grep -q FAILED "$work/$name" && echo ' FAILED')"
  ! grep -q FAILED "$work/$name" || grep -vE 'INFO|level=|^fuzz: elapsed' "$work/$name" | head -40
done
exit "$failed"
