#!/usr/bin/env bash
# scripts/regress.sh — 验收前回归门：执行台账库中全部 auto 用例（zb trace run）。
# 数据在项目台账库 <data>/ledger/<pid>.db；任一 auto 用例失败 exit 2。
#
# 用法: bash scripts/regress.sh [--only TC-001,TC-002] [--req REQ-001] [--timeout 120s]
set -euo pipefail
cd "$(dirname "$0")/.."

ZB_BIN="${ZB_BIN:-}"
if [ -z "$ZB_BIN" ]; then
  if command -v zb >/dev/null 2>&1; then
    ZB_BIN="$(command -v zb)"
  elif [ -x /e/.zcode_tool/zb.exe ]; then
    ZB_BIN=/e/.zcode_tool/zb.exe
  elif [ -x "$HOME/.zcode_tool/zb.exe" ]; then
    ZB_BIN="$HOME/.zcode_tool/zb.exe"
  else
    echo "[regress] 找不到 zb 可执行文件（设 ZB_BIN 指向 zb/zb.exe）" >&2
    exit 1
  fi
fi

# 兼容旧版 zb：不认识 --trigger 时用法错 exit 2，会打穿 set -e；探测帮助文本再决定
help_out=$("$ZB_BIN" trace run -h 2>&1 || true)
case "$help_out" in
  *--trigger*)
    exec "$ZB_BIN" trace run --dir "$PWD" --trigger regress "$@"
    ;;
  *)
    echo "[regress] 已安装的 zb 不支持 --trigger，本轮按手动来源记录；部署新版后自动带上" >&2
    exec "$ZB_BIN" trace run --dir "$PWD" "$@"
    ;;
esac
