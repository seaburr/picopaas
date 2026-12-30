#!/bin/bash
# Build the CLI for every system we release: cli-go/release.sh VERSION OUTPUT_DIR
# The file names are part of the download links in the app (frontend/src/utils/cli.ts) and in docs/CLI.md.
set -euo pipefail
[ $# = 2 ] || { echo "usage: release.sh VERSION OUTPUT_DIR"; exit 2; }
version=$1
mkdir -p "$2"; out=$(cd "$2" && pwd)
cd "$(dirname "$0")"
build() { CGO_ENABLED=0 GOOS=$1 GOARCH=$2 go build -trimpath -ldflags "-s -w -X main.version=$version" -o "$out/picopaas-$3" .; }
build darwin arm64 macos-arm64
build darwin amd64 macos-amd64
build linux amd64 linux-amd64
build linux arm64 linux-arm64
build windows amd64 windows-amd64.exe
cd "$out"
if command -v sha256sum >/dev/null; then sha256sum picopaas-* >SHA256SUMS; else shasum -a 256 picopaas-* >SHA256SUMS; fi
cat SHA256SUMS
