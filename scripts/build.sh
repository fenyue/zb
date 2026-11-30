#!/usr/bin/env bash
# Build zb for windows/amd64 plus darwin/linux targets.
# Usage: build.sh [all|win] - deploy passes "win".
# 发布构建：ZB_VERSION=0.4.4 bash scripts/build.sh（未设则取最近 git tag，
# 再退回 serve.go 里的默认版本）。二进制自报版本 = 此处注入值。
# Outputs land in dist/ (gitignored).
# If your network needs a Go module proxy, set GOPROXY in your environment.
set -euo pipefail
cd "$(dirname "$0")/.."

export CGO_ENABLED=0

# 版本注入优先级：ZB_VERSION > 最近 git tag > serve.go 默认值（不注入）。
# --match 只认 v 开头的版本 tag。
VERSION="${ZB_VERSION:-$(git describe --tags --abbrev=0 --match 'v[0-9]*' 2>/dev/null | sed 's/^v//' || true)}"
LDFLAGS="-s -w"
if [ -n "$VERSION" ]; then
  LDFLAGS="$LDFLAGS -X zb/internal/serve.Version=$VERSION"
fi
echo "version: ${VERSION:-<serve.go default>}"

mkdir -p dist
GOOS=windows GOARCH=amd64 go build -trimpath -ldflags "$LDFLAGS" -o dist/zb.exe ./cmd/zb
echo "dist/zb.exe built"

TARGET="${1:-all}"
if [ "$TARGET" = "win" ]; then
  echo "BUILD OK ($TARGET)"
  exit 0
fi

GOOS=darwin GOARCH=arm64 go build -trimpath -ldflags "$LDFLAGS" -o dist/zb-darwin-arm64 ./cmd/zb
GOOS=darwin GOARCH=amd64 go build -trimpath -ldflags "$LDFLAGS" -o dist/zb-darwin-amd64 ./cmd/zb
GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "$LDFLAGS" -o dist/zb-linux-amd64 ./cmd/zb

for f in dist/zb.exe dist/zb-darwin-arm64 dist/zb-darwin-amd64 dist/zb-linux-amd64; do
  printf '%s %s bytes\n' "$f" "$(wc -c < "$f" | tr -d ' ')"
done
echo "BUILD OK ($TARGET)"
