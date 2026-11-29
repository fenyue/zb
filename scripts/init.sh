#!/usr/bin/env bash
# One-shot init for a fresh machine after cloning/copying this repo:
# check Go -> deploy (build+install+doctor) -> print first-run guide.
# Data root is created by install; existing db is never touched.
set -euo pipefail
cd "$(dirname "$0")/.."

if ! command -v go >/dev/null 2>&1; then
  echo "INIT FAILED: Go toolchain not found in PATH. Install Go 1.26+ first."
  exit 1
fi

bash scripts/deploy.sh

echo
echo "=== First-run guide ==="
echo "1. Restart ZCode so hook/MCP registration takes effect."
echo "2. Fresh machine with empty db: import lessons/knowledge or run"
echo "   dist/zb sync-pull to sync from the other machine, see docs/SETUP.md."
echo "3. Data root: first existing drive D..Z as <drive>/.zcode_data, else HOME."
