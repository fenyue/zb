#!/usr/bin/env python3
"""ZCode 本地 provider 目录缓存补丁：把大窗口模型的 contextWindow 降到目标值，
使 ZCode 内置自动压缩提前到目标水位附近触发（无需 hook 提示）。

公式（zcode.cjs）:
    threshold = contextWindow - min(maxOutputTokens??32000, max(21000, floor(contextWindow*0.08))) - buffer(13000)
    350000 -> 350000 - 28000 - 13000 = 309000

用法:
    python scripts/zcode-compact-patch.py [--threshold 350000] [--min-window 1000000] [--dry-run] [--all]

默认只改最新版本目录；--all 改所有版本目录（一次性清理历史缓存）。
每次运行先备份为 <file>.bak-<时间戳>，写入走临时文件 + os.replace（原子）。
升级 ZCode 后重跑本脚本即可重新生效。
"""
import argparse
import glob
import json
import os
import shutil
import time

PATTERN = os.path.join(
    os.path.expanduser("~"), ".zcode", "v2", "runtime", "provider", "*", "*", "*", "zcode-builtin.json")


def patch_node(node, min_window, target, counter):
    if isinstance(node, dict):
        for k, v in list(node.items()):
            if k == "contextWindow" and isinstance(v, (int, float)) and v >= min_window:
                node[k] = target
                counter[0] += 1
            else:
                patch_node(v, min_window, target, counter)
    elif isinstance(node, list):
        for v in node:
            patch_node(v, min_window, target, counter)


def latest_version(files):
    """返回版本号最大的文件集合（仅该版本目录）。"""
    def ver(p):
        parts = p.replace("\\", "/").split("/")
        try:
            return tuple(int(x) for x in parts[-3].split("."))
        except Exception:
            return (0,)
    if not files:
        return []
    top = max(ver(p) for p in files)
    return [p for p in files if ver(p) == top]


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--threshold", type=int, default=350000)
    ap.add_argument("--min-window", type=int, default=1000000)
    ap.add_argument("--dry-run", action="store_true")
    ap.add_argument("--all", action="store_true", help="改所有版本目录（默认只改最新版本）")
    args = ap.parse_args()

    files = sorted(glob.glob(PATTERN))
    if not args.all:
        files = latest_version(files)
    if not files:
        print("NO_CATALOG_FOUND:", PATTERN)
        return 2

    for path in files:
        try:
            with open(path, "r", encoding="utf-8") as f:
                data = json.load(f)
        except Exception as e:
            print(f"SKIP {path}: {e}")
            continue
        counter = [0]
        patch_node(data, args.min_window, args.threshold, counter)
        if counter[0] == 0:
            print(f"UNCHANGED {path}")
            continue
        if args.dry_run:
            print(f"DRY-RUN would patch {counter[0]} contextWindow in {path}")
            continue
        bak = f"{path}.bak-{time.strftime('%Y%m%d-%H%M%S')}"
        shutil.copy2(path, bak)
        tmp = path + ".tmp"
        with open(tmp, "w", encoding="utf-8") as f:
            json.dump(data, f, ensure_ascii=False, indent=2)
        os.replace(tmp, path)
        print(f"PATCHED {counter[0]} contextWindow -> {args.threshold} in {path}\n  backup: {bak}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
