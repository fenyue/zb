# -*- coding: utf-8 -*-
"""Python 探针模板：单文件、只依赖标准库，一次执行给出可解析结果。

调用契约（调用方依赖，勿随意改动）：
  - argv[0] = 输入路径（必填），其余参数原样透传给探针主体；
  - 无参运行只打印用法并 exit 0（可当自检）；
  - 输入路径不存在：stderr 明示 + exit 2；
  - 结果统一 json.dumps(..., ensure_ascii=False) 写到 <cwd>/tmp/probe-result.json
    并同时打印到 stdout；
  - 未捕获异常打印完整 traceback 后 exit 1（归因靠 traceback 首尾行）。
"""
from __future__ import annotations

import json
import sys
import traceback
from pathlib import Path

RESULT_REL = Path("tmp") / "probe-result.json"


def usage() -> None:
    print(f"用法: python {Path(sys.argv[0]).name} <输入路径> [其余参数...]")


def probe(input_path: Path, extra: list[str]) -> dict:
    """探针主体：替换为真实分析逻辑，返回可 JSON 序列化的 dict。"""
    return {
        "input": str(input_path),
        "size": input_path.stat().st_size,
        "extra_args": extra,
    }


def main(argv: list[str]) -> int:
    if not argv:
        usage()
        return 0
    input_path = Path(argv[0])
    if not input_path.exists():
        print(f"输入不存在: {input_path}", file=sys.stderr)
        return 2
    result = probe(input_path, argv[1:])
    text = json.dumps(result, ensure_ascii=False, indent=2)
    out = Path.cwd() / RESULT_REL
    out.parent.mkdir(parents=True, exist_ok=True)
    out.write_text(text + "\n", encoding="utf-8")
    print(text)
    return 0


if __name__ == "__main__":
    try:
        sys.exit(main(sys.argv[1:]))
    except SystemExit:
        raise
    except BaseException:  # 顶层兜底：完整 traceback 后 exit 1，便于归因
        traceback.print_exc()
        sys.exit(1)
