"""Install pinned Go tools and validate cached binaries against their build metadata."""

import argparse
import os
from pathlib import Path
import re
import subprocess
import tempfile

from artifact_paths import bin_dir
from ci_policy.go_retry import run_go

ROOT = Path(__file__).resolve().parent.parent
TOOLS = {
    "task": ("scripts/task.sh", "TASK_VERSION", "github.com/go-task/task/v3/cmd/task", "github.com/go-task/task/v3"),
    "golangci-lint": ("scripts/lint-go.sh", "GOLANGCI_VERSION", "github.com/golangci/golangci-lint/v2/cmd/golangci-lint", "github.com/golangci/golangci-lint/v2"),
    "deadcode": ("scripts/deadcode-check.sh", "DEADCODE_VERSION", "golang.org/x/tools/cmd/deadcode", "golang.org/x/tools"),
    "govulncheck": ("scripts/govulncheck-gate.py", "GOVULNCHECK_VERSION", "golang.org/x/vuln/cmd/govulncheck", "golang.org/x/vuln"),
    "actionlint": ("scripts/workflow_lint/__init__.py", "ACTIONLINT_VERSION", "github.com/rhysd/actionlint/cmd/actionlint", "github.com/rhysd/actionlint"),
    "sqlc": ("scripts/sqlc-version.sh", "SQLC_VERSION", "github.com/sqlc-dev/sqlc/cmd/sqlc", "github.com/sqlc-dev/sqlc"),
}
SETS = {
    "base": ["task", "sqlc"],
    "lint": ["golangci-lint", "deadcode", "actionlint"],
    "vulnerabilities": ["govulncheck"],
    "all": ["task", "sqlc", "golangci-lint", "deadcode", "actionlint", "govulncheck"],
}


# Go 1.27.4 needs the newer export-data reader. Keep the linter release and
# its configured analyzers while selecting the compatible Go analysis library.
BUILD_REQUIREMENTS = {"golangci-lint": {"golang.org/x/tools": "v0.53.0"}}


def pin(name, root=ROOT):
    source, variable, package, module = TOOLS[name]
    versions = re.findall(rf'^{variable}\s*=\s*"(v\d+\.\d+\.\d+)"$', (root / source).read_text(), re.M)
    if len(versions) != 1:
        raise ValueError(f"{source} must declare one {variable} version")
    return package, module, versions[0]


def toolchain(root=ROOT):
    versions = re.findall(r"^go (\d+\.\d+(?:\.\d+)?)$", (root / "lycaon/go.mod").read_text(), re.M)
    if len(versions) != 1:
        raise ValueError("lycaon/go.mod must declare one Go toolchain")
    return "go" + versions[0]


def toolchain_env(root=ROOT, base_env=None):
    """Process environment with GOTOOLCHAIN pinned to lycaon/go.mod and its GOROOT/bin first on PATH."""
    compiler = toolchain(root)
    env = dict(os.environ if base_env is None else base_env)
    env["GOTOOLCHAIN"] = compiler
    result = subprocess.run(
        ["go", "env", "GOROOT"],
        cwd=Path(root) / "lycaon",
        env=env,
        capture_output=True,
        text=True,
        check=True,
    )
    goroot = result.stdout.strip()
    if not goroot:
        raise ValueError(f"go env GOROOT returned empty path for {compiler}")
    env["GOROOT"] = goroot
    go_bin = str(Path(goroot) / "bin")
    current_path = env.get("PATH", "")
    path_entries = [entry for entry in current_path.split(os.pathsep) if entry] if current_path else []
    if not path_entries or path_entries[0] != go_bin:
        env["PATH"] = os.pathsep.join([go_bin, *path_entries])
    return env


def matches(binary, module, version, compiler, requirements=None):
    if not binary.is_file() or not os.access(binary, os.X_OK):
        return False
    result = subprocess.run(["go", "version", "-m", str(binary)], capture_output=True, text=True, check=False)
    lines = result.stdout.splitlines()
    if result.returncode or not lines or lines[0].rsplit(": ", 1)[-1] != compiler:
        return False
    modules = {tuple(line.split()[:3]) for line in lines[1:]}
    return ("mod", module, version) in modules and all(
        ("dep", name, version) in modules for name, version in (requirements or {}).items()
    )


def ensure(name, root=ROOT, directory=None, compiler=None):
    directory = directory or bin_dir(root)
    compiler = compiler or toolchain(root)
    package, module, version = pin(name, root)
    binary = directory / name
    requirements = BUILD_REQUIREMENTS.get(name, {})
    if matches(binary, module, version, compiler, requirements):
        return binary
    directory.mkdir(parents=True, exist_ok=True)
    print(f"Installing {name} {version} with {compiler}", flush=True)
    with tempfile.TemporaryDirectory(prefix=f".{name}-", dir=directory) as temporary:
        env = {**os.environ, "GOTOOLCHAIN": compiler, "GOBIN": temporary}
        build_dir = Path(temporary)
        if requirements:
            modules = {module: version, **requirements}
            dependencies = "".join(f"require {path} {required_version}\n"
                                   for path, required_version in modules.items())
            (build_dir / "go.mod").write_text(
                f"module paintedwolf.local/analysis-build\n\ngo {compiler.removeprefix('go')}\n\n{dependencies}"
            )
            # A scratch module selects dependencies without changing the product module.
            run_go(["go", "install", "-mod=mod", package], cwd=build_dir, env={**env, "GOWORK": "off"})
        else:
            run_go(["go", "install", f"{package}@{version}"], cwd=root / "lycaon", env=env)
        built = build_dir / name
        if not matches(built, module, version, compiler, requirements):
            raise ValueError(f"{name} did not produce the declared toolchain and module versions")
        os.replace(built, binary)
    return binary


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("command", choices=["ensure", "key", "toolchain", "goroot-bin"])
    parser.add_argument("tools", nargs="?", choices=[*TOOLS, *SETS])
    args = parser.parse_args()
    if args.command == "toolchain":
        print(toolchain())
        return
    if args.command == "goroot-bin":
        env = toolchain_env()
        print(env["PATH"].split(os.pathsep)[0])
        return
    if not args.tools:
        parser.error(f"{args.command} requires a tool or tool set")
    names = SETS.get(args.tools, [args.tools])
    if args.command == "key":
        parts = [toolchain()]
        for name in names:
            parts.append(f"{name}-{pin(name)[2]}")
            parts.extend(f"{module.replace('/', '_')}-{version}"
                         for module, version in BUILD_REQUIREMENTS.get(name, {}).items())
        print("-".join(parts))
    else:
        for name in names:
            ensure(name)


if __name__ == "__main__":
    main()
