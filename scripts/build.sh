#!/usr/bin/env bash
# Build zb for windows/amd64 plus darwin/linux targets.
# Usage: build.sh [all|win] - deploy passes "win".
# Outputs land in dist/ (gitignored).
# If your network needs a Go module proxy, set GOPROXY in your environment.
set -euo pipefail
cd "$(dirname "$0")/.."

export CGO_ENABLED=0

mkdir -p dist
GOOS=windows GOARCH=amd64 go build -trimpath -ldflags "-s -w" -o dist/zb.exe ./cmd/zb
echo "dist/zb.exe built"

TARGET="${1:-all}"
if [ "$TARGET" = "win" ]; then
  echo "BUILD OK ($TARGET)"
  exit 0
fi

GOOS=darwin GOARCH=arm64 go build -trimpath -ldflags "-s -w" -o dist/zb-darwin-arm64 ./cmd/zb
GOOS=darwin GOARCH=amd64 go build -trimpath -ldflags "-s -w" -o dist/zb-darwin-amd64 ./cmd/zb
GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w" -o dist/zb-linux-amd64 ./cmd/zb

for f in dist/zb.exe dist/zb-darwin-arm64 dist/zb-darwin-amd64 dist/zb-linux-amd64; do
  printf '%s %s bytes\n' "$f" "$(wc -c < "$f" | tr -d ' ')"
done
echo "BUILD OK ($TARGET)"
