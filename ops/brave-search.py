#!/usr/bin/env python3
"""Brave Search API CLI — 搜索路由的英文通道。

路由定位: 英文检索优先本脚本；连接失败=代理不可用，回退其他搜索通道。
前置: 需要能访问 api.search.brave.com（受限网络下配置代理）；免费档每月约
      $5 额度，注册时可能要求绑卡（以官方条款为准）。
key:  --key > $BRAVE_API_KEY > CWD secret/brave-key.txt
      > ~/.zcode/secret/brave-key.txt（纪律: 密钥只存 secret/，永不入 git/日志）。
用法: python3 ops/brave-search.py "rust simd substring search" --proxy http://127.0.0.1:7890
      （Windows Git Bash 用 python 代替 python3；UTF-8 报错加 PYTHONUTF8=1 前缀）
"""
import argparse
import json
import os
import subprocess
import sys
import urllib.parse
from pathlib import Path


def load_key(explicit: str | None) -> str:
    if explicit:
        return explicit.strip()
    if os.environ.get("BRAVE_API_KEY"):
        return os.environ["BRAVE_API_KEY"].strip()
    script_repo = Path(__file__).resolve().parents[1]
    for p in (
        Path("secret/brave-key.txt"),
        script_repo / "secret" / "brave-key.txt",
        Path.home() / ".zcode/secret/brave-key.txt",
    ):
        if p.exists():
            return p.read_text().strip()
    sys.exit("no key: --key / $BRAVE_API_KEY / secret/brave-key.txt 均未找到（注册见 api-dashboard.search.brave.com）")


def main() -> None:
    ap = argparse.ArgumentParser(description="Brave Search API CLI")
    ap.add_argument("query")
    ap.add_argument("--count", type=int, default=5)
    ap.add_argument("--country", default=None, help="ISO 国家码, 如 us / jp")
    ap.add_argument("--lang", default=None, help="search_lang, 如 en / zh-hans")
    ap.add_argument("--freshness", default=None, help="pd=24h pw=7d pm=月 py=年")
    ap.add_argument("--proxy", default=None, help="如 http://127.0.0.1:7890")
    ap.add_argument("--key", default=None)
    ap.add_argument("--json", action="store_true", help="输出原始 JSON")
    a = ap.parse_args()

    params: dict[str, str | int] = {"q": a.query, "count": a.count}
    for flag, name in ((a.country, "country"), (a.lang, "search_lang"), (a.freshness, "freshness")):
        if flag:
            params[name] = flag
    url = "https://api.search.brave.com/res/v1/web/search?" + urllib.parse.urlencode(params)

    cmd = [
        "curl", "-s", "--compressed", "--max-time", "15",
        "-w", "\n%{http_code}", url,
        "-H", "Accept: application/json",
        "-H", "X-Subscription-Token: " + load_key(a.key),
    ]
    if a.proxy:
        cmd += ["-x", a.proxy]
    proc = subprocess.run(cmd, capture_output=True, text=True)
    if proc.returncode != 0:
        sys.exit(f"curl rc={proc.returncode}（000=代理不在或网络不通）→ 按路由回退 tvly（skill: tavily-search）")
    body, _, code = proc.stdout.rpartition("\n")
    if code != "200":
        sys.exit(f"HTTP {code}: {body[:300]}")
    data = json.loads(body)
    if a.json:
        print(json.dumps(data, ensure_ascii=False, indent=2))
        return
    web = data.get("web", {}).get("results", [])
    if not web:
        print("0 results")
        return
    for i, r in enumerate(web, 1):
        age = f" [{r['age']}]" if r.get("age") else ""
        desc = (r.get("description") or "")[:200]
        print(f"{i}. {r['title']}{age}\n   {r['url']}\n   {desc}\n")


if __name__ == "__main__":
    main()
