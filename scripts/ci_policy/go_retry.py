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
    from arch_lint_changes import comparison_tree
    from change_report import Scope, resolve
    from ci_policy.impact import ROOT, change

    affected = change()
    scope = Scope(affected["base"], "hosted change base", affected["paths"]) if affected["base"] else resolve(ROOT)
    if scope is None:
        return
    module_path = module_root.resolve().relative_to(ROOT.resolve())
    lockfiles = {str(module_path / name) for name in ("go.mod", "go.sum")}
    if not any(
        path in lockfiles or (path.startswith("third_party/") and Path(path).name in {"go.mod", "go.sum"})
        for path in scope.paths
    ):
        return

    # Architecture lint runs offline and loads both revisions' module graphs.
    with tempfile.TemporaryDirectory(prefix="go-comparison-base-") as temporary:
        with comparison_tree(ROOT, scope.base, Path(temporary)) as base_tree:
            run_go(["go", "mod", "download"], cwd=base_tree / module_path)


def download_external_tests(module_root):
    from ci_policy.hosted_plan import lanes

    packages = sorted({argument for lane in lanes().values() if lane["targets"] == ["test:digest"]
                       for argument in lane.get("arguments", ()) if not argument.startswith((".", "-"))})
    # `go mod download` skips modules that only a dependency's own tests import.
    if packages:
        run_go(["go", "list", "-deps", "-test", "-f", "{{with .Error}}{{.Err}}{{end}}", *packages], cwd=module_root)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("module_root", type=Path)
    parser.add_argument("--comparison-base", action="store_true")
    parser.add_argument("--external-tests", action="store_true")
    args = parser.parse_args()
    if args.comparison_base:
        download_comparison_base(args.module_root)
    elif args.external_tests:
        download_external_tests(args.module_root)
    else:
        run_go(["go", "mod", "download"], cwd=args.module_root)


if __name__ == "__main__":
    main()
