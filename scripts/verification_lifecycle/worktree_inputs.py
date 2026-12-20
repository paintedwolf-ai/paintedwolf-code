"""Verify required per-worktree staged inputs before admission and inside snapshots."""

import os
from pathlib import Path
import platform
import re
import subprocess
import sys

from verification_plan import NETWORK_ENV, catalog, needs_declared_input, resolve_target_scope

GITENGINE_REPAIR = "./task gitengine:fetch"
NODE_MODULES_REPAIR = "./task setup-dev -- --frontend"
PROBE_TIMEOUT_SECONDS = 10

_NODE_TOOL_BY_TARGET = {
    "den:lint": "eslint",
    "den:lint:full": "eslint",
    "den:test": "vitest",
    "den:test:digest": "vitest",
    "den:coverage:changes": "vitest",
    "den:knip:changes": "knip",
    "den:harness": "playwright",
    "den:harness:test": "playwright",
    "den:harness:canary": "playwright",
    "den:webkit:scroll": "playwright",
    "den:webkit:atspi": "playwright",
    "e2e:den": "playwright",
    "e2e:den:desktop": "playwright",
}


def _offline_env():
    env = {key: value for key, value in os.environ.items() if key not in NETWORK_ENV}
    env["GIT_TERMINAL_PROMPT"] = "0"
    env["GIT_CONFIG_NOSYSTEM"] = "1"
    env["GIT_CONFIG_GLOBAL"] = os.devnull
    return env


def _platform_key():
    machine = platform.machine().lower()
    if sys.platform == "darwin" and machine == "arm64":
        return "darwin-arm64"
    if sys.platform.startswith("linux"):
        if machine in ("x86_64", "amd64"):
            return "linux-amd64"
        if machine in ("aarch64", "arm64"):
            return "linux-arm64"
    if os.name == "nt":
        return "windows-amd64"
    return ""


def _read_gitengine_pin(root):
    """Read platform layout and pinned versions from lycaon/config/gitengine/pin.yaml without PyYAML."""
    defaults = (
        {"git": "cmd/git.exe", "lfs": "mingw64/libexec/git-core/git-lfs.exe",
         "exec_path": "mingw64/libexec/git-core"}
        if os.name == "nt"
        else {"git": "bin/git", "lfs": "bin/git-lfs", "exec_path": "libexec/git-core"}
    )
    pin_path = Path(root) / "lycaon" / "config" / "gitengine" / "pin.yaml"
    if not pin_path.is_file():
        return defaults
    key = _platform_key()
    top = {}
    plat = {}
    in_plat = False
    for raw in pin_path.read_text(encoding="utf-8").splitlines():
        stripped = raw.strip()
        if not stripped or stripped.startswith("#"):
            continue
        if not raw.startswith(" ") and ":" in raw:
            in_plat = False
            name, _, value = raw.partition(":")
            value = value.strip().strip('"')
            if value:
                top[name.strip()] = value
            continue
        if raw.startswith("  ") and not raw.startswith("    ") and raw.rstrip().endswith(":"):
            in_plat = raw.strip()[:-1] == key
            continue
        if in_plat and raw.startswith("    ") and ":" in raw:
            name, _, value = raw.strip().partition(":")
            plat[name.strip()] = value.strip().strip('"')
    return {
        "git": plat.get("git") or defaults["git"],
        "lfs": plat.get("lfs") or defaults["lfs"],
        "exec_path": plat.get("exec_path") or defaults["exec_path"],
        "reported_version": plat.get("reported_version", ""),
        "lfs_version": plat.get("lfs_version") or top.get("lfs_version", ""),
    }


def _run_probe(command, cwd=None):
    try:
        return subprocess.run(
            command,
            cwd=cwd,
            env=_offline_env(),
            stdin=subprocess.DEVNULL,
            capture_output=True,
            text=True,
            timeout=PROBE_TIMEOUT_SECONDS,
        )
    except (OSError, subprocess.TimeoutExpired) as error:
        return error


def check_gitengine(root):
    """Verify staged bundled Git and Git LFS are present and executable locally."""
    root = Path(root)
    base = root / "lycaon-den" / "src-tauri" / "engine-root" / "gitengine"
    if not base.is_dir():
        return f"bundled Git toolchain at lycaon-den/src-tauri/engine-root/gitengine is missing; run {GITENGINE_REPAIR}"
    pin = _read_gitengine_pin(root)
    git_bin = base / Path(pin["git"])
    lfs_bin = base / Path(pin["lfs"])
    exec_dir = base / Path(pin["exec_path"])
    if not git_bin.is_file() or not os.access(git_bin, os.X_OK):
        return (f"bundled Git binary lycaon-den/src-tauri/engine-root/gitengine/{pin['git']} "
                f"is missing or not executable; run {GITENGINE_REPAIR}")
    if not lfs_bin.is_file() or not os.access(lfs_bin, os.X_OK):
        return (f"bundled Git LFS binary lycaon-den/src-tauri/engine-root/gitengine/{pin['lfs']} "
                f"is missing or not executable; run {GITENGINE_REPAIR}")
    if not exec_dir.is_dir():
        return (f"bundled Git exec-path lycaon-den/src-tauri/engine-root/gitengine/{pin['exec_path']} "
                f"is missing; run {GITENGINE_REPAIR}")
    git_probe = _run_probe([str(git_bin), "--version"])
    if isinstance(git_probe, Exception) or git_probe.returncode != 0:
        return f"bundled Git binary is not usable ({git_probe if isinstance(git_probe, Exception) else f'exit {git_probe.returncode}'}); run {GITENGINE_REPAIR}"
    match = re.search(r"git version (\S+)", git_probe.stdout)
    if not match:
        return f"bundled Git binary returned unexpected version output; run {GITENGINE_REPAIR}"
    if pin.get("reported_version") and match.group(1) != pin["reported_version"]:
        return (f"bundled Git version {match.group(1)} does not match pinned {pin['reported_version']}; "
                f"run {GITENGINE_REPAIR}")
    lfs_probe = _run_probe([str(lfs_bin), "version"])
    if isinstance(lfs_probe, Exception) or lfs_probe.returncode != 0:
        return f"bundled Git LFS binary is not usable ({lfs_probe if isinstance(lfs_probe, Exception) else f'exit {lfs_probe.returncode}'}); run {GITENGINE_REPAIR}"
    lfs_match = re.search(r"git-lfs/(\S+)", lfs_probe.stdout)
    if not lfs_match:
        return f"bundled Git LFS binary returned unexpected version output; run {GITENGINE_REPAIR}"
    if pin.get("lfs_version") and lfs_match.group(1) != pin["lfs_version"]:
        return (f"bundled Git LFS version {lfs_match.group(1)} does not match pinned {pin['lfs_version']}; "
                f"run {GITENGINE_REPAIR}")
    return None


def _node_tools_for_scope(stage_names):
    tools = []
    for name in sorted(stage_names):
        tool = _NODE_TOOL_BY_TARGET.get(name)
        if tool and tool not in tools:
            tools.append(tool)
    if not tools or "den:typecheck" in stage_names:
        if "tsc" not in tools:
            tools.insert(0, "tsc")
    return tools


def check_node_modules(root, stage_names=()):
    """Verify lycaon-den/node_modules and its required CLI tools are usable locally."""
    root = Path(root)
    den = root / "lycaon-den"
    modules = den / "node_modules"
    if not modules.is_dir():
        return f"frontend dependencies at lycaon-den/node_modules are missing; run {NODE_MODULES_REPAIR}"
    bin_dir = modules / ".bin"
    if not bin_dir.is_dir():
        return f"frontend dependency binaries at lycaon-den/node_modules/.bin are missing; run {NODE_MODULES_REPAIR}"
    if {"test:runner", "scripts:coverage:changes"} & set(stage_names):
        if not (modules / "yjs" / "package.json").is_file():
            return f"frontend package lycaon-den/node_modules/yjs is missing; run {NODE_MODULES_REPAIR}"
    suffix = ".cmd" if os.name == "nt" else ""
    for tool in _node_tools_for_scope(stage_names):
        tool_bin = bin_dir / f"{tool}{suffix}"
        if not tool_bin.is_file() or not os.access(tool_bin, os.X_OK):
            return (f"frontend tool lycaon-den/node_modules/.bin/{tool}{suffix} is missing or not executable; "
                    f"run {NODE_MODULES_REPAIR}")
        probe = _run_probe([str(tool_bin), "--version"], cwd=den)
        if isinstance(probe, Exception) or probe.returncode != 0 or not (probe.stdout.strip() or probe.stderr.strip()):
            detail = str(probe) if isinstance(probe, Exception) else f"exit {probe.returncode}"
            return f"frontend tool {tool} in lycaon-den/node_modules/.bin is not usable ({detail}); run {NODE_MODULES_REPAIR}"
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
        if needs_declared_input(spec, scope)
    ]
    return needed, scope


def verify_worktree_inputs(root, names, cli=(), data=None, context=None):
    """Raise ValueError if any staged worktree input required by the invocation is missing or unusable."""
    needed, scope = required_worktree_inputs(names, cli, data=data)
    if not needed:
        return
    failures = []
    for input_name in needed:
        if input_name == "gitengine":
            failure = check_gitengine(root)
        elif input_name == "node_modules":
            failure = check_node_modules(root, scope["names"])
        else:
            raise ValueError(f"unsupported worktree input declaration: {input_name}")
        if failure:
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
