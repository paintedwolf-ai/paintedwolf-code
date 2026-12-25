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

import analysis_tools
from artifact_paths import artifact_root
from verification_lifecycle.go_flags import go_flags
from verification_lifecycle.worktree_inputs import required_worktree_inputs
from verification_plan import (
    catalog,
    comparable_variable,
    execution_environment,
    flag_tags,
    host_glibc,
)
from verification_resources import capacity, profile, worker_budget

HASH_CHUNK_BYTES = 65536


class SafeProvenanceError(ValueError):
    """Error carrying a bounded, static diagnostic message safe for receipts and comparison output."""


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


def historical_evidence_record(names, selection, *, source_commit=None, source_tree=None, receipt=None):
    return {
        "names": list(names),
        "selection": list(selection),
        "source_commit": source_commit,
        "source_tree": source_tree,
        "receipt": receipt,
        "historical": True,
    }


def git_output(root, *args):
    try:
        return subprocess.run(
            ["git", "--no-optional-locks", "-C", str(root), *args],
            stdin=subprocess.DEVNULL,
            capture_output=True,
            text=True,
            timeout=60,
        )
    except subprocess.TimeoutExpired as error:
        raise SafeProvenanceError("git metadata probe timed out") from error
    except OSError as error:
        raise SafeProvenanceError("git metadata probe failed to start") from error


def resolve_revision_and_base(root, environment, *, strict=False):
    head = git_output(root, "rev-parse", "--verify", "--quiet", "HEAD^{commit}")
    if head.returncode != 0 or not head.stdout.strip():
        if strict:
            raise SafeProvenanceError("cannot resolve HEAD commit")
        return {"head_commit": None, "comparison_base": None, "comparison_base_ref": None,
                "comparison_base_error": "cannot resolve HEAD commit"}
    head_commit = head.stdout.strip()
    explicit = environment.get("PW_CHANGE_BASE", "")
    if explicit:
        resolved = git_output(root, "rev-parse", "--verify", "--quiet", explicit + "^{commit}")
        if resolved.returncode != 0 or not resolved.stdout.strip():
            message = "PW_CHANGE_BASE is not a valid commit"
            if strict:
                raise SafeProvenanceError(message)
            return {"head_commit": head_commit, "comparison_base": None,
                    "comparison_base_ref": "PW_CHANGE_BASE", "comparison_base_error": message}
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


def safe_environment_summary(environment, declaration=None):
    """Digest exact catalog-eligible nonsecret variables; any other declared variable (even empty) is unsupported."""
    declaration = declaration if declaration is not None else catalog()["environment"]
    declared = execution_environment(environment, declaration)
    safe = {}
    unsupported = []
    for key in sorted(declared):
        if comparable_variable(key, declaration):
            safe[key] = declared[key]
        else:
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


def authoritative_tool_spec(stages, root):
    """Authoritatively resolve tools for unbundled Go stages; decline all other stages."""
    for stage in stages:
        if stage.get("kind") != "go":
            raise ValueError(f"stage {stage.get('name')} has no authoritative tool declaration for comparison")
        if stage.get("bundled"):
            raise ValueError(f"bundled Go stage {stage.get('name')} uses external scanners unsupported for comparison")
    return ["git", "go"]


def pinned_tools(root, tool_names):
    root = Path(root)
    pins = {}
    if "go" in tool_names:
        pins["go"] = analysis_tools.toolchain(root)
    return pins


def _go_local_env_json(go_binary, cwd, environment, *keys):
    env = {**environment, "GOTOOLCHAIN": "local", "GOPROXY": "off"}
    try:
        probe = subprocess.run(
            [str(go_binary), "env", "-json", *keys],
            cwd=cwd,
            env=env,
            stdin=subprocess.DEVNULL,
            capture_output=True,
            text=True,
            timeout=30,
        )
    except subprocess.TimeoutExpired as error:
        raise SafeProvenanceError("effective Go toolchain probe timed out") from error
    except OSError as error:
        raise SafeProvenanceError("effective Go toolchain probe failed to start") from error
    if probe.returncode != 0:
        raise SafeProvenanceError("effective Go toolchain is unavailable offline")
    try:
        info = json.loads(probe.stdout)
    except ValueError as error:
        raise SafeProvenanceError("go env -json returned invalid JSON") from error
    if not isinstance(info, dict):
        raise SafeProvenanceError("go env -json returned an unexpected shape")
    return info


def _resolve_go_tool(root, launcher, environment):
    launcher_path, launcher_sha = _resolved_file_sha256(launcher)
    compiler = environment.get("GOTOOLCHAIN") or analysis_tools.toolchain(root)
    go_cwd = Path(root) / "lycaon"
    # Always probe with GOTOOLCHAIN=local and GOPROXY=off so comparison never triggers downloads or sumdb lookups.
    local_info = _go_local_env_json(launcher_path, go_cwd, environment,
                                    "GOROOT", "GOVERSION", "GOMODCACHE", "GOHOSTOS", "GOHOSTARCH")
    goroot = local_info.get("GOROOT")
    goversion = local_info.get("GOVERSION")
    if not (isinstance(goroot, str) and goroot and isinstance(goversion, str) and goversion):
        raise SafeProvenanceError("go env -json did not report GOROOT and GOVERSION")
    bin_name = "go.exe" if os.name == "nt" else "go"
    if compiler in ("local", goversion):
        selected_goroot = Path(goroot).resolve(strict=True)
        selected_bin = selected_goroot / "bin" / bin_name
        selected_path, selected_sha = _resolved_file_sha256(selected_bin)
        return {
            "launcher_path": launcher_path,
            "launcher_sha256": launcher_sha,
            "path": selected_path,
            "sha256": selected_sha,
            "goroot": str(selected_goroot),
            "goversion": goversion,
            "gotoolchain": compiler,
        }
    if shutil.which(compiler, path=environment.get("PATH", "")):
        raise SafeProvenanceError("versioned Go executable on PATH makes toolchain selection ambiguous")
    gomodcache = local_info.get("GOMODCACHE")
    host_os = local_info.get("GOHOSTOS")
    host_arch = local_info.get("GOHOSTARCH")
    if not all(isinstance(v, str) and v for v in (gomodcache, host_os, host_arch)):
        raise SafeProvenanceError("effective Go toolchain is unavailable offline")
    cached_root = Path(gomodcache) / f"golang.org/toolchain@v0.0.1-{compiler}.{host_os}-{host_arch}"
    selected_bin = cached_root / "bin" / bin_name
    if not cached_root.is_dir() or not selected_bin.is_file():
        raise SafeProvenanceError("effective Go toolchain is unavailable offline")
    selected_goroot = cached_root.resolve(strict=True)
    selected_path, selected_sha = _resolved_file_sha256(selected_bin)
    pinned_info = _go_local_env_json(selected_path, go_cwd, environment, "GOROOT", "GOVERSION")
    pinned_goroot = pinned_info.get("GOROOT")
    pinned_version = pinned_info.get("GOVERSION")
    if (not isinstance(pinned_goroot, str) or not pinned_goroot
            or Path(pinned_goroot).resolve(strict=True) != selected_goroot
            or pinned_version != compiler):
        raise SafeProvenanceError("provisioned Go toolchain identity did not match pin")
    return {
        "launcher_path": launcher_path,
        "launcher_sha256": launcher_sha,
        "path": selected_path,
        "sha256": selected_sha,
        "goroot": str(selected_goroot),
        "goversion": pinned_version,
        "gotoolchain": compiler,
    }


def actual_tools(root, binary, environment, tool_names):
    tools = {
        "python": {"path": str(Path(sys.executable).resolve(strict=True)), "version": sys.version},
    }
    if not binary:
        raise ValueError("task binary path is unavailable")
    task_path, task_sha = _resolved_file_sha256(binary)
    tools["task"] = {"path": task_path, "sha256": task_sha}
    search_path = environment.get("PATH", "")
    for name in tool_names:
        found = shutil.which(name, path=search_path)
        if not found:
            raise ValueError(f"required tool {name} is missing from PATH")
        try:
            if name == "go":
                tools["go"] = _resolve_go_tool(root, found, environment)
            else:
                tool_path, tool_sha = _resolved_file_sha256(found)
                tools[name] = {"path": tool_path, "sha256": tool_sha}
        except OSError as error:
            raise ValueError(f"tool {name} at {found} cannot be represented safely: {error}") from error
    return tools


def _raise_walk_error(error):
    raise ValueError(f"unreadable entry in staged input: {error}") from error


def _verified_internal_symlink(entry, base):
    try:
        resolved = entry.resolve(strict=True)
    except OSError as error:
        raise ValueError(f"broken or unreadable symlink in staged input: {entry}") from error
    if not resolved.is_relative_to(base):
        raise ValueError(f"escaping symlink in staged input: {entry}")
    return [entry.relative_to(base).as_posix(), "symlink", os.readlink(entry), resolved.relative_to(base).as_posix()]


def _directory_digest(directory):
    top = Path(directory)
    top_stat = os.lstat(top)
    if stat.S_ISLNK(top_stat.st_mode):
        raise ValueError(f"staged input root cannot be a symlink: {directory}")
    if not stat.S_ISDIR(top_stat.st_mode):
        raise ValueError(f"staged input is not a directory: {directory}")
    base = top.resolve(strict=True)
    records = []
    for current, dirs, files in os.walk(base, followlinks=False, onerror=_raise_walk_error):
        dirs.sort()
        files.sort()
        current_path = Path(current)
        for name in dirs:
            entry = current_path / name
            rel = entry.relative_to(base).as_posix()
            st = os.lstat(entry)
            if stat.S_ISLNK(st.st_mode):
                records.append(_verified_internal_symlink(entry, base))
            elif stat.S_ISDIR(st.st_mode):
                records.append([rel, "dir", st.st_mode & 0o777])
            else:
                raise ValueError(f"unsupported directory entry in staged input: {entry}")
        for name in files:
            entry = current_path / name
            rel = entry.relative_to(base).as_posix()
            st = os.lstat(entry)
            if stat.S_ISLNK(st.st_mode):
                records.append(_verified_internal_symlink(entry, base))
            elif stat.S_ISREG(st.st_mode):
                records.append([rel, "file", st.st_mode & 0o777, file_sha256(entry)])
            else:
                raise ValueError(f"unsupported special file in staged input: {entry}")
    return canonical_digest(records)


def staged_worktree_identities(root, names, cli=(), data=None):
    """Hash only fully representable staged worktree inputs required by the catalog; decline others."""
    root = Path(root)
    data = data if data is not None else catalog()
    needed, _ = required_worktree_inputs(names, cli, data=data)
    identities = {"required": sorted(needed)}
    for input_name in sorted(needed):
        if input_name == "gitengine":
            target = root / "lycaon-den" / "src-tauri" / "engine-root" / "gitengine"
            identities["gitengine"] = _directory_digest(target)
        else:
            raise ValueError(f"staged worktree input {input_name} is unsupported for comparison")
    return identities


def stage_identities(stages, data, environment):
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
        else:
            item["arguments"] = list(stage["arguments"])
        out.append(item)
    return out


def collect_comparison_facts(root, binary, plan, selection, environment, data=None, *, strict=False,
                             include_staged=False):
    """Single fact collector shared by submission and comparison."""
    data = data if data is not None else catalog()
    root_path = Path(root).resolve()
    tool_names = authoritative_tool_spec(plan["stages"], root_path)
    revision = resolve_revision_and_base(root_path, environment, strict=strict)
    effective_env = execution_environment(environment, data["environment"])
    facts = {
        "version": 1,
        "host": socket.gethostname(),
        "source_root": str(root_path),
        "artifact_root": str(artifact_root(root_path).resolve()),
        "names": list(plan["names"]),
        "selection": list(selection),
        "keep_going": bool(plan.get("keep_going", False)),
        "workers": worker_budget(environment),
        "capacity": capacity(),
        "platform": platform_identity(),
        "tool_names": tool_names,
        "actual_tools": actual_tools(root_path, binary, environment, tool_names),
        "environment": safe_environment_summary(environment, data["environment"]),
        "stages": stage_identities(plan["stages"], data, effective_env),
        **revision,
    }
    if include_staged:
        facts["pinned_tools"] = pinned_tools(root_path, tool_names)
        facts["staged_worktree_inputs"] = staged_worktree_identities(root_path, plan["names"], selection, data=data)
    if os.name != "nt":
        facts["uid"] = os.getuid()
    return facts


def capture_submission_provenance(root, binary, arguments, plan, environment, data=None):
    """Capture host-side comparison provenance without ever failing ordinary verification."""
    try:
        return collect_comparison_facts(
            root, binary, plan, request_selection(arguments), environment, data=data, strict=False,
            include_staged=False,
        )
    except SafeProvenanceError as error:
        return {"version": 1, "unavailable": str(error)}
    except Exception:
        return {"version": 1, "unavailable": "comparison metadata unavailable"}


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
        tool_names = authoritative_tool_spec(request["plan"]["stages"], snapshot_root)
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
    except SafeProvenanceError as error:
        meta["provenance"] = {"version": 1, "unavailable": str(error)}
    except Exception:
        meta["provenance"] = {"version": 1, "unavailable": "comparison metadata unavailable"}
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
