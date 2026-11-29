#!/usr/bin/env bash
# One-shot local deploy: build all -> install (registers hook+MCP into
# ~/.zcode/cli/config.json, idempotent) -> doctor check.
# config.json is backed up to config.json.pre-deploy.bak before install.
# Works on Windows (Git Bash/MSYS), macOS and Linux: picks the right dist/ binary.
set -euo pipefail
cd "$(dirname "$0")/.."

bash scripts/build.sh

case "$(uname -s)/$(uname -m)" in
  MINGW*/*|MSYS*/*|CYGWIN*/*) EXE=dist/zb.exe ;;
  Darwin/arm64) EXE=dist/zb-darwin-arm64 ;;
  Darwin/*) EXE=dist/zb-darwin-amd64 ;;
  Linux/x86_64) EXE=dist/zb-linux-amd64 ;;
  *) echo "deploy.sh: unsupported platform $(uname -s)"; exit 1 ;;
esac

CFG="$HOME/.zcode/cli/config.json"
[ -f "$CFG" ] && cp "$CFG" "$CFG.pre-deploy.bak"

"$EXE" install

# doctor exit 1 is tolerated: "serve not running" and "empty db" are
# expected outside a ZCode session. Read the output above instead.
"$EXE" doctor || echo "WARN: doctor reported FAIL items - verify above. 'serve not running' is expected while deploying outside a ZCode session."

# Statusbar asar patch ensure (2026-11-27): a ZCode desktop auto-update
# overwrites app.asar and silently strips the patch; on macOS it may also
# be missing from day one (App Management TCC blocks unauthorized writers,
# incl. ssh sessions - see statusbar darwinManualHint). Check-driven:
# injected skips; missing states run install - a failure (e.g. TCC in an
# ssh deploy session) warns and the deploy still proceeds.
SB_STATE="$("$EXE" statusbar check 2>/dev/null | grep -o '"state": *"[a-z_]*"' | head -1 | cut -d'"' -f4 || true)"
if [ "$SB_STATE" = "injected" ]; then
  echo "statusbar: asar patch present - skip."
elif [ -z "$SB_STATE" ]; then
  echo "WARN: statusbar check no state line - ZCode desktop app.asar not found? Skipped."
else
  echo "statusbar: asar patch missing/stale (state=$SB_STATE) - reinstalling..."
  "$EXE" statusbar install || echo "WARN: statusbar install failed - statusbar and the zb sidebar button stay hidden. On macOS: run it in a local terminal (grant App Management on first prompt); re-run: $EXE statusbar install"
fi

echo
echo "DEPLOY OK. Restart ZCode so the new hook/MCP and asar patch take effect."
