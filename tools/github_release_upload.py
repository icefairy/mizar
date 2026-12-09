#!/usr/bin/env python3
"""创建 GitHub Release 并上传 dist/ 下的四个 xz 预编译资产。
凭据从 ~/.git-credentials 的 github.com 条目读取；网络走 socks5h 代理。
用法:
  python3 tools/github_release_upload.py check
  python3 tools/github_release_upload.py create <tag> [--title ...] [--notes-file FILE] [--asset ...]
"""
import argparse
import os
import re
import sys
import urllib.parse
from pathlib import Path

try:
    import requests
except ImportError:
    sys.exit("需要 requests: pip install requests pysocks")

REPO = "icefairy/mizar"
API = f"https://api.github.com/repos/{REPO}"
PROXY = "socks5h://Ice:Ice_2026@192.168.3.40:10810"
CRED = Path.home() / ".git-credentials"
DEFAULT_ASSETS = [
    "mizar-linux-amd64.xz",
    "mizar-linux-arm64.xz",
    "mizar-windows-amd64.exe.xz",
    "mizar-win7.exe.xz",
]


def session():
    m = re.search(r"https://([^:]+):([^@]+)@github\.com", CRED.read_text())
    if not m:
        sys.exit("在 ~/.git-credentials 中找不到 github.com 凭据")
    user, token = urllib.parse.unquote(m.group(1)), urllib.parse.unquote(m.group(2))
    s = requests.Session()
    s.proxies.update({"https": PROXY, "http": PROXY})
    s.auth = (user, token)
    s.headers.update({"Accept": "application/vnd.github+json"})
    return s


def check(s):
    r = s.get(API, timeout=30)
    print("repo status", r.status_code)
    if r.ok:
        d = r.json()
        print(d["full_name"], d["html_url"])
    else:
        print(r.text[:500])
    return 0 if r.ok else 1


def upload(s, release_id, path):
    name = path.name
    # 先查是否已存在同名资产，避免重复上传
    r = s.get(f"{API}/releases/{release_id}/assets", timeout=30)
    r.raise_for_status()
    for a in r.json():
        if a["name"] == name:
            print(f"  = {name} 已存在 (id={a['id']}), 跳过")
            return
    headers = {"Content-Type": "application/octet-stream"}
    # 流式上传 + 重试：大文件直接 data=f 会把整块缓冲，代理链路上容易写超时。
    # 用 (30, 120) 读/写超时，失败重试 3 次；每次重试前重开文件句柄。
    last = None
    for attempt in range(3):
        try:
            with path.open("rb") as f:
                r = s.post(
                    f"https://uploads.github.com/repos/{REPO}/releases/{release_id}/assets",
                    params={"name": name},
                    headers=headers,
                    data=f,
                    timeout=(30, 120),
                )
            if r.ok:
                print(f"  + {name} 上传成功 ({path.stat().st_size} bytes)", flush=True)
                return
            print(f"  ! {name} 上传失败: {r.status_code} {r.text[:200]}", flush=True)
            if r.status_code < 500:
                sys.exit(1)
            last = f"HTTP {r.status_code}"
        except Exception as e:  # 网络抖动 / 代理写超时
            last = repr(e)
            print(f"  ~ {name} 第 {attempt+1} 次失败: {last}", flush=True)
        if attempt < 2:
            import time
            time.sleep(3)
    print(f"  ! {name} 三次均失败: {last}", flush=True)
    sys.exit(1)


def create(s, tag, title, notes, assets, draft=False):
    r = s.get(f"{API}/releases/tags/{tag}", timeout=30)
    if r.ok:
        rel = r.json()
        print(f"Release {tag} 已存在 (id={rel['id']}), 复用")
    elif r.status_code == 404:
        payload = {
            "tag_name": tag,
            "name": title or tag,
            "body": notes or "",
            "draft": draft,
            "prerelease": False,
        }
        r = s.post(f"{API}/releases", json=payload, timeout=60)
        if not r.ok:
            print("创建 Release 失败:", r.status_code, r.text[:500])
            sys.exit(1)
        rel = r.json()
        print(f"Release {tag} 已创建 (id={rel['id']}): {rel['html_url']}")
    else:
        print("查询 Release 失败:", r.status_code, r.text[:500])
        sys.exit(1)

    for asset in assets:
        p = Path(asset)
        if not p.is_file():
            sys.exit(f"资产不存在: {p}")
        upload(s, rel["id"], p)
    print("完成:", rel["html_url"])


def main():
    ap = argparse.ArgumentParser()
    sub = ap.add_subparsers(dest="cmd", required=True)
    sub.add_parser("check")
    c = sub.add_parser("create")
    c.add_argument("tag")
    c.add_argument("--title")
    c.add_argument("--notes-file")
    c.add_argument("--notes", default="")
    c.add_argument("--asset", action="append", dest="assets")
    c.add_argument("--draft", action="store_true")
    args = ap.parse_args()
    s = session()
    if args.cmd == "check":
        return check(s)
    notes = args.notes
    if args.notes_file:
        notes = Path(args.notes_file).read_text(encoding="utf-8")
    assets = args.assets or [str(Path("dist") / a) for a in DEFAULT_ASSETS]
    return create(s, args.tag, args.title, notes, assets, args.draft)


if __name__ == "__main__":
    sys.exit(main())
