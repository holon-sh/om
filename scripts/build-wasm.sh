#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
OUT="${1:-$ROOT/build/om.wasm}"

mkdir -p "$(dirname "$OUT")"
(cd "$ROOT" && GOOS=wasip1 GOARCH=wasm go build -buildmode=c-shared -ldflags="-s -w" -o "$OUT" ./cmd/wasm)
ls -lh "$OUT"
