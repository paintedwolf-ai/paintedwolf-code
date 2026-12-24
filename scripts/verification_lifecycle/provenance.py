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

SECRET_ENV_RE = re.compile(r"(?:TOKEN|SECRET|PASSWORD|PASSWD|API_KEY|PRIVATE_KEY|CREDENTIAL|AUTH)", re.I)
EXTERNAL_INPUT_VARS = (
    "PW_TEST_REPLAY_MANIFEST",
    "PW_SOURCE_SNAPSHOT_COMMIT",
    "PW_GO_TIMINGS",
    "LYCAON_BROWSER_BIN",
    "LYCAON_ENGINE_ROOT",
    "BIALY_GENERATION_BUNDLE",
    "BIALY_GENERATION_AUTHORITY",
    "BIALY_HEADS_DIR",
    "LYCAON_GIT_REFERENCE",
    "DOCKER_HOST",
    "DOCKER_CONTEXT",
    "DOCKER_CONFIG",
    "PW_LAUNCH_DESKTOP_ARTIFACT",
    "PERF_BENCH_BASELINE",
)
ACTUAL_TOOL_NAMES = ("git", "go", "bun", "node", "cargo", "rustc")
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


def unsupported_external_inputs(environment):
    reasons = []
    for key in sorted(environment):
        value = environment[key]
        if not value:
            continue
        if key.startswith("UPDATE_") and value != "0":
            reasons.append(f"fixture refresh variable {key} is set")
        elif key in EXTERNAL_INPUT_VARS:
            reasons.append(f"external input variable {key} is set")
    return reasons


def nonsecret_environment(environment, declaration=None):
    declared = execution_environment(environment, declaration)
    entries = {}
    for key in sorted(declared):
        value = declared[key]
        if SECRET_ENV_RE.search(key):
            entries[key] = {"redacted_sha256": hashlib.sha256(value.encode("utf-8")).hexdigest()}
        else:
            entries[key] = value
    return entries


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


def pinned_tools(root):
    root = Path(root)
    pins = {}
    gomod = root / "lycaon" / "go.mod"
    if gomod.is_file():
        match = re.search(r"^go\s+(\S+)", gomod.read_text(encoding="utf-8", errors="replace"), re.M)
        if match:
            pins["go"] = match.group(1)
    for key, rel in (("bun", ".bun-version"), ("node", ".node-version")):
        path = root / rel
        if path.is_file():
            pins[key] = path.read_text(encoding="utf-8", errors="replace").strip()
    rust = root / "rust-toolchain.toml"
    if rust.is_file():
        match = re.search(r'channel\s*=\s*"([^"]+)"', rust.read_text(encoding="utf-8", errors="replace"))
        if match:
            pins["rust"] = match.group(1)
    gitpin = root / "lycaon" / "config" / "gitengine" / "pin.yaml"
    if gitpin.is_file():
        pins["gitengine_pin_sha256"] = file_sha256(gitpin)
    return pins


def actual_tools(binary, environment):
    tools = {}
    py_path, py_sha = _resolved_file_sha256(sys.executable)
    tools["python"] = {"path": py_path, "version": sys.version, "sha256": py_sha}
    if binary:
        task_path, task_sha = _resolved_file_sha256(binary)
        tools["task"] = {"path": task_path, "sha256": task_sha}
    search_path = environment.get("PATH", "")
    for name in ACTUAL_TOOL_NAMES:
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
    if not modules.exists() and not modules.is_symlink():
        return None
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
    for meta in (".modules.yaml", ".package-lock.json", ".bun"):
        meta_path = resolved_modules / meta
        if meta_path.is_file() and not meta_path.is_symlink():
            records[f"meta:{meta}"] = file_sha256(meta_path)
    top_pkgs = []
    for child in sorted(resolved_modules.iterdir()):
        if child.name.startswith("."):
            continue
        if child.name.startswith("@") and child.is_dir():
            for scoped in sorted(child.iterdir()):
                pkg_json = scoped / "package.json"
                if pkg_json.is_file():
                    top_pkgs.append([f"{child.name}/{scoped.name}", _resolved_file_sha256(pkg_json)[1]])
        else:
            pkg_json = child / "package.json"
            if pkg_json.is_file():
                top_pkgs.append([child.name, _resolved_file_sha256(pkg_json)[1]])
    records["top_packages"] = canonical_digest(top_pkgs)
    return canonical_digest(records)


def staged_worktree_identities(root, names, cli=(), data=None):
    root = Path(root)
    data = data if data is not None else catalog()
    needed, scope = required_worktree_inputs(names, cli, data=data)
    identities = {"required": sorted(needed)}
    for key, rel in (
        ("gitengine", "lycaon-den/src-tauri/engine-root/gitengine"),
        ("ocr", "lycaon-den/src-tauri/engine-root/ocr"),
        ("binaries", "lycaon-den/src-tauri/binaries"),
    ):
        target = root / rel
        if target.exists() or target.is_symlink():
            identities[key] = _directory_digest(target)
        else:
            identities[key] = None
    shell_candidates = (
        root / "lycaon-den" / "src-tauri" / "THIRD-PARTY-NOTICES.md",
        root / "THIRD-PARTY-NOTICES.md",
    )
    shell_hash = None
    for candidate in shell_candidates:
        if candidate.is_symlink():
            raise ValueError(f"shell resource cannot be a symlink: {candidate}")
        if candidate.is_file() and candidate.stat().st_size > 0:
            shell_hash = file_sha256(candidate)
            break
    identities["shell_resources"] = shell_hash
    nm_spec = data.get("worktree_inputs", {}).get("node_modules", {})
    identities["node_modules"] = _node_modules_identity(root, nm_spec, scope)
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
    data = data if data is not None else catalog()
    root_path = Path(root).resolve()
    cli = request_selection(arguments)
    revision = resolve_revision_and_base(root_path, environment, strict=False)
    try:
        tools = actual_tools(binary, environment)
    except (OSError, ValueError):
        tools = None
    try:
        staged = staged_worktree_identities(root_path, plan["names"], cli, data=data)
    except (OSError, ValueError):
        staged = None
    prov = {
        "version": 1,
        "host": socket.gethostname(),
        "source_root": str(root_path),
        "artifact_root": str(artifact_root(root_path).resolve()),
        "names": list(plan["names"]),
        "selection": cli,
        "keep_going": bool(plan.get("keep_going", False)),
        "workers": worker_budget(environment),
        "capacity": capacity(environment),
        "platform": platform_identity(),
        "pinned_tools": pinned_tools(root_path),
        "actual_tools": tools,
        "environment": nonsecret_environment(environment, data["environment"]),
        "staged_worktree_inputs": staged,
        "stages": stage_identities(plan["stages"], data, environment),
        "unsupported_external_inputs": unsupported_external_inputs(environment),
        **revision,
    }
    if os.name != "nt":
        prov["uid"] = os.getuid()
    return prov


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


def receipt_metadata(request, data, source_commit, source_tree, selections, snapshot_root):
    """Build revision-bound fields sealed into a batch receipt."""
    arguments = list(request.get("arguments") or [])
    selection = request_selection(arguments)
    meta = {"arguments": arguments, "selection": selection}
    base = request.get("provenance")
    if isinstance(base, dict):
        prov = dict(base)
        prov["source_commit"] = source_commit
        prov["source_tree"] = source_tree
        prov["pinned_tools"] = pinned_tools(snapshot_root)
        env = prov.get("environment") if isinstance(prov.get("environment"), dict) else {}
        stage_env = {k: v for k, v in env.items() if isinstance(v, str)}
        prov["stages"] = stage_identities(request["plan"]["stages"], data, stage_env, resolved_packages=selections)
        try:
            prov["staged_worktree_inputs"] = staged_worktree_identities(
                snapshot_root, request["plan"]["names"], selection, data=data
            )
        except (OSError, ValueError):
            prov["staged_worktree_inputs"] = None
        meta["provenance"] = prov
    return meta


RECEIPT_PATH_RE = re.compile(r"receipt\s+([^\s\)\];]+)")


def job_evidence_metadata(root, arguments, log_path):
    """Extract target, selection, and tested source identity for a completed background job."""
    args = list(arguments or [])
    sep = args.index("--") if "--" in args else len(args)
    names = [a for a in args[:sep] if not a.startswith("-") and "=" not in a] or ["check-fast"]
    selection = args[sep + 1:] if sep < len(args) else []
    meta = {"names": names, "selection": selection, "source_commit": None, "source_tree": None,
            "receipt": None, "historical": True}
    try:
        text = Path(log_path).read_text(encoding="utf-8", errors="replace")
    except OSError:
        return meta
    verification_dir = (artifact_root(root) / "verification").resolve()
    for match in reversed(list(RECEIPT_PATH_RE.finditer(text))):
        candidate = Path(match.group(1))
        try:
            if candidate.is_symlink():
                continue
            resolved = candidate.resolve(strict=True)
            if not resolved.is_relative_to(verification_dir):
                continue
            data = json.loads(resolved.read_text(encoding="utf-8"))
        except (OSError, ValueError):
            continue
        if isinstance(data, dict) and isinstance(data.get("batch_id"), str) and isinstance(data.get("request"), str):
            meta["names"] = data.get("names") or names
            meta["selection"] = data.get("selection") if isinstance(data.get("selection"), list) else selection
            meta["source_commit"] = data.get("source_commit")
            meta["source_tree"] = data.get("source_tree")
            meta["receipt"] = f"{data['batch_id']}/{data['request']}"
            break
    return meta
