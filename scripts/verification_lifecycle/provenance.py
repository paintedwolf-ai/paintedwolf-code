"""Revision-bound provenance facts for verification receipts and local comparison."""

import hashlib
import json
import os
from pathlib import Path
import platform
import re
import shutil
import socket
import stat
import subprocess
import sys
import time

from artifact_paths import artifact_root
from verification_lifecycle.go_flags import go_flags
from verification_lifecycle.worktree_inputs import required_worktree_inputs
from verification_plan import (
    catalog,
    execution_environment,
    flag_tags,
    host_glibc,
    matching_consumers,
)
from verification_resources import capacity, profile, worker_budget

# Positively identified nonsecret, repo-local variables from the catalog's declared environment.
# Any declared variable outside this set is never stored or hashed and marks comparison unverified.
SAFE_COMPARISON_ENV_NAMES = frozenset({
    "PATH", "HOME", "USER", "LOGNAME", "SHELL", "TMPDIR", "TZ", "LANG",
    "COMMAND_MODE", "__CF_USER_TEXT_ENCODING", "CC", "CXX", "SDKROOT",
    "DEVELOPER_DIR", "MACOSX_DEPLOYMENT_TARGET", "CI", "BENCHMARK",
    "RUSTFLAGS", "RUSTDOCFLAGS", "NODE_OPTIONS",
    "GOTOOLCHAIN", "GOPATH", "GOCACHE", "GOMODCACHE", "GOTMPDIR", "GOENV",
    "GOFLAGS", "GOOS", "GOARCH", "GOMAXPROCS", "GO_TEST_P", "GO_TEST_PARALLEL",
    "CGO_ENABLED", "CGO_CFLAGS", "CGO_CPPFLAGS", "CGO_CXXFLAGS", "CGO_FFLAGS", "CGO_LDFLAGS",
    "CARGO_HOME", "CARGO_TARGET_DIR", "RUSTUP_HOME", "RUSTUP_TOOLCHAIN", "RUST_BACKTRACE", "RUST_LOG",
    "BUN_INSTALL",
    "PW_TEST_WORKERS", "PW_TEST_CAPACITY", "PW_TEST_HOST", "PW_GO_SHARD", "PW_CHANGE_BASE",
    "PW_ARTIFACT_ROOT", "PW_TEST_ARTIFACT_ROOT", "PW_LOCK_ROOT", "PW_BIN_DIR", "PW_BUILD_DIR",
    "PW_COMPILER_CACHE_DIR", "PW_HOST_TMPDIR", "PW_TEST_SNAPSHOT_ROOT", "PW_TEST_HOST_PYTHON",
    "PW_VITEST_MAX_WORKERS", "PW_FUZZ_WORKERS",
    "PW_TEST_SNAPSHOT_CAPTURE_ATTEMPTS", "PW_TEST_SNAPSHOT_LOCK_TIMEOUT",
})
SAFE_COMPARISON_ENV_PREFIXES = ("LC_", "XDG_", "FIXTURE_")
HASH_CHUNK_BYTES = 65536


def canonical_digest(value):
    return hashlib.sha256(json.dumps(value, sort_keys=True, separators=(",", ":")).encode("utf-8")).hexdigest()


def request_selection(arguments):
    if not isinstance(arguments, list) or "--" not in arguments:
        return []
    return list(arguments[arguments.index("--") + 1:])


def format_selection(selection):
    return " ".join(selection) if selection else "none"


def completion_notice(receipt, receipt_path):
    names = ", ".join(receipt.get("names") or ["verification"])
    status = receipt.get("status", "unverified")
    commit = receipt.get("source_commit") or "uncaptured"
    tree = receipt.get("source_tree") or "uncaptured"
    selection = format_selection(receipt.get("selection") or request_selection(receipt.get("arguments") or []))
    return (f"test execution: {names}: {status} "
            f"(selection {selection}; tree {tree}; commit {commit}; historical receipt {receipt_path})")


def source_summary_line(receipt):
    commit = receipt.get("source_commit") or "uncaptured"
    tree = receipt.get("source_tree") or "uncaptured"
    selection = format_selection(receipt.get("selection") or request_selection(receipt.get("arguments") or []))
    return f"Tested (historical): tree {tree}, commit {commit}, selection {selection}"


def git_output(root, *args):
    return subprocess.run(
        ["git", "--no-optional-locks", "-C", str(root), *args],
        stdin=subprocess.DEVNULL,
        capture_output=True,
        text=True,
        timeout=60,
    )


def resolve_revision_and_base(root, environment, *, strict=False):
    head = git_output(root, "rev-parse", "--verify", "--quiet", "HEAD^{commit}")
    if head.returncode != 0 or not head.stdout.strip():
        if strict:
            raise ValueError("cannot resolve HEAD commit")
        return {"head_commit": None, "comparison_base": None, "comparison_base_ref": None,
                "comparison_base_error": "cannot resolve HEAD commit"}
    head_commit = head.stdout.strip()
    explicit = environment.get("PW_CHANGE_BASE", "")
    if explicit:
        resolved = git_output(root, "rev-parse", "--verify", "--quiet", explicit + "^{commit}")
        if resolved.returncode != 0 or not resolved.stdout.strip():
            message = f"PW_CHANGE_BASE={explicit!r} is not a valid commit"
            if strict:
                raise ValueError(message)
            return {"head_commit": head_commit, "comparison_base": None,
                    "comparison_base_ref": f"PW_CHANGE_BASE={explicit}", "comparison_base_error": message}
        return {"head_commit": head_commit, "comparison_base": resolved.stdout.strip(),
                "comparison_base_ref": f"PW_CHANGE_BASE={explicit}"}
    for ref in ("origin/main", "main"):
        base = git_output(root, "merge-base", head_commit, ref)
        if base.returncode == 0 and base.stdout.strip():
            return {"head_commit": head_commit, "comparison_base": base.stdout.strip(),
                    "comparison_base_ref": ref}
    return {"head_commit": head_commit, "comparison_base": None, "comparison_base_ref": None}


def platform_identity():
    return {
        "platform": sys.platform,
        "system": platform.system(),
        "architecture": platform.machine(),
        "glibc": host_glibc(),
    }


def _is_safe_env_key(key):
    return key in SAFE_COMPARISON_ENV_NAMES or key.startswith(SAFE_COMPARISON_ENV_PREFIXES)


def safe_environment_summary(environment, declaration=None):
    """Digest positively identified safe nonsecret variables; never store raw values or hash unsupported keys."""
    declared = execution_environment(environment, declaration)
    safe = {}
    unsupported = []
    for key in sorted(declared):
        value = declared[key]
        if _is_safe_env_key(key):
            safe[key] = value
        elif value:
            unsupported.append(key)
    return {
        "keys": sorted(safe),
        "digest": canonical_digest(safe),
        "unsupported_keys": unsupported,
    }


def file_sha256(path):
    st = os.lstat(path)
    if stat.S_ISLNK(st.st_mode):
        raise ValueError(f"unexpected symlink while hashing {path}")
    if not stat.S_ISREG(st.st_mode):
        raise ValueError(f"non-regular file cannot be represented safely: {path}")
    digest = hashlib.sha256()
    with open(path, "rb") as stream:
        while True:
            chunk = stream.read(HASH_CHUNK_BYTES)
            if not chunk:
                break
            digest.update(chunk)
    return digest.hexdigest()


def _resolved_file_sha256(path):
    target = Path(path).resolve(strict=True)
    return str(target), file_sha256(target)


def required_tool_names(stages, needed_inputs):
    """Derive required host tool names from resolved stages and catalog worktree input owners."""
    tools = ["git"]
    if any(stage.get("kind") == "go" for stage in stages):
        tools.append("go")
    if "node_modules" in needed_inputs:
        tools.extend(["bun", "node"])
    if "shell_resources" in needed_inputs or any(
            stage.get("name") in {"den:test:rust", "decide:test"} for stage in stages):
        tools.extend(["cargo", "rustc"])
    return tools


def pinned_tools(root, tool_names):
    root = Path(root)
    pins = {}
    if "go" in tool_names:
        gomod = root / "lycaon" / "go.mod"
        if gomod.is_file():
            match = re.search(r"^go\s+(\S+)", gomod.read_text(encoding="utf-8", errors="replace"), re.M)
            if match:
                pins["go"] = match.group(1)
    if "bun" in tool_names and (root / ".bun-version").is_file():
        pins["bun"] = (root / ".bun-version").read_text(encoding="utf-8", errors="replace").strip()
    if "node" in tool_names and (root / ".node-version").is_file():
        pins["node"] = (root / ".node-version").read_text(encoding="utf-8", errors="replace").strip()
    if "rustc" in tool_names and (root / "rust-toolchain.toml").is_file():
        match = re.search(r'channel\s*=\s*"([^"]+)"',
                          (root / "rust-toolchain.toml").read_text(encoding="utf-8", errors="replace"))
        if match:
            pins["rust"] = match.group(1)
    return pins


def actual_tools(binary, environment, tool_names):
    tools = {
        "python": {"path": str(Path(sys.executable).resolve(strict=True)), "version": sys.version},
    }
    if binary:
        task_path, task_sha = _resolved_file_sha256(binary)
        tools["task"] = {"path": task_path, "sha256": task_sha}
    search_path = environment.get("PATH", "")
    for name in tool_names:
        found = shutil.which(name, path=search_path)
        if not found:
            tools[name] = None
            continue
        try:
            tool_path, tool_sha = _resolved_file_sha256(found)
        except OSError as error:
            raise ValueError(f"tool {name} at {found} cannot be represented safely: {error}") from error
        tools[name] = {"path": tool_path, "sha256": tool_sha}
    return tools


def _directory_digest(directory):
    base = Path(directory).resolve(strict=True)
    if not base.is_dir():
        raise ValueError(f"staged input is not a directory: {directory}")
    records = []
    for current, dirs, files in os.walk(base, followlinks=False):
        dirs.sort()
        files.sort()
        current_path = Path(current)
        for name in dirs:
            entry = current_path / name
            rel = entry.relative_to(base).as_posix()
            st = os.lstat(entry)
            if stat.S_ISLNK(st.st_mode):
                records.append([rel, "symlink", os.readlink(entry)])
            elif stat.S_ISDIR(st.st_mode):
                records.append([rel, "dir", st.st_mode & 0o777])
            else:
                raise ValueError(f"unsupported directory entry in staged input: {entry}")
        for name in files:
            entry = current_path / name
            rel = entry.relative_to(base).as_posix()
            st = os.lstat(entry)
            if stat.S_ISLNK(st.st_mode):
                records.append([rel, "symlink", os.readlink(entry)])
            elif stat.S_ISREG(st.st_mode):
                records.append([rel, "file", st.st_mode & 0o777, file_sha256(entry)])
            else:
                raise ValueError(f"unsupported special file in staged input: {entry}")
    return canonical_digest(records)


def _node_modules_identity(root, spec, scope):
    modules = Path(root) / "lycaon-den" / "node_modules"
    resolved_modules = modules.resolve(strict=True)
    if not resolved_modules.is_dir():
        raise ValueError("lycaon-den/node_modules is not a directory")
    records = {}
    bins, packages = [], []
    for _, req in matching_consumers(spec, scope):
        bins.extend(t for t in req.get("bins", []) if t not in bins)
        packages.extend(p for p in req.get("packages", []) if p not in packages)
    suffix = ".cmd" if os.name == "nt" else ""
    for tool in sorted(bins):
        tool_bin = resolved_modules / ".bin" / f"{tool}{suffix}"
        if not tool_bin.exists():
            raise ValueError(f"missing staged frontend bin {tool}")
        target, sha = _resolved_file_sha256(tool_bin)
        records[f"bin:{tool}"] = {"target": target, "sha256": sha}
    for pkg in sorted(packages):
        pkg_json = resolved_modules / Path(pkg) / "package.json"
        if not pkg_json.is_file():
            raise ValueError(f"missing staged frontend package {pkg}")
        _, sha = _resolved_file_sha256(pkg_json)
        records[f"pkg:{pkg}"] = sha
    return canonical_digest(records)


def staged_worktree_identities(root, names, cli=(), data=None):
    """Hash only the staged worktree inputs declared required by the catalog for this scope."""
    root = Path(root)
    data = data if data is not None else catalog()
    needed, scope = required_worktree_inputs(names, cli, data=data)
    identities = {"required": sorted(needed)}
    worktree_inputs = data.get("worktree_inputs", {})
    for input_name in sorted(needed):
        if input_name == "gitengine":
            target = root / "lycaon-den" / "src-tauri" / "engine-root" / "gitengine"
            identities["gitengine"] = _directory_digest(target)
        elif input_name == "shell_resources":
            shell_hash = None
            for candidate in (
                root / "lycaon-den" / "src-tauri" / "THIRD-PARTY-NOTICES.md",
                root / "THIRD-PARTY-NOTICES.md",
            ):
                if candidate.is_symlink():
                    raise ValueError(f"shell resource cannot be a symlink: {candidate}")
                if candidate.is_file() and candidate.stat().st_size > 0:
                    shell_hash = file_sha256(candidate)
                    break
            if shell_hash is None:
                raise ValueError("missing required shell_resources")
            identities["shell_resources"] = shell_hash
        elif input_name == "node_modules":
            identities["node_modules"] = _node_modules_identity(root, worktree_inputs["node_modules"], scope)
        else:
            raise ValueError(f"unsupported worktree input declaration: {input_name}")
    return identities


def stage_identities(stages, data, environment, resolved_packages=None):
    resolved_packages = resolved_packages or {}
    out = []
    for stage in stages:
        spec = profile(stage, data)
        item = {"kind": stage["kind"], "name": stage["name"], "resource": spec}
        if stage["kind"] == "go":
            flags = [*stage["options"], *stage["flags"]]
            item.update(
                options=list(stage["options"]),
                flags=list(stage["flags"]),
                packages=list(stage["packages"]),
                exclude=stage.get("exclude", ""),
                bundled=bool(stage.get("bundled", False)),
                report_all_failures=bool(stage.get("report_all_failures", False)),
                tags=sorted(flag_tags(stage["options"], stage["flags"])),
                race=bool(go_flags(environment, flags).race),
            )
            key = json.dumps(stage, sort_keys=True)
            if key in resolved_packages:
                item["resolved_packages"] = list(resolved_packages[key])
        else:
            item["arguments"] = list(stage["arguments"])
        out.append(item)
    return out


def capture_submission_provenance(root, binary, arguments, plan, environment, data=None):
    """Capture host-side comparison provenance without ever failing ordinary verification."""
    try:
        data = data if data is not None else catalog()
        root_path = Path(root).resolve()
        cli = request_selection(arguments)
        needed, _ = required_worktree_inputs(plan["names"], cli, data=data)
        tool_names = required_tool_names(plan["stages"], needed)
        revision = resolve_revision_and_base(root_path, environment, strict=False)
        prov = {
            "version": 1,
            "host": socket.gethostname(),
            "source_root": str(root_path),
            "artifact_root": str(artifact_root(root_path).resolve()),
            "names": list(plan["names"]),
            "selection": cli,
            "keep_going": bool(plan.get("keep_going", False)),
            "workers": worker_budget(environment),
            "capacity": capacity(),
            "platform": platform_identity(),
            "tool_names": tool_names,
            "actual_tools": actual_tools(binary, environment, tool_names),
            "environment": safe_environment_summary(environment, data["environment"]),
            "stages": stage_identities(plan["stages"], data, environment),
            **revision,
        }
        if os.name != "nt":
            prov["uid"] = os.getuid()
        return prov
    except Exception as error:
        return {"version": 1, "unavailable": str(error)}


def receipt_metadata(request, data, source_commit, source_tree, selections, snapshot_root):
    """Build revision-bound fields sealed into a batch receipt; never fails ordinary execution."""
    arguments = list(request.get("arguments") or [])
    selection = request_selection(arguments)
    meta = {"arguments": arguments, "selection": selection}
    base = request.get("provenance")
    if not isinstance(base, dict):
        return meta
    if base.get("unavailable"):
        meta["provenance"] = dict(base)
        return meta
    try:
        prov = dict(base)
        prov["source_commit"] = source_commit
        prov["source_tree"] = source_tree
        needed, _ = required_worktree_inputs(request["plan"]["names"], selection, data=data)
        tool_names = required_tool_names(request["plan"]["stages"], needed)
        prov["tool_names"] = tool_names
        prov["pinned_tools"] = pinned_tools(snapshot_root, tool_names)
        prov["staged_worktree_inputs"] = staged_worktree_identities(
            snapshot_root, request["plan"]["names"], selection, data=data
        )
        # Preserve stage race/flag metadata from submission and attach resolved Go packages.
        stages_by_key = {json.dumps(s, sort_keys=True): s for s in request["plan"]["stages"]}
        updated_stages = []
        for stage, recorded in zip(request["plan"]["stages"], prov.get("stages") or []):
            item = dict(recorded)
            key = json.dumps(stage, sort_keys=True)
            if stage.get("kind") == "go" and key in selections:
                item["resolved_packages"] = list(selections[key])
            updated_stages.append(item)
        if len(updated_stages) == len(stages_by_key):
            prov["stages"] = updated_stages
        meta["provenance"] = prov
    except Exception as error:
        meta["provenance"] = {"version": 1, "unavailable": str(error)}
    return meta


def build_receipt(request, batch_id, source_commit, source_tree, status, code, started_at, evidence,
                  unverified_stages, stages, data, selections, snapshot_root, reason=None):
    """Build a complete revision-bound receipt ready for sealing."""
    value = {
        "request": request["ticket"], "names": request["plan"]["names"], "batch_id": batch_id,
        "source_root": request["source"], "source_commit": source_commit, "source_tree": source_tree,
        "status": status, "exit_code": code, "queued_at": request["queued_at"],
        "started_at": started_at, "finished_at": time.time(), "compatibility": request["compatibility"],
        "evidence": evidence, "unverified_stages": unverified_stages,
        **receipt_metadata(request, data, source_commit, source_tree, selections, snapshot_root),
    }
    used = {stage_id for ev in value["evidence"] for outcome in ev["results"].values()
            for stage_id in (outcome["stage_id"], *outcome.get("prior_stage_ids", ()))}
    released = [{k: stage[k] for k in ("stage_id", "workers", "started_at", "finished_at", "released")}
                for stage in stages if stage.get("released") and stage["stage_id"] in used]
    if released:
        value["worker_releases"] = released
    if reason:
        value["reason"] = reason
    return value
