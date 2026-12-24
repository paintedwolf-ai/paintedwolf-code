"""Explicit revision-bound comparison of an owned completed receipt against current worktree inputs."""

import json
import os
from pathlib import Path
import re
import shutil
import socket
import stat
import subprocess
import tempfile

from artifact_paths import artifact_root, bin_dir
from verification_lifecycle.completion import digest as receipt_digest, sealed_receipt
from verification_lifecycle.provenance import (
    collect_comparison_facts,
    git_output,
    safe_environment_summary,
)
from verification_lifecycle.worktree_inputs import verify_worktree_inputs
from verification_plan import catalog, execution_environment, request as plan_request, validate_selection
from verification_resources import worker_budget

BATCH_ID_RE = re.compile(r"^[0-9a-f]{32}$")
TICKET_RE = re.compile(r"^[0-9]{20}-[0-9a-f]{32}$")
COMMIT_RE = re.compile(r"^[0-9a-f]{40}([0-9a-f]{24})?$")


class ComparisonUnverified(Exception):
    def __init__(self, reason, *, prior_tree=None, prior_commit=None, current_tree=None, current_commit=None):
        super().__init__(reason)
        self.reason = reason
        self.prior_tree = prior_tree
        self.prior_commit = prior_commit
        self.current_tree = current_tree
        self.current_commit = current_commit


def _require_owned_dir(path, label):
    try:
        st = os.lstat(path)
    except OSError as error:
        raise ComparisonUnverified(f"{label} is unavailable: {error}") from error
    if stat.S_ISLNK(st.st_mode):
        raise ComparisonUnverified(f"{label} cannot be a symlink")
    if not stat.S_ISDIR(st.st_mode):
        raise ComparisonUnverified(f"{label} is not a directory")
    if os.name != "nt" and st.st_uid != os.getuid():
        raise ComparisonUnverified(f"{label} is not owned by the current account")


def _read_owned_json(path, base_dir, label):
    try:
        st = os.lstat(path)
    except OSError as error:
        raise ComparisonUnverified(f"{label} is missing or unreadable") from error
    if stat.S_ISLNK(st.st_mode):
        raise ComparisonUnverified(f"{label} is a symlink and cannot be trusted")
    if not stat.S_ISREG(st.st_mode):
        raise ComparisonUnverified(f"{label} is not a regular file")
    if os.name != "nt" and st.st_uid != os.getuid():
        raise ComparisonUnverified(f"{label} is not owned by the current account")
    resolved = path.resolve()
    if not resolved.is_relative_to(base_dir):
        raise ComparisonUnverified(f"{label} escapes the artifact root")
    try:
        value = json.loads(resolved.read_text(encoding="utf-8"))
    except (OSError, ValueError) as error:
        raise ComparisonUnverified(f"{label} is invalid JSON") from error
    if not isinstance(value, (dict, list)):
        raise ComparisonUnverified(f"{label} has an invalid shape")
    return value


def parse_receipt_ref(reference):
    if not isinstance(reference, str) or "\0" in reference or reference.count("/") != 1:
        raise ComparisonUnverified("receipt reference must have the form <batch-id>/<ticket>")
    batch_id, ticket = reference.split("/", 1)
    if not BATCH_ID_RE.fullmatch(batch_id) or not TICKET_RE.fullmatch(ticket):
        raise ComparisonUnverified("receipt reference must contain a valid batch id and ticket")
    return batch_id, ticket


def parse_compare_args(cli_args):
    if not cli_args:
        return None
    if cli_args[0] != "--compare":
        raise ComparisonUnverified(
            f"unsupported test:status option {cli_args[0]!r}; "
            "use -- --compare <batch-id>/<ticket> <target> [-- <selection>]"
        )
    if len(cli_args) < 3:
        raise ComparisonUnverified("usage: ./task test:status -- --compare <batch-id>/<ticket> <target> [-- <selection>]")
    reference = cli_args[1]
    rest = cli_args[2:]
    if "--" in rest:
        sep = rest.index("--")
        targets, selection = rest[:sep], rest[sep + 1:]
    else:
        targets, selection = rest, []
    if not targets or any(not name or name.startswith("-") or "=" in name for name in targets):
        raise ComparisonUnverified("comparison requires one or more verification targets after the receipt reference")
    return reference, targets, selection


def load_verified_receipt(root, reference):
    batch_id, ticket = parse_receipt_ref(reference)
    root_path = Path(root).resolve()
    art_root = artifact_root(root_path)
    _require_owned_dir(art_root, "artifact root")
    verification_dir = art_root / "verification"
    _require_owned_dir(verification_dir, "verification artifact directory")
    verification_resolved = verification_dir.resolve()
    batch_dir = verification_dir / batch_id
    _require_owned_dir(batch_dir, f"batch {batch_id}")
    batch_resolved = batch_dir.resolve()
    if not batch_resolved.is_relative_to(verification_resolved) or batch_resolved.parent != verification_resolved:
        raise ComparisonUnverified("batch path escapes the verification artifact root")

    receipt = _read_owned_json(batch_dir / f"{ticket}.json", batch_resolved, "receipt")
    if not isinstance(receipt, dict):
        raise ComparisonUnverified("receipt has an invalid shape")
    prior_tree = receipt.get("source_tree")
    prior_commit = receipt.get("source_commit")

    def fail(reason):
        raise ComparisonUnverified(reason, prior_tree=prior_tree, prior_commit=prior_commit)

    seal = _read_owned_json(batch_dir / f"{ticket}.seal", batch_resolved, "receipt seal")
    finished = _read_owned_json(batch_dir / "finished.json", batch_resolved, "batch completion record")
    plan = _read_owned_json(batch_dir / "plan.json", batch_resolved, "batch plan")
    summary = _read_owned_json(batch_dir / "summary.json", batch_resolved, "batch summary")
    resolved_plan = _read_owned_json(batch_dir / "resolved-plan.json", batch_resolved, "resolved batch plan")
    if not (isinstance(seal, dict) and isinstance(finished, dict) and isinstance(plan, dict)
            and isinstance(summary, dict) and isinstance(resolved_plan, list)):
        fail("batch metadata has an invalid shape")

    if (finished.get("supervised") is not True or finished.get("cleanup_verified") is not True
            or finished.get("witness_completed") is not True
            or finished.get("status") != "completed" or finished.get("exit_code") not in {0, 1}):
        fail("prior batch is not a completed supervised run with verified cleanup")
    if finished.get("batch_directory") != str(batch_resolved):
        fail("prior batch completion record does not match this artifact directory (possible imported seal)")
    if os.name != "nt" and finished.get("uid") != os.getuid():
        fail("prior batch completion record does not match the current account")

    if receipt.get("request") != ticket or receipt.get("batch_id") != batch_id:
        fail("receipt identity does not match requested batch and ticket")
    if receipt.get("status") != "passed" or receipt.get("exit_code") != 0:
        fail(f"prior receipt status is {receipt.get('status')!r}, not a completed pass")
    if receipt.get("unverified_stages"):
        fail("prior receipt has unverified stages")

    expected_digest = receipt_digest(receipt)
    witness_seals = finished.get("witness_seals")
    if (not isinstance(witness_seals, dict)
            or seal.get("witnessed") is not True or not sealed_receipt(batch_dir, receipt)
            or witness_seals.get(ticket) != expected_digest
            or seal.get("digest") != expected_digest):
        fail("prior receipt seal does not match the supervisor completion witness")

    batch_meta = plan.get("batch")
    plan_requests = plan.get("requests")
    if (not isinstance(batch_meta, dict) or not isinstance(plan_requests, list)
            or not isinstance(batch_meta.get("members"), list)
            or batch_meta.get("batch_id") != batch_id or batch_meta.get("directory") != str(batch_resolved)
            or batch_meta.get("source") != str(root_path) or ticket not in batch_meta["members"]):
        fail("prior batch plan does not belong to this checkout and ticket")

    if (not isinstance(prior_commit, str) or not COMMIT_RE.fullmatch(prior_commit)
            or not isinstance(prior_tree, str) or not COMMIT_RE.fullmatch(prior_tree)):
        fail("prior receipt is missing a valid captured source commit or tree")
    if (summary.get("source_commit") != prior_commit or summary.get("source_tree") != prior_tree
            or finished.get("source_commit") != prior_commit
            or summary.get("requests") != len(plan_requests)):
        fail("prior batch summary disagrees with the receipt")

    try:
        ref_check = git_output(root_path, "rev-parse", "--verify", "--quiet", f"refs/verification/batches/{batch_id}")
        tree_check = git_output(root_path, "rev-parse", "--verify", "--quiet", f"{prior_commit}^{{tree}}")
    except ValueError as error:
        fail(str(error))
    if ref_check.returncode != 0 or ref_check.stdout.strip() != prior_commit:
        fail("prior batch ref is missing or does not match this repository (possible imported seal)")
    if tree_check.returncode != 0 or tree_check.stdout.strip() != prior_tree:
        fail("prior captured commit tree does not match the receipt")

    member = next((m for m in resolved_plan if isinstance(m, dict) and m.get("ticket") == ticket), None)
    member_plan = member.get("plan") if isinstance(member, dict) else None
    stages = member_plan.get("stages") if isinstance(member_plan, dict) else None
    evidence = receipt.get("evidence")
    if (not isinstance(stages, list) or not stages or not all(isinstance(s, dict) for s in stages)
            or not isinstance(evidence, list) or len(evidence) != len(stages)):
        fail("prior receipt does not cover all requested stages")
    for stage, item in zip(stages, evidence):
        results = item.get("results") if isinstance(item, dict) else None
        if (not isinstance(item, dict) or item.get("stage") != stage.get("name")
                or not isinstance(results, dict) or not results):
            fail(f"prior receipt is missing outcomes for stage {stage.get('name')}")
        if stage.get("kind") == "go":
            packages = item.get("packages")
            if not isinstance(packages, list) or not packages or set(packages) != set(results):
                fail(f"prior receipt is missing package outcomes for stage {stage.get('name')}")
        elif "task" not in results:
            fail(f"prior receipt is missing task outcome for stage {stage.get('name')}")
        for outcome in results.values():
            if not isinstance(outcome, dict) or outcome.get("status") != "passed" or outcome.get("exit_code") != 0:
                fail(f"prior receipt contains non-passing outcome in stage {stage.get('name')}")

    prov = receipt.get("provenance")
    if not isinstance(prov, dict) or prov.get("version") != 1:
        fail("prior receipt is missing sealed comparison provenance")
    if prov.get("unavailable"):
        fail("prior receipt comparison metadata was unavailable: " + str(prov["unavailable"]))
    if (prov.get("host") != socket.gethostname()
            or prov.get("source_root") != str(root_path)
            or prov.get("artifact_root") != str(art_root.resolve())
            or (os.name != "nt" and prov.get("uid") != os.getuid())):
        fail("prior receipt provenance does not match this host, account, and checkout")
    prior_env = prov.get("environment")
    if (not isinstance(prior_env, dict) or not isinstance(prior_env.get("digest"), str)
            or not isinstance(prior_env.get("keys"), list)
            or not isinstance(prior_env.get("unsupported_keys"), list)
            or not all(isinstance(k, str) for k in prior_env["unsupported_keys"])):
        fail("prior receipt is missing environment provenance")
    if prior_env["unsupported_keys"]:
        fail("prior receipt used unsupported environment inputs: " + ", ".join(prior_env["unsupported_keys"]))
    if prov.get("comparison_base_error"):
        fail("prior receipt had invalid comparison base: " + str(prov["comparison_base_error"]))
    if not isinstance(prov.get("actual_tools"), dict) or not isinstance(prov.get("staged_worktree_inputs"), dict):
        fail("prior receipt is missing tool or staged worktree input identities")
    prov_stages = prov.get("stages")
    if not isinstance(prov_stages, list) or len(prov_stages) != len(evidence):
        fail("prior receipt provenance stages do not match recorded evidence")
    for stage, item, prov_stage in zip(stages, evidence, prov_stages):
        if not isinstance(prov_stage, dict) or prov_stage.get("name") != stage.get("name"):
            fail(f"prior receipt provenance disagrees with stage {stage.get('name')}")
        if stage.get("kind") == "go":
            resolved = prov_stage.get("resolved_packages")
            if (not isinstance(resolved, list) or not resolved
                    or set(resolved) != set(item.get("packages") or [])
                    or set(resolved) != set(item.get("results") or {})):
                fail(f"prior receipt resolved package membership disagrees with outcomes for {stage.get('name')}")

    return receipt


def capture_current_source(root, environment):
    root_path = Path(root).resolve()
    with tempfile.TemporaryDirectory(prefix="pw-compare-capture-") as temp_dir:
        capture_env = {**environment, "TMPDIR": temp_dir}
        try:
            result = subprocess.run(
                ["bash", "scripts/repo-snapshot-lock.sh", "read", "--",
                 "bash", "scripts/test-source-snapshot.sh", "capture"],
                cwd=root_path,
                env=capture_env,
                stdin=subprocess.DEVNULL,
                capture_output=True,
                text=True,
                timeout=300,
            )
        except subprocess.TimeoutExpired as error:
            raise ComparisonUnverified("source capture timed out") from error
        except OSError as error:
            raise ComparisonUnverified("source capture could not start") from error
    if result.returncode != 0:
        raise ComparisonUnverified("source capture failed")
    commit = result.stdout.strip()
    if not COMMIT_RE.fullmatch(commit):
        raise ComparisonUnverified("source capture did not produce a valid commit identity")
    try:
        tree = git_output(root_path, "rev-parse", "--verify", "--quiet", f"{commit}^{{tree}}")
    except ValueError as error:
        raise ComparisonUnverified(str(error)) from error
    if tree.returncode != 0 or not COMMIT_RE.fullmatch(tree.stdout.strip()):
        raise ComparisonUnverified("cannot resolve captured source tree")
    return commit, tree.stdout.strip()


def _resolve_task_binary(root, binary, environment):
    if binary:
        return binary
    root_path = Path(root).resolve()
    for candidate in (bin_dir(root_path) / "task", root_path / "task"):
        if candidate.is_file():
            return str(candidate)
    return shutil.which("task", path=environment.get("PATH", ""))


def _strip_resolved_packages(stages):
    return [{k: v for k, v in stage.items() if k != "resolved_packages"} for stage in stages]


def compare_receipt(root, cli_args, environment=None, binary=None):
    environment = dict(os.environ if environment is None else environment)
    root_path = Path(root).resolve()
    parsed = parse_compare_args(cli_args)
    reference, targets, selection = parsed
    raw_arguments = [*targets, *(["--", *selection] if selection else [])]

    # Validate receipt first so prior_tree / prior_commit are reported whenever available.
    receipt = load_verified_receipt(root_path, reference)
    prior_tree = receipt["source_tree"]
    prior_commit = receipt["source_commit"]
    prior_prov = receipt["provenance"]

    def unverified(reason, current_tree=None, current_commit=None):
        raise ComparisonUnverified(
            reason,
            prior_tree=prior_tree,
            prior_commit=prior_commit,
            current_tree=current_tree,
            current_commit=current_commit,
        )

    data = catalog()
    current_env_input = {**environment, "PW_TEST_WORKERS": str(worker_budget(environment))}
    current_env_summary = safe_environment_summary(current_env_input, data["environment"])
    if current_env_summary["unsupported_keys"]:
        unverified("unsupported environment inputs: " + ", ".join(current_env_summary["unsupported_keys"]))

    try:
        validate_selection(targets, selection)
    except ValueError as error:
        unverified(f"invalid target or selection: {error}")

    effective_env = execution_environment(current_env_input, data["environment"])
    try:
        plan = plan_request(raw_arguments, effective_env)
    except ValueError as error:
        unverified(f"invalid verification request: {error}")
    if plan is None:
        unverified("target or flags are not representable in a shared verification plan")
    plan["keep_going"] = environment.get("PW_TEST_KEEP_GOING") == "1"

    try:
        current_commit, current_tree = capture_current_source(root_path, environment)
    except ComparisonUnverified as error:
        unverified(error.reason)

    try:
        verify_worktree_inputs(root_path, targets, selection, data=data)
        current_prov = collect_comparison_facts(
            root_path,
            _resolve_task_binary(root_path, binary, environment),
            plan,
            selection,
            current_env_input,
            data=data,
            strict=True,
            include_staged=True,
        )
    except (OSError, ValueError) as error:
        unverified(f"input cannot be represented safely: {error}", current_tree=current_tree,
                   current_commit=current_commit)

    differences = []
    if prior_tree != current_tree:
        differences.append("captured_tree")
    if prior_prov.get("head_commit") != current_prov["head_commit"]:
        differences.append("head_commit")
    if (prior_prov.get("comparison_base") != current_prov["comparison_base"]
            or prior_prov.get("comparison_base_ref") != current_prov["comparison_base_ref"]):
        differences.append("comparison_base")
    if prior_prov.get("names") != current_prov["names"]:
        differences.append("target")
    if prior_prov.get("selection") != current_prov["selection"]:
        differences.append("selection")
    if _strip_resolved_packages(prior_prov.get("stages") or []) != current_prov["stages"]:
        differences.append("stages_flags_or_resources")
    if (prior_prov.get("workers") != current_prov["workers"]
            or prior_prov.get("capacity") != current_prov["capacity"]
            or prior_prov.get("keep_going") != current_prov["keep_going"]):
        differences.append("resources")
    if prior_prov.get("platform") != current_prov["platform"]:
        differences.append("platform")
    if prior_prov.get("pinned_tools") != current_prov["pinned_tools"]:
        differences.append("pinned_tools")
    if prior_prov.get("actual_tools") != current_prov["actual_tools"]:
        differences.append("actual_tools")
    if prior_prov.get("environment") != current_prov["environment"]:
        differences.append("environment")
    if prior_prov.get("staged_worktree_inputs") != current_prov["staged_worktree_inputs"]:
        differences.append("staged_worktree_inputs")

    payload = {
        "receipt": reference,
        "target": targets,
        "selection": selection,
        "prior_tree": prior_tree,
        "prior_commit": prior_commit,
        "current_tree": current_tree,
        "current_commit": current_commit,
        "historical": True,
    }
    if differences:
        payload.update(
            verdict="changed",
            exit_code=1,
            differences=differences,
            reason="inputs changed since prior receipt: " + ", ".join(differences),
        )
        return 1, payload
    payload.update(
        verdict="equivalent",
        exit_code=0,
        differences=[],
        reason="captured tree, revision, stages, flags, platform, tools, environment, and staged inputs match",
    )
    return 0, payload


def run_status(queue, root, cli_args, *, binary=None):
    if not cli_args:
        from verification_batch import status_details
        from verification_cache import SCAN_INTERVAL
        from verification_lifecycle.cache_lock import cache_advisories
        status = status_details(queue)
        status["advisories"].extend(cache_advisories(os.environ, SCAN_INTERVAL))
        print(json.dumps(status, indent=2))
        return 0
    try:
        code, payload = compare_receipt(root, cli_args, os.environ, binary=binary)
    except ComparisonUnverified as error:
        payload = {
            "verdict": "unverified",
            "exit_code": 2,
            "prior_tree": error.prior_tree,
            "prior_commit": error.prior_commit,
            "current_tree": error.current_tree,
            "current_commit": error.current_commit,
            "reason": error.reason,
            "historical": True,
        }
        print(json.dumps(payload, indent=2))
        return 2
    except (OSError, ValueError, subprocess.TimeoutExpired):
        payload = {
            "verdict": "unverified",
            "exit_code": 2,
            "prior_tree": None,
            "prior_commit": None,
            "current_tree": None,
            "current_commit": None,
            "reason": "comparison input unavailable",
            "historical": True,
        }
        print(json.dumps(payload, indent=2))
        return 2
    print(json.dumps(payload, indent=2))
    return code
