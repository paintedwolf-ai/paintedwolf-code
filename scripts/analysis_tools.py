"""Install pinned tools, each at a path that names its version and toolchain.

Checkouts share one tool directory, so a tool built from one checkout's pins must
never take the place of a tool another checkout is running.
"""

import argparse
import os
from pathlib import Path
import re
import subprocess
import tempfile

from artifact_paths import bin_dir

ROOT = Path(__file__).resolve().parent.parent
TOOLS = {
    "task": ("scripts/task.sh", "TASK_VERSION", "github.com/go-task/task/v3/cmd/task", "github.com/go-task/task/v3"),
    "golangci-lint": ("scripts/lint-go.sh", "GOLANGCI_VERSION", "github.com/golangci/golangci-lint/v2/cmd/golangci-lint", "github.com/golangci/golangci-lint/v2"),
    "deadcode": ("scripts/deadcode-check.sh", "DEADCODE_VERSION", "golang.org/x/tools/cmd/deadcode", "golang.org/x/tools"),
    "govulncheck": ("scripts/govulncheck-gate.py", "GOVULNCHECK_VERSION", "golang.org/x/vuln/cmd/govulncheck", "golang.org/x/vuln"),
    "actionlint": ("scripts/workflow_lint/__init__.py", "ACTIONLINT_VERSION", "github.com/rhysd/actionlint/cmd/actionlint", "github.com/rhysd/actionlint"),
    "sqlc": ("scripts/sqlc-version.sh", "SQLC_VERSION", "github.com/sqlc-dev/sqlc/cmd/sqlc", "github.com/sqlc-dev/sqlc"),
    "oasdiff": ("scripts/diff-openapi.sh", "OASDIFF_VERSION", "github.com/oasdiff/oasdiff", "github.com/oasdiff/oasdiff"),
    "go-licenses": ("scripts/licenses-notices.sh", "GO_LICENSES_VERSION", "github.com/google/go-licenses/v2", "github.com/google/go-licenses/v2"),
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


def identity(name, root=ROOT, compiler=None):
    """Everything that decides which build of a tool a checkout gets."""
    parts = [f"{name}-{pin(name, root)[2]}"]
    parts.extend(f"{module.replace('/', '_')}-{version}"
                 for module, version in BUILD_REQUIREMENTS.get(name, {}).items())
    return "-".join([*parts, compiler or toolchain(root)])


def path(name, root=ROOT, directory=None, compiler=None):
    return (directory or bin_dir(root)) / "tools" / identity(name, root, compiler) / name


def ensure(name, root=ROOT, directory=None, compiler=None):
    compiler = compiler or toolchain(root)
    package, module, version = pin(name, root)
    binary = path(name, root, directory, compiler)
    requirements = BUILD_REQUIREMENTS.get(name, {})
    if matches(binary, module, version, compiler, requirements):
        return binary
    from ci_policy.go_retry import run_go

    directory = binary.parent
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
    parser.add_argument("command", choices=["ensure", "key", "path"])
    parser.add_argument("tools", choices=[*TOOLS, *SETS])
    args = parser.parse_args()
    names = SETS.get(args.tools, [args.tools])
    if args.command == "key":
        print("-".join(identity(name) for name in names))
    elif args.command == "path":
        for name in names:
            print(path(name))
    else:
        for name in names:
            ensure(name)


if __name__ == "__main__":
    main()
