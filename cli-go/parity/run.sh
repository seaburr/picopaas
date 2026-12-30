#!/bin/bash
# Compare the Go command line with cli/picopaas.py, side by side: cli-go/parity/run.sh [words that case names must contain]
# Needs Go, openssl and the repo's .venv. Takes about a minute, most of it waiting for the 30-second timeout.
set -euo pipefail
cd "$(dirname "$0")/../.."
(cd cli-go && go build -o .build/picopaas .)
PYTHONDONTWRITEBYTECODE=1 exec .venv/bin/python cli-go/parity/parity.py "$@"
