#!/usr/bin/env python3
"""自动递增并同步项目版本号，以及在 Git pre-commit 中自动重编 zhenguojian-web.exe。"""

from __future__ import annotations

import argparse
import os
import re
import shutil
import subprocess
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
VERSION_RE = re.compile(r"^(\d+)\.(\d+)\.(\d+)\+(\d+)$")

# 触发自动升级版本号与重编 exe 的代码路径前缀/文件名
CODE_PREFIXES = ("core/", "web/", "bin/")
CODE_FILES = {"go.mod", "go.sum"}


def run_git(*args: str, check: bool = True) -> subprocess.CompletedProcess[str]:
    return subprocess.run(
        ["git", *args],
        cwd=ROOT,
        text=True,
        encoding="utf-8",
        errors="replace",
        capture_output=True,
        check=check,
    )


def parse_version(raw: str) -> tuple[int, int, int, int]:
    match = VERSION_RE.match(raw.strip())
    if not match:
        raise ValueError(f"无效版本号格式 {raw!r}，期望格式为 x.y.z+build")
    return tuple(int(part) for part in match.groups())  # type: ignore[return-value]


def read_current_version() -> str:
    return (ROOT / "VERSION").read_text(encoding="utf-8").strip()


def next_patch_version(current: str) -> str:
    major, minor, patch, build = parse_version(current)
    return f"{major}.{minor}.{patch + 1}+{build + 1}"


def replace_in_file(path: Path, pattern: str, replacement: str) -> bool:
    if not path.is_file():
        return False
    original = path.read_text(encoding="utf-8")
    updated, count = re.subn(pattern, replacement, original, count=1, flags=re.MULTILINE)
    if count == 0 or updated == original:
        return False
    path.write_text(updated, encoding="utf-8", newline="")
    return True


def sync_version_files(new_version: str) -> list[str]:
    parse_version(new_version)
    changed: list[str] = []

    version_file = ROOT / "VERSION"
    if version_file.read_text(encoding="utf-8").strip() != new_version:
        version_file.write_text(new_version + "\n", encoding="utf-8", newline="\n")
        changed.append("VERSION")

    if replace_in_file(
        ROOT / "web" / "main.go",
        r'^var appVersion = "[^"]+"',
        f'var appVersion = "{new_version}"',
    ):
        changed.append("web/main.go")

    if replace_in_file(
        ROOT / "重新编译并启动.bat",
        r'^set "APP_VER=[^"]+"',
        f'set "APP_VER={new_version}"',
    ):
        changed.append("重新编译并启动.bat")

    if replace_in_file(
        ROOT / "scripts" / "build.py",
        r"^    return '\d+\.\d+\.\d+\+\d+'",
        f"    return '{new_version}'",
    ):
        changed.append("scripts/build.py")

    return changed


def rebuild_windows_exe(version: str) -> bool:
    if os.environ.get("SKIP_EXE_BUILD", "").strip().lower() in {"1", "true", "yes"}:
        print("[version-bump] SKIP_EXE_BUILD=1，已跳过重编 zhenguojian-web.exe", flush=True)
        return False
    go = shutil.which("go")
    if not go:
        print("[version-bump] 警告：未找到 go，跳过自动重编 zhenguojian-web.exe", file=sys.stderr)
        return False
    env = os.environ.copy()
    env["CGO_ENABLED"] = "0"
    env.setdefault("GOPROXY", "https://goproxy.cn,direct")
    ldflags = f"-s -w -X main.appVersion={version}"
    exe_path = ROOT / "zhenguojian-web.exe"
    print(f"[version-bump] 正在重编 zhenguojian-web.exe ({version})...", flush=True)
    result = subprocess.run(
        [go, "build", "-trimpath", f"-ldflags={ldflags}", "-o", str(exe_path), "./web"],
        cwd=ROOT,
        env=env,
    )
    if result.returncode != 0:
        raise RuntimeError(f"编译 zhenguojian-web.exe 失败（退出码 {result.returncode}）")
    # 清理 Windows 下可能残留的备份文件
    backup = ROOT / "zhenguojian-web.exe~"
    if backup.exists():
        try:
            backup.unlink()
        except OSError:
            pass
    return True


def git_in_special_state() -> bool:
    git_dir_proc = run_git("rev-parse", "--git-dir", check=False)
    if git_dir_proc.returncode != 0:
        return True
    git_dir = Path(git_dir_proc.stdout.strip())
    if not git_dir.is_absolute():
        git_dir = (ROOT / git_dir).resolve()
    markers = ("MERGE_HEAD", "REBASE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "rebase-merge", "rebase-apply")
    return any((git_dir / name).exists() for name in markers)


def staged_paths() -> list[str]:
    proc = run_git("diff", "--cached", "--name-only", "--diff-filter=ACMRD", check=False)
    if proc.returncode != 0:
        return []
    return [line.strip().replace("\\", "/") for line in proc.stdout.splitlines() if line.strip()]


def has_code_changes(paths: list[str]) -> bool:
    for path in paths:
        if path in CODE_FILES or path.startswith(CODE_PREFIXES):
            return True
    return False


def pre_commit(dry_run: bool = False) -> int:
    if os.environ.get("SKIP_VERSION_BUMP", "").strip().lower() in {"1", "true", "yes"}:
        return 0
    if git_in_special_state():
        return 0

    staged = staged_paths()
    if not staged or not has_code_changes(staged):
        return 0

    current = read_current_version()
    if "VERSION" in staged:
        # 用户已手动修改 VERSION，不再自动递增，避免重复升级
        print(f"[version-bump] 检测到 VERSION 已手动暂存（{current}），跳过自动递增。", flush=True)
        return 0

    new_version = next_patch_version(current)
    print(f"[version-bump] 检测到代码变更，自动升级版本号：{current} -> {new_version}", flush=True)
    if dry_run:
        return 0

    changed = sync_version_files(new_version)
    if rebuild_windows_exe(new_version):
        changed.append("zhenguojian-web.exe")

    if changed:
        run_git("add", "--", *changed)
    print(f"[version-bump] 已自动同步并暂存：{', '.join(changed)}", flush=True)
    return 0


def main() -> int:
    parser = argparse.ArgumentParser(description="真果鉴网页版版本号自动递增与同步工具")
    parser.add_argument("--pre-commit", action="store_true", help="作为 Git pre-commit 钩子运行")
    parser.add_argument("--dry-run", action="store_true", help="仅模拟打印，不修改文件")
    parser.add_argument("--bump", action="store_true", help="手动将 patch 和 build 各 +1 并同步文件")
    parser.add_argument("--set", dest="set_version", help="手动指定新版本号（格式 x.y.z+build）")
    parser.add_argument("--rebuild", action="store_true", help="同步版本后同时重编 zhenguojian-web.exe")
    args = parser.parse_args()

    try:
        if args.pre_commit:
            return pre_commit(dry_run=args.dry_run)

        current = read_current_version()
        if args.set_version:
            target = args.set_version.strip()
            parse_version(target)
        elif args.bump:
            target = next_patch_version(current)
        else:
            print(current)
            return 0

        print(f"{current} -> {target}")
        if args.dry_run:
            return 0
        changed = sync_version_files(target)
        if args.rebuild:
            if rebuild_windows_exe(target):
                changed.append("zhenguojian-web.exe")
        print(f"Updated: {', '.join(changed)}")
        return 0
    except Exception as exc:
        print(f"[version-bump] 错误：{exc}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    raise SystemExit(main())
