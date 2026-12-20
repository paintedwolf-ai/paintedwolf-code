"""Verify required per-worktree staged inputs before admission and inside snapshots."""

import os
from pathlib import Path
import subprocess

from verification_plan import (
    NETWORK_ENV,
    catalog,
    matching_consumers,
    needs_declared_input,
    resolve_target_scope,
)

GITENGINE_REPAIR = "./task gitengine:fetch"
NODE_MODULES_REPAIR = "./task setup-dev -- --frontend"
SHELL_RESOURCES_REPAIR = "./task setup-dev -- --shell-resources"
PROBE_TIMEOUT_SECONDS = 10


def _offline_env(extra=None):
    env = {key: value for key, value in os.environ.items() if key not in NETWORK_ENV}
    env["GIT_TERMINAL_PROMPT"] = "0"
    env["GIT_CONFIG_NOSYSTEM"] = "1"
    env["GIT_CONFIG_GLOBAL"] = os.devnull
    if extra:
        env.update(extra)
    return env


def _run_probe(command, cwd=None, extra_env=None):
    try:
        return subprocess.run(
            command,
            cwd=cwd,
            env=_offline_env(extra_env),
            stdin=subprocess.DEVNULL,
            capture_output=True,
            text=True,
            timeout=PROBE_TIMEOUT_SECONDS,
        )
    except (OSError, subprocess.TimeoutExpired) as error:
        return error


def check_gitengine(root):
    """Verify staged bundled Git and Git LFS via the canonical pin/platform verifier."""
    root = Path(root)
    verifier = root / "scripts" / "gitengine-fetch.sh"
    pin = root / "lycaon" / "config" / "gitengine" / "pin.yaml"
    dest = root / "lycaon-den" / "src-tauri" / "engine-root" / "gitengine"
    if not verifier.is_file():
        return f"bundled Git verifier scripts/gitengine-fetch.sh is missing; run {GITENGINE_REPAIR}"
    if not pin.is_file():
        return f"bundled Git pin manifest lycaon/config/gitengine/pin.yaml is missing; run {GITENGINE_REPAIR}"
    probe = _run_probe(
        ["bash", str(verifier), "--verify"],
        cwd=root,
        extra_env={"GITENGINE_DEST": str(dest), "GITENGINE_PIN": str(pin)},
    )
    if isinstance(probe, Exception):
        return f"bundled Git verification failed ({probe}); run {GITENGINE_REPAIR}"
    if probe.returncode != 0:
        reason = (probe.stderr.strip() or probe.stdout.strip() or f"exit {probe.returncode}").splitlines()[-1]
        return f"bundled Git toolchain at lycaon-den/src-tauri/engine-root/gitengine is unusable ({reason}); run {GITENGINE_REPAIR}"
    return None


def check_node_modules(root, spec, scope):
    """Verify lycaon-den/node_modules satisfies the bins and packages declared by matching consumers."""
    root = Path(root)
    den = root / "lycaon-den"
    modules = den / "node_modules"
    if not modules.is_dir():
        return f"frontend dependencies at lycaon-den/node_modules are missing; run {NODE_MODULES_REPAIR}"
    bins = []
    packages = []
    for _, req in matching_consumers(spec, scope):
        for tool in req.get("bins", []):
            if tool not in bins:
                bins.append(tool)
        for pkg in req.get("packages", []):
            if pkg not in packages:
                packages.append(pkg)
    for pkg in packages:
        pkg_json = modules / Path(pkg) / "package.json"
        if not pkg_json.is_file():
            return f"frontend package lycaon-den/node_modules/{pkg} is missing; run {NODE_MODULES_REPAIR}"
    if bins:
        bin_dir = modules / ".bin"
        if not bin_dir.is_dir():
            return f"frontend dependency binaries at lycaon-den/node_modules/.bin are missing; run {NODE_MODULES_REPAIR}"
        suffix = ".cmd" if os.name == "nt" else ""
        for tool in bins:
            tool_bin = bin_dir / f"{tool}{suffix}"
            if not tool_bin.is_file() or not os.access(tool_bin, os.X_OK):
                return (f"frontend tool lycaon-den/node_modules/.bin/{tool}{suffix} is missing or not executable; "
                        f"run {NODE_MODULES_REPAIR}")
            probe = _run_probe([str(tool_bin), "--version"], cwd=den)
            if isinstance(probe, Exception) or probe.returncode != 0 or not (probe.stdout.strip() or probe.stderr.strip()):
                detail = str(probe) if isinstance(probe, Exception) else f"exit {probe.returncode}"
                return f"frontend tool {tool} in lycaon-den/node_modules/.bin is not usable ({detail}); run {NODE_MODULES_REPAIR}"
    return None


def check_shell_resources(root):
    """Verify staged Tauri shell notices resource is present and non-empty."""
    notices = Path(root) / "lycaon-den" / "src-tauri" / "THIRD-PARTY-NOTICES.md"
    if not notices.is_file() or notices.stat().st_size == 0:
        return (f"shell resource lycaon-den/src-tauri/THIRD-PARTY-NOTICES.md is missing or empty; "
                f"run {SHELL_RESOURCES_REPAIR}")
    return None


def required_worktree_inputs(names, cli=(), data=None):
    """Return `(needed_input_names, resolved_scope)` for a task invocation."""
    data = data if data is not None else catalog()
    resolved_names = list(names) or ["default"]
    cli_args = list(cli)
    invocations = (
        [(resolved_names[0], cli_args)]
        if len(resolved_names) == 1
        else [(name, []) for name in resolved_names]
    )
    scope = resolve_target_scope(invocations, data=data)
    needed = [
        input_name
        for input_name, spec in data.get("worktree_inputs", {}).items()
        if needs_declared_input(spec, scope, data=data)
    ]
    return needed, scope


def _roots_to_check(root):
    """Check the active root and, inside a live snapshot, the original checkout so stale copies cannot mask deletion."""
    roots = [Path(root).resolve()]
    original = os.environ.get("PW_SOURCE_ROOT_ORIGINAL")
    if original:
        orig_path = Path(original).resolve()
        if orig_path not in roots:
            roots.append(orig_path)
    return roots


def verify_worktree_inputs(root, names, cli=(), data=None, context=None):
    """Raise ValueError if any staged worktree input required by the invocation is missing or unusable."""
    data = data if data is not None else catalog()
    needed, scope = required_worktree_inputs(names, cli, data=data)
    if not needed:
        return
    worktree_inputs = data.get("worktree_inputs", {})
    failures = []
    for candidate_root in _roots_to_check(root):
        for input_name in needed:
            spec = worktree_inputs[input_name]
            if input_name == "gitengine":
                failure = check_gitengine(candidate_root)
            elif input_name == "node_modules":
                failure = check_node_modules(candidate_root, spec, scope)
            elif input_name == "shell_resources":
                failure = check_shell_resources(candidate_root)
            else:
                raise ValueError(f"unsupported worktree input declaration: {input_name}")
            if failure and failure not in failures:
                failures.append(failure)
    if failures:
        summary = "; ".join(failures)
        if context:
            raise ValueError(f"required staged input unavailable in {context}: {summary}")
        raise ValueError(f"{summary}. No verification was queued")


def verify_request_inputs(root, request, data=None):
    """Verify staged inputs inside an execution snapshot for one resolved batch request."""
    args = request.get("arguments", [])
    cli = args[args.index("--") + 1:] if "--" in args else []
    verify_worktree_inputs(root, request["plan"]["names"], cli, data=data, context="snapshot")
