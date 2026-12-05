#!/usr/bin/env bash
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
OUT="$ROOT/src/apps/shell-desktop/src-tauri/binaries"
mkdir -p "$OUT"
case "$(uname -s)-$(uname -m)" in
  Darwin-x86_64) TARGET="x86_64-apple-darwin"; GOOS=darwin; GOARCH=amd64; EXT="" ;;
  Darwin-arm64) TARGET="aarch64-apple-darwin"; GOOS=darwin; GOARCH=arm64; EXT="" ;;
  Linux-x86_64) TARGET="x86_64-unknown-linux-gnu"; GOOS=linux; GOARCH=amd64; EXT="" ;;
  Linux-aarch64) TARGET="aarch64-unknown-linux-gnu"; GOOS=linux; GOARCH=arm64; EXT="" ;;
  MINGW*|MSYS*|CYGWIN*) TARGET="x86_64-pc-windows-msvc"; GOOS=windows; GOARCH=amd64; EXT=".exe" ;;
  *) echo "unsupported build host: $(uname -s)-$(uname -m)" >&2; exit 1 ;;
esac
cd "$ROOT"
CGO_ENABLED=0 GOOS="$GOOS" GOARCH="$GOARCH" go build -trimpath -o "$OUT/waystation-connector-$TARGET$EXT" ./src/services/connector/cmd/waystation-connector
echo "sidecar: $OUT/waystation-connector-$TARGET$EXT"
