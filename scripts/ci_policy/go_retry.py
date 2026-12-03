"""Retry pinned Go input downloads after transient proxy transport failures."""

import argparse
from pathlib import Path
import subprocess
import sys
import tempfile
import time


def run_go(command, *, cwd, env=None, attempts=3, delay_seconds=2):
    if attempts < 1:
        raise ValueError("Go input attempts must be positive")
    for attempt in range(1, attempts + 1):
        try:
            return subprocess.run(command, cwd=cwd, env=env, check=True)
        except subprocess.CalledProcessError:
            if attempt == attempts:
                raise
            print(f"Go input fetch failed; retrying ({attempt}/{attempts})", file=sys.stderr, flush=True)
            time.sleep(delay_seconds)


def download_comparison_base(module_root):
    from ci_policy.impact import ROOT, change

    scope = change()
    module_path = module_root.resolve().relative_to(ROOT.resolve())
    lockfiles = {str(module_path / name) for name in ("go.mod", "go.sum")}
    changed_module_inputs = any(
        path in lockfiles or (path.startswith("third_party/") and Path(path).name in {"go.mod", "go.sum"})
        for path in scope["paths"]
    )
    if not scope["base"] or not changed_module_inputs:
        return

    # Architecture lint runs offline and loads both revisions' module graphs.
    with tempfile.TemporaryDirectory(prefix="go-comparison-base-") as temporary:
        base_tree = Path(temporary) / "base"
        subprocess.run(
            ["git", "worktree", "add", "--quiet", "--detach", str(base_tree), scope["base"]],
            cwd=ROOT,
            check=True,
        )
        try:
            run_go(["go", "mod", "download"], cwd=base_tree / module_path)
        finally:
            subprocess.run(["git", "worktree", "remove", "--force", str(base_tree)], cwd=ROOT, check=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("module_root", type=Path)
    parser.add_argument("--comparison-base", action="store_true")
    args = parser.parse_args()
    if args.comparison_base:
        download_comparison_base(args.module_root)
    else:
        run_go(["go", "mod", "download"], cwd=args.module_root)


if __name__ == "__main__":
    main()
