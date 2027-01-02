"""Structural defects a change adds or makes.

arch-lint (lycaon/cmd/arch-lint) reports code no shipped program reaches,
context keys nothing sets, tables nothing reads, forwarders, dropped fields,
test-support imports, and unreferenced commands and scripts; knip reports Den
files, exports and types production code never uses. Each finding is keyed by
symbol, never by line. This runs arch-lint on the working tree and on the change base and
fails on findings the base does not have, so deleting a function's last caller
fails as surely as adding a dead function. unparam reports unused parameters
on changed lines. `--den` judges only Den's knip report, so it runs where Den's
dependencies are installed; without it the Go and cross-language checks run.
`--all` lists every finding at the working tree instead.

Policy, including the test-support package rule, is scripts/arch-lint-policy.json.
"""

import argparse
from contextlib import contextmanager, nullcontext
import json
import os
from pathlib import Path
import shutil
import signal
import subprocess
import sys
import tempfile

import analysis_tools
from artifact_paths import bin_dir
import change_report
from change_report import Finding
from verification_lifecycle.go_flags import cgo_analysis_environment

ROOT = Path(__file__).resolve().parent.parent
POLICY = ROOT / "scripts" / "arch-lint-policy.json"
TITLE = "arch-lint"
NOTICE_KINDS = frozenset({"retained-compatibility-fact"})


def tool_error(name, result):
    """How a tool ended and what it said; a killed tool says nothing itself."""
    code = result.returncode
    ended = f"exit status {code}" if code >= 0 else f"killed by signal {-code} ({signal.strsignal(-code)})"
    said = result.stderr.strip()
    return RuntimeError(f"{name}: {ended}" + (f": {said}" if said else ""))


def run(args, cwd=None, env=None):
    result = subprocess.run(args, cwd=cwd, env=env, capture_output=True, text=True)
    if result.returncode != 0:
        raise tool_error(" ".join(map(str, args)), result)
    return result.stdout


def build(root, out_dir, env=None):
    """Build arch-lint from the working tree once; the same binary judges both trees."""
    out_dir.mkdir(parents=True, exist_ok=True)
    binary = out_dir / "arch-lint"
    go_env = analysis_tools.toolchain_env(root) if env is None else env
    run(["go", "build", "-o", str(binary), "./cmd/arch-lint"], cwd=root / "lycaon", env=go_env)
    return binary


def knip(tree, policy):
    """Den's unused files, exports and types under knip's production mode."""
    den = policy["den"]
    head_den = ROOT / den["dir"]
    den_dir = tree / den["dir"]
    modules = den_dir / "node_modules"
    if tree != ROOT:
        # Knip loads build configs, so each tree needs the dependencies its configs import.
        if not modules.exists():
            if (den_dir / "bun.lock").read_bytes() == (head_den / "bun.lock").read_bytes():
                modules.symlink_to(head_den / "node_modules", target_is_directory=True)
            else:
                run(["bun", "install", "--frozen-lockfile"], cwd=den_dir)
        config = head_den / "knip.json"
        if config.exists():
            shutil.copyfile(config, den_dir / "knip.json")
    # Keep the analyzer and its policy identical across the comparison.
    launcher, program, *options = den["command"]
    command = [launcher, str(head_den / program), *options]
    # Node can cut piped output short when it exits; a file receives all of it.
    with tempfile.TemporaryFile(mode="w+") as out:
        result = subprocess.run(command, cwd=den_dir, stdout=out, stderr=subprocess.PIPE, text=True)
        if result.returncode != 0:
            raise tool_error("knip", result)
        out.seek(0)
        report = json.loads(out.read() or "{}")
    found = {}
    for issue in report.get("issues") or []:
        if issue.get("files"):
            path = issue["file"]
            found[("unused-file", path)] = {"kind": "unused-file", "key": path, "pos": f"{den['dir']}/{path}",
                                            "message": f"{path} is not imported by Den production code"}
        for kind in ("exports", "types"):
            for item in issue.get(kind) or []:
                key = f"{issue['file']}:{item['name']}"
                label = "unused-export" if kind == "exports" else "unused-type"
                found[(label, key)] = {"kind": label, "key": key,
                                       "pos": f"{den['dir']}/{issue['file']}:{item.get('line', 0)}",
                                       "message": f"{item['name']} in {issue['file']} is not used by Den production code"}
    return found


def product_flags(policy, tree):
    """Reach also judges what the product emits and reads when the policy names the product."""
    reach = policy["reach"]
    if "product" not in reach:
        return []
    flags = ["-product", ",".join(reach["product"])]
    if reach.get("config_fields"):
        flags.append("-config-fields")
    if "emitters" in policy:
        flags += ["-emitters", json.dumps(policy["emitters"]), "-repo", tree]
    return flags


def target_goos(reach, host=sys.platform):
    """The platforms this host can type-check; cgo-only packages stop a cross-platform load."""
    if host not in reach["goos"]:
        raise RuntimeError(f"arch-lint policy names no target platforms for host {host}")
    return reach["goos"][host]


def unloaded_goos(reach, host=sys.platform):
    """The supported platforms this host cannot type-check."""
    supported = {goos for targets in reach["goos"].values() for goos in targets}
    return sorted(supported - set(target_goos(reach, host)))


def identity_flags(vet):
    """The identity fields whose constants only their owner package may declare."""
    identity = vet.get("identity")
    if not identity:
        return []
    return ["-identity-fields", ",".join(identity["fields"]), "-identity-owner", identity["owner"]]


def checks(binary, tree, policy, go=True, den=False, refs=True, env=None):
    """Every arch-lint check over one tree, as (kind, key) → finding. Without go,
    the Go checks are skipped; without refs, the cross-language references are;
    with den, knip runs over Den."""
    go_dir = tree / "lycaon"
    support = ",".join(policy["test_support"])
    reach = policy["reach"]
    go_env = analysis_tools.toolchain_env(tree) if go and env is None else env
    go_commands = [
        [binary, "reach", "-dir", go_dir, "-goos", ",".join(target_goos(reach)),
         "-unloaded-goos", ",".join(unloaded_goos(reach)), "-report", reach["report"],
         "-skip", support, "-schema", go_dir / reach["schema"],
         "-queried", ",".join(reach.get("queried_schemas", [])), "-scope", ",".join(reach.get("scope", [])),
         *product_flags(policy, tree), *reach["roots"]],
        [binary, "vet", "-dir", go_dir, "-test-support", support, *identity_flags(policy["vet"]),
         *policy["vet"]["packages"]],
    ]
    found = {}
    with tempfile.NamedTemporaryFile("w", suffix=".index") as index:
        index.write(run(["git", "-C", str(tree), "ls-files", "-s", "-z"]))
        index.flush()
        if go:
            go_env = cgo_analysis_environment(go_env, go_dir)
            for command in go_commands:
                for finding in json.loads(run([str(part) for part in command], env=go_env) or "null") or []:
                    found[(finding["kind"], finding["key"])] = finding
        if refs:
            command = [binary, "refs", "-root", tree, "-index", index.name]
            for finding in json.loads(run([str(part) for part in command]) or "null") or []:
                found[(finding["kind"], finding["key"])] = finding
    if den:
        found.update(knip(tree, policy))
    return found


@contextmanager
def comparison_tree(root, base, work):
    tree = work / "base"
    run(["git", "-C", str(root), "worktree", "add", "-q", "--force", "--detach", str(tree), base])
    try:
        yield tree
    finally:
        run(["git", "-C", str(root), "worktree", "remove", "--force", str(tree)])


def base_checks(root, base, binary, policy, work, go=True, den=False, refs=True, env=None):
    """Findings at the change base, judged by the same binary and policy in a private worktree."""
    with comparison_tree(root, base, work) as tree:
        return checks(binary, tree, policy, go, den, refs, env=env)


def prepare_den_dependencies(root, policy, work):
    """Warm Bun's cache for the exact Den comparison before the lane goes offline."""
    scope = None
    if os.environ.get("PW_CI_AFFECTED") == "1":
        from ci_policy.impact import change

        affected = change()
        if affected["base"]:
            scope = change_report.Scope(affected["base"], "hosted change base", affected["paths"])
    scope = scope or change_report.resolve(root)
    if scope is None:
        raise RuntimeError("no main branch to measure the change against; set PW_CHANGE_BASE")
    directory = policy["den"]["dir"]
    if not scope.touches([directory]):
        return
    with comparison_tree(root, scope.base, work) as tree:
        den_dir = tree / directory
        if (den_dir / "bun.lock").read_bytes() == (root / directory / "bun.lock").read_bytes():
            return
        run(["bun", "install", "--frozen-lockfile", "--ignore-scripts"], cwd=den_dir)
        print(f"Cached Den dependencies for comparison {scope.base}")


def golangci_lint(root):
    run([sys.executable, str(root / "scripts" / "analysis_tools.py"), "ensure", "golangci-lint"])
    return bin_dir(root) / "golangci-lint"


def changed_go_packages(root, paths):
    """Package directories under lycaon/ holding a changed non-test Go file."""
    dirs = set()
    for path in paths:
        if path.startswith("lycaon/") and path.endswith(".go") and not path.endswith("_test.go") \
                and "/testdata/" not in path:
            dirs.add("./" + str(Path(path).parent.relative_to("lycaon")))
    return sorted(d for d in dirs if (root / "lycaon" / d).is_dir())


def host_packages(root, dirs, goos=None, env=None):
    """The package directories with Go files for this host's build; unparam type-checks only those."""
    if not dirs:
        return []
    base = analysis_tools.toolchain_env(root) if env is None else env
    run_env = {**base, **({"GOOS": goos} if goos else {})}
    result = subprocess.run(["go", "list", "-e", "-f", "{{if .GoFiles}}{{.Dir}}{{end}}", *dirs],
                            cwd=root / "lycaon", capture_output=True, text=True, env=run_env)
    if result.returncode != 0:
        raise tool_error("go list", result)
    built = {str(Path(line).resolve()) for line in result.stdout.split()}
    return [d for d in dirs if str((root / "lycaon" / d).resolve()) in built]


def unparam(root, base, linter, packages, env=None):
    """Unused parameters golangci-lint's unparam finds on lines the change touched."""
    if not packages:
        return []
    run_env = analysis_tools.toolchain_env(root) if env is None else env
    run_env = cgo_analysis_environment(run_env, root / "lycaon")
    result = subprocess.run(
        [str(linter), "run", "--concurrency", os.environ.get("GOMAXPROCS", "0"), "--no-config", "--default=none", "--enable=unparam", "--tests=false",
         f"--new-from-rev={base}", "--output.json.path=stdout", "--output.text.path=stderr", *packages],
        cwd=root / "lycaon", capture_output=True, text=True, env=run_env)
    if result.returncode not in (0, 1):
        raise tool_error("golangci-lint", result)
    # The JSON report is the first document; golangci-lint may print a summary after it.
    report = json.JSONDecoder().raw_decode(result.stdout.strip() or "{}")[0]
    return [{"kind": "unparam", "key": issue["Text"],
             "pos": f"lycaon/{issue['Pos']['Filename']}:{issue['Pos']['Line']}", "message": issue["Text"]}
            for issue in report.get("Issues") or []]


def to_finding(level, f):
    path, _, line = f["pos"].partition(":")
    line = line.split(":")[0]
    return Finding(level, f["kind"], f["message"], path=path or None, line=int(line) if line.isdigit() else None)


def changes(root, scope, policy, work, binary, linter, env=None):
    """The Go and cross-language findings the change adds."""
    go = scope.touches(["lycaon/"])
    go_env = analysis_tools.toolchain_env(root) if go and env is None else env
    head = checks(binary, root, policy, go, env=go_env)
    base = base_checks(root, scope.base, binary, policy, work, go, env=go_env)
    new = [f for key, f in sorted(head.items()) if key not in base]
    new += unparam(root, scope.base, linter, host_packages(root, changed_go_packages(root, scope.paths), env=go_env),
                   env=go_env)
    findings = [to_finding("notice" if f["kind"] in NOTICE_KINDS else "error", f) for f in new]
    failed = any(f["kind"] not in NOTICE_KINDS for f in new)
    header = f"{scope.describe()}; {len(head)} finding(s) at the working tree, {len(base)} at the base"
    return header, findings, failed


def den_changes(root, scope, policy, work):
    """The knip findings a change to Den adds."""
    if not scope.touches([policy["den"]["dir"] + "/"]):
        return f"{scope.describe()}; no Den change", [], False
    head = checks(None, root, policy, go=False, den=True, refs=False)
    base = base_checks(root, scope.base, None, policy, work, go=False, den=True, refs=False)
    findings = [to_finding("error", f) for key, f in sorted(head.items()) if key not in base]
    header = f"{scope.describe()}; {len(head)} Den finding(s) at the working tree, {len(base)} at the base"
    return header, findings, bool(findings)


def everything(root, policy, binary, env=None):
    go_env = analysis_tools.toolchain_env(root) if env is None else env
    head = checks(binary, root, policy, den=True, env=go_env)
    findings = [to_finding("notice", f) for _, f in sorted(head.items())]
    counts = {}
    for kind, _ in head:
        counts[kind] = counts.get(kind, 0) + 1
    header = "every finding at the working tree: " + ", ".join(f"{k} {n}" for k, n in sorted(counts.items()))
    return header, findings, False


@contextmanager
def module_toolchain(root):
    """Keep go/packages on the module toolchain even when probing with modules off."""
    resolved = analysis_tools.toolchain_env(root)
    previous = {key: os.environ.get(key) for key in ("PATH", "GOROOT", "GOTOOLCHAIN")}
    try:
        os.environ.update(
            PATH=resolved["PATH"],
            GOROOT=resolved["GOROOT"],
            GOTOOLCHAIN=resolved["GOTOOLCHAIN"],
        )
        yield resolved
    finally:
        for key, value in previous.items():
            if value is None:
                os.environ.pop(key, None)
            else:
                os.environ[key] = value


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--all", action="store_true", help="list every finding at the working tree")
    parser.add_argument("--den", action="store_true", help="judge only the knip findings a Den change adds")
    parser.add_argument("--prepare-den-base", action="store_true", help="cache the comparison lockfile before offline Den verification")
    args = parser.parse_args(argv)
    policy = json.loads(POLICY.read_text())
    # Each run builds its binary and judges its base in its own directory.
    den_only = args.prepare_den_base or (args.den and not args.all)
    toolchain = nullcontext() if den_only else module_toolchain(ROOT)
    with toolchain as go_env, tempfile.TemporaryDirectory(prefix="arch-lint-") as directory:
        work = Path(directory)
        if args.prepare_den_base:
            prepare_den_dependencies(ROOT, policy, work)
            return 0
        if args.all:
            header, findings, failed = everything(ROOT, policy, build(ROOT, work, env=go_env), env=go_env)
        else:
            scope = change_report.resolve(ROOT)
            if scope is None:
                raise RuntimeError("no main branch to measure the change against; set PW_CHANGE_BASE")
            if args.den:
                header, findings, failed = den_changes(ROOT, scope, policy, work)
            else:
                header, findings, failed = changes(ROOT, scope, policy, work, build(ROOT, work, env=go_env),
                                                   golangci_lint(ROOT), env=go_env)
    change_report.emit(ROOT, TITLE, header, findings, failed)
    return 1 if failed else 0


if __name__ == "__main__":
    sys.exit(main())
