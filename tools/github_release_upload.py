#!/usr/bin/env python3
"""创建 GitHub Release 并上传 dist/ 下的四个 xz 预编译资产。
凭据从 ~/.git-credentials 的 github.com 条目读取；代理从环境变量
（MIZAR_PROXY/https_proxy/all_proxy）或私有文件 ~/.mizar/release-proxy 读取，
仓库内不含任何代理账号密码。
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
CRED = Path.home() / ".git-credentials"
# 代理地址（含账号密码）绝不写进仓库：优先环境变量，其次本地私有文件 ~/.mizar/release-proxy
PROXY_FILE = Path.home() / ".mizar" / "release-proxy"
PROXY_ENVS = ("MIZAR_PROXY", "https_proxy", "HTTPS_PROXY", "all_proxy", "ALL_PROXY")
DEFAULT_ASSETS = [
    "mizar-linux-amd64.xz",
    "mizar-linux-arm64.xz",
    "mizar-windows-amd64.exe.xz",
    "mizar-win7.exe.xz",
]


def load_proxy():
    """读取代理地址：环境变量 > ~/.mizar/release-proxy 文件，均可为空（直连）。"""
    for k in PROXY_ENVS:
        v = os.environ.get(k)
        if v:
            return v.strip()
    if PROXY_FILE.is_file():
        return PROXY_FILE.read_text(encoding="utf-8").strip()
    return ""


def session():
    m = re.search(r"https://([^:]+):([^@]+)@github\.com", CRED.read_text())
    if not m:
        sys.exit("在 ~/.git-credentials 中找不到 github.com 凭据")
    user, token = urllib.parse.unquote(m.group(1)), urllib.parse.unquote(m.group(2))
    s = requests.Session()
    proxy = load_proxy()
    if proxy:
        s.proxies.update({"https": proxy, "http": proxy})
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
    # 注意：GitHub 大文件上传经 socks5 代理容易「写超时」，但服务端其实已收到完整资产，
    # 只是状态停在 starter（不出现在 Release 资产列表）。所以：
    # 1) 先查资产列表，同名且 state=uploaded 才跳过；starter 的同名 asset 先删掉重传。
    # 2) 超时后不急着重试，先查列表里是否有同名 starter——有就 PATCH state=uploaded 收尾。
    # 3) 上传/补丁都带较长读超时，失败重试 3 次。
    def list_assets():
        rr = s.get(f"{API}/releases/{release_id}/assets", timeout=30)
        rr.raise_for_status()
        return rr.json()

    def finalize(aid):
        rr = s.patch(
            f"{API}/releases/assets/{aid}",
            json={"state": "uploaded"},
            timeout=30,
        )
        if rr.ok:
            print(f"  + {name} 上传成功 (id={aid}, {path.stat().st_size} bytes)", flush=True)
            return True
        print(f"  ! {name} finalize 失败: {rr.status_code} {rr.text[:200]}", flush=True)
        return False

    for a in list_assets():
        if a["name"] != name:
            continue
        if a.get("state") == "uploaded":
            print(f"  = {name} 已存在 (id={a['id']}), 跳过", flush=True)
            return
        # starter：可能是上次超时留下的完整但未 finalize 的资产
        if finalize(a["id"]):
            return
        s.delete(f"{API}/releases/assets/{a['id']}", timeout=30)

    last = None
    for attempt in range(3):
        try:
            with path.open("rb") as f:
                r = s.post(
                    f"https://uploads.github.com/repos/{REPO}/releases/{release_id}/assets",
                    params={"name": name},
                    headers={"Content-Type": "application/octet-stream"},
                    data=f,
                    timeout=(30, 180),
                )
            if r.ok:
                state = r.json().get("state")
                if state == "uploaded":
                    print(f"  + {name} 上传成功 ({path.stat().st_size} bytes)", flush=True)
                    return
                if finalize(r.json()["id"]):
                    return
            else:
                print(f"  ! {name} 上传失败: {r.status_code} {r.text[:200]}", flush=True)
                if r.status_code < 500:
                    sys.exit(1)
                last = f"HTTP {r.status_code}"
        except Exception as e:  # 网络抖动 / 代理写超时
            last = repr(e)
            print(f"  ~ {name} 第 {attempt+1} 次异常: {last}", flush=True)
        # 关键：写超时往往只是响应没回来，检查是否已生成 starter 资产
        for a in list_assets():
            if a["name"] == name and finalize(a["id"]):
                return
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
