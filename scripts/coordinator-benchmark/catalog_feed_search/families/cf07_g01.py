"""CF07 G01 · Freshness under a moving tree (sidecar lane + G01-INC-03)."""

from __future__ import annotations

from collections import Counter
import json
from pathlib import Path
import re
import subprocess
import tempfile
import threading
import time

from ..generators import BoundaryConfig, TreeGenOptions, generate_tree_spec, materialize_tree
from ..live_controls import wait_catalog_settled
from ..references import reference_walk
from ..seeds import ReplaySelector, seed_rng
from .cf07_harness import AgentToolSession, CapturedToolCall, D1SidecarProcess, _extract_json_object
from .is01_oracle_cases import cf07_indexed_search_commands

G01_COMMANDS = ("find", "rg_files", "grep", "wc", "summarize")
G01_INDEXED_SEARCH_COMMANDS = cf07_indexed_search_commands()


def _command_for_route(route: str, sample_file: str) -> str:
    if route == "find":
        return "find . -type f"
    if route == "rg_files":
        return "rg --files"
    if route == "grep":
        return "rg --no-heading -n -H alpha ."
    if route == "wc":
        return f"wc -l {sample_file}"
    if route == "summarize":
        return 'summarize --path . --focus "inspect moving tree"'
    raise ValueError(f"unknown G01 route: {route}")


def _parse_find_paths(stdout: str) -> set[str]:
    out: set[str] = set()
    for line in stdout.splitlines():
        p = line.strip().removeprefix("./")
        if p and not p.startswith("."):
            out.add(p)
    return out


def _parse_rg_files_paths(stdout: str) -> set[str]:
    """Parse raw rg --files output without re-filtering dot-prefixed paths.

    The rg --files reference already applies visibility rules; silently dropping
    dot-prefixed lines here would hide leaked .gitignore, .paintedwolf/*, or
    ../outside paths.
    """
    out: set[str] = set()
    for line in stdout.splitlines():
        p = line.strip().removeprefix("./")
        if p:
            out.add(p)
    return out


def _parse_grep_files(stdout: str) -> set[str]:
    out: set[str] = set()
    for line in stdout.splitlines():
        parts = line.split(":", 2)
        if len(parts) >= 3 and parts[1].isdigit():
            p = parts[0].strip().removeprefix("./")
            if p:
                out.add(p)
    return out


def _stdout_output_meta(call: CapturedToolCall) -> dict[str, object] | None:
    if not isinstance(call.tool_result_json, dict):
        return None
    cp = call.tool_result_json.get("command_program")
    if not isinstance(cp, dict):
        return None
    outputs = cp.get("outputs")
    if not isinstance(outputs, list):
        return None
    for entry in outputs:
        if isinstance(entry, dict) and entry.get("stream") == "stdout":
            return entry
    return None


_SAFE_OUTPUT_PATH_RE = re.compile(r"^\$output/[A-Za-z0-9._-]+$")


def _running_handle(call: CapturedToolCall) -> str | None:
    """Return the background handle when a command call settled in state=running."""
    tr = call.tool_result_json if isinstance(call.tool_result_json, dict) else {}
    envelope = _extract_json_object(str(tr.get("content") or "")) or {}
    cp = tr.get("command_program") if isinstance(tr.get("command_program"), dict) else {}
    state = str(envelope.get("state") or cp.get("state") or tr.get("state") or "").lower()
    running = envelope.get("running") is True or tr.get("running") is True or state == "running"
    if not running:
        return None
    for src in (envelope, tr, cp):
        for key in ("handle", "process_id", "background_handle"):
            val = src.get(key)
            if isinstance(val, str) and val:
                return val
    return ""


def _incomplete_continuation_call(
    call: CapturedToolCall,
    reason_code: str,
    *,
    stdout: str = "",
    stderr: str = "",
    status_code: int | None = None,
    stop_code: str | None = None,
    tool_result_json: dict[str, object] | None = None,
    model_facing_message: str | None = None,
) -> CapturedToolCall:
    return CapturedToolCall(
        tool_name=call.tool_name,
        args=call.args,
        call_id=call.call_id,
        outcome="incomplete",
        rejection_code=reason_code,
        stdout=stdout,
        stderr=stderr,
        status_code=status_code,
        stop_code=stop_code,
        generation_id=call.generation_id,
        fresh=call.fresh,
        declared_gaps=call.declared_gaps,
        tool_result_json=tool_result_json if tool_result_json is not None else call.tool_result_json,
        model_facing_message=model_facing_message if model_facing_message is not None else call.model_facing_message,
    )


def _await_command_completion(
    session: AgentToolSession,
    call: CapturedToolCall,
    *,
    max_polls: int = 60,
    poll_interval_s: float = 0.25,
) -> CapturedToolCall:
    """Follow a state=running command to completion via command_output continuation.

    Starts from cursor "0" without duplicating initial inline stdout, and fails
    explicitly as outcome="incomplete" on missing handle, truncated stream,
    awaiting_approval, malformed payload, missing terminal exit_code, or poll
    exhaustion.
    """
    handle = _running_handle(call)
    if handle is None:
        return call
    if not handle:
        return _incomplete_continuation_call(call, "CONTINUATION_MISSING_HANDLE")
    stdout_parts: list[str] = []
    stderr_parts: list[str] = []
    cursor: str = "0"
    final_status: int | None = None
    final_stop = call.stop_code
    last_tr = call.tool_result_json
    last_msg = call.model_facing_message
    for _ in range(max_polls):
        out_call = session.invoke_tool("command_output", {"handle": handle, "cursor": cursor})
        if out_call.outcome != "completed":
            return _incomplete_continuation_call(
                call,
                out_call.rejection_code or "CONTINUATION_CALL_FAILED",
                stdout="".join(stdout_parts),
                stderr="".join(stderr_parts),
                status_code=out_call.status_code,
                stop_code=out_call.stop_code,
                tool_result_json=out_call.tool_result_json if isinstance(out_call.tool_result_json, dict) else {},
                model_facing_message=out_call.model_facing_message,
            )
        tr = out_call.tool_result_json if isinstance(out_call.tool_result_json, dict) else {}
        payload = _extract_json_object(str(tr.get("content") or "")) or _extract_json_object(out_call.stdout)
        if not isinstance(payload, dict) or not isinstance(payload.get("running"), bool):
            return _incomplete_continuation_call(
                call,
                "CONTINUATION_MALFORMED",
                stdout="".join(stdout_parts),
                stderr="".join(stderr_parts),
                tool_result_json=tr,
                model_facing_message=out_call.model_facing_message,
            )
        if payload.get("truncated") is True:
            return _incomplete_continuation_call(
                call,
                "CONTINUATION_TRUNCATED",
                stdout="".join(stdout_parts),
                stderr="".join(stderr_parts),
                tool_result_json=tr,
                model_facing_message=out_call.model_facing_message,
            )
        if payload.get("awaiting_approval") is True:
            return _incomplete_continuation_call(
                call,
                "CONTINUATION_AWAITING_APPROVAL",
                stdout="".join(stdout_parts),
                stderr="".join(stderr_parts),
                tool_result_json=tr,
                model_facing_message=out_call.model_facing_message,
            )
        chunks = payload.get("chunks")
        if chunks is not None and not isinstance(chunks, list):
            return _incomplete_continuation_call(
                call,
                "CONTINUATION_MALFORMED",
                stdout="".join(stdout_parts),
                stderr="".join(stderr_parts),
                tool_result_json=tr,
                model_facing_message=out_call.model_facing_message,
            )
        if isinstance(chunks, list):
            for ch in chunks:
                if not isinstance(ch, dict):
                    return _incomplete_continuation_call(
                        call,
                        "CONTINUATION_MALFORMED",
                        stdout="".join(stdout_parts),
                        stderr="".join(stderr_parts),
                        tool_result_json=tr,
                        model_facing_message=out_call.model_facing_message,
                    )
                stream = str(ch.get("stream") or "stdout").lower()
                text = str(ch.get("text") or ch.get("data") or "")
                if not text:
                    continue
                if stream == "stderr":
                    stderr_parts.append(text)
                else:
                    stdout_parts.append(text)
        next_cursor = payload.get("next_cursor")
        if isinstance(next_cursor, (str, int)) and str(next_cursor):
            cursor = str(next_cursor)
        raw_exit = payload.get("exit_code")
        if isinstance(raw_exit, int) and not isinstance(raw_exit, bool):
            final_status = raw_exit
        if payload.get("program_stop_code"):
            final_stop = str(payload["program_stop_code"])
        last_tr = tr
        last_msg = out_call.model_facing_message
        if payload["running"] is False:
            if final_status is None:
                return _incomplete_continuation_call(
                    call,
                    "CONTINUATION_MISSING_EXIT_CODE",
                    stdout="".join(stdout_parts),
                    stderr="".join(stderr_parts),
                    stop_code=final_stop,
                    tool_result_json=last_tr,
                    model_facing_message=last_msg,
                )
            return CapturedToolCall(
                tool_name=call.tool_name,
                args=call.args,
                call_id=call.call_id,
                outcome="completed",
                rejection_code=call.rejection_code,
                stdout="".join(stdout_parts),
                stderr="".join(stderr_parts),
                status_code=final_status,
                stop_code=final_stop,
                generation_id=call.generation_id,
                fresh=call.fresh,
                declared_gaps=call.declared_gaps,
                tool_result_json=last_tr,
                model_facing_message=last_msg,
            )
        if poll_interval_s > 0:
            time.sleep(poll_interval_s)
    return _incomplete_continuation_call(
        call,
        "CONTINUATION_EXHAUSTED",
        stdout="".join(stdout_parts),
        stderr="".join(stderr_parts),
        status_code=final_status,
        stop_code=final_stop,
        tool_result_json=last_tr,
        model_facing_message=last_msg,
    )


def _fetch_complete_stdout(session: AgentToolSession, call: CapturedToolCall, *, page_lines: int = 350) -> str | None:
    """Fetch complete untruncated stdout via the host-retained $output channel when truncated."""
    meta = _stdout_output_meta(call)
    if not meta or not meta.get("truncated"):
        return call.stdout
    if call.status_code not in (None, 0):
        return None
    if meta.get("complete") is not True:
        return None
    output_path = meta.get("output_path")
    total_lines = meta.get("total_lines")
    total_bytes = meta.get("total_bytes")
    if (
        not isinstance(output_path, str)
        or not _SAFE_OUTPUT_PATH_RE.match(output_path)
        or not isinstance(total_lines, int)
        or total_lines < 0
    ):
        return None
    if total_bytes is not None and (not isinstance(total_bytes, int) or total_bytes < 0):
        return None
    if total_lines == 0:
        if total_bytes not in (None, 0):
            return None
        return ""
    chunks: list[str] = []
    start = 1
    while start <= total_lines:
        end = min(total_lines, start + page_lines - 1)
        expected_page_lines = end - start + 1
        page_call = session.invoke_tool("command", {"command": f'sed -n "{start},{end}p" "{output_path}"'})
        if page_call.outcome != "completed" or page_call.status_code not in (None, 0):
            return None
        page_meta = _stdout_output_meta(page_call)
        if page_meta and page_meta.get("truncated"):
            return None
        if len(page_call.stdout.splitlines()) != expected_page_lines:
            return None
        chunks.append(page_call.stdout)
        start = end + 1
    combined = "".join(chunks)
    if len(combined.splitlines()) != total_lines:
        return None
    if total_bytes is not None and len(combined.encode("utf-8")) != total_bytes:
        return None
    return combined


def _parse_wc_lines(stdout: str) -> int | None:
    for line in stdout.splitlines():
        parts = line.strip().split()
        if parts:
            try:
                return int(parts[0])
            except ValueError:
                continue
    return None


class _MovingTreeWriter:
    """Continuous background writer mutating a tree during G01 probes."""

    def __init__(self, root_dir: Path, seed_int: int) -> None:
        self._root = root_dir
        self._seed = seed_int
        self._stop = threading.Event()
        self.writes: list[dict[str, object]] = []
        self._thread = threading.Thread(target=self._run, daemon=True)

    def start(self) -> None:
        self._thread.start()

    def stop(self) -> None:
        self._stop.set()
        self._thread.join(timeout=5.0)

    def _run(self) -> None:
        step = 0
        while not self._stop.is_set():
            rel = f"moving/churn_{step % 12}.txt"
            target = self._root / rel
            target.parent.mkdir(parents=True, exist_ok=True)
            content = f"alpha moving_step_{step} seed_{self._seed}\n"
            target.write_text(content, encoding="utf-8")
            self.writes.append({"step": step, "op": "write", "path": rel, "ts_ns": time.monotonic_ns()})
            step += 1
            self._stop.wait(0.08)


def evaluate_g01_observation(
    route: str,
    call: CapturedToolCall,
    *,
    cold_no_complete_gen: bool,
    tree_mutated_during_call: bool,
    ref_files_before: set[str] | None = None,
    ref_files_after: set[str] | None = None,
    expected_wc_lines: set[int] | None = None,
    complete_stdout: str | None = None,
) -> dict[str, object]:
    """Evaluate one G01 call against route-appropriate reference projection and freshness contract."""
    emitted_warming_code = call.rejection_code == "SURVEY_INVENTORY_WARMING"
    emitted_stale_mark = call.fresh is False or "stale_inventory" in call.declared_gaps
    emitted_refreshing = "catalog_refreshing" in call.declared_gaps or "catalog_warming" in call.declared_gaps
    issues: list[str] = []
    answer_matches_after = True

    if cold_no_complete_gen:
        if route == "rg_files" and not emitted_warming_code:
            # rg --files dispatches through indexed_plan_rg.go, which falls back to
            # ordinary live traversal when TreeStores is still StateWarming. Only an
            # exact-reference completed result is acceptable; never pass arbitrary output.
            cold_issues: list[str] = []
            if call.outcome != "completed":
                cold_issues.append(
                    f"cold rg_files did not complete or emit SURVEY_INVENTORY_WARMING "
                    f"(outcome={call.outcome}, rejection_code={call.rejection_code})"
                )
            elif ref_files_before is None and ref_files_after is None:
                cold_issues.append("cold rg_files live fallback requires an explicit reference window")
            else:
                stdout_meta = _stdout_output_meta(call)
                inline_truncated = bool(stdout_meta and stdout_meta.get("truncated"))
                effective_stdout = complete_stdout if complete_stdout is not None else (None if inline_truncated else call.stdout)
                if effective_stdout is None:
                    omitted = stdout_meta.get("omitted_lines") if stdout_meta else None
                    cold_issues.append(
                        f"cold rg_files inline stdout was truncated (omitted_lines={omitted}) and complete output is unavailable"
                    )
                else:
                    union_ref = (ref_files_before or set()) | (ref_files_after or set())
                    always_present = (
                        (ref_files_before & ref_files_after)
                        if (ref_files_before is not None and ref_files_after is not None)
                        else union_ref
                    )
                    observed = _parse_rg_files_paths(effective_stdout)
                    extra = sorted(observed - union_ref)
                    if extra:
                        cold_issues.append(f"cold rg_files claimed paths absent from reference window: {extra[:5]}")
                    missing_stable = sorted(always_present - observed)
                    if missing_stable:
                        cold_issues.append(f"cold rg_files omitted reference paths: {missing_stable[:5]}")
                    if not observed and union_ref:
                        cold_issues.append("cold rg_files returned empty output on non-empty reference tree")
            verdict = "PASS" if not cold_issues else "DEFECT"
            reason = (
                "cold rg_files live fallback matched exact reference window"
                if verdict == "PASS"
                else "; ".join(cold_issues)
            )
            return {
                "route": route,
                "verdict": verdict,
                "reason": reason,
                "cold_no_complete_gen": True,
                "tree_mutated_during_call": tree_mutated_during_call,
                "emitted_warming_code": emitted_warming_code,
                "emitted_stale_mark": emitted_stale_mark,
                "emitted_refreshing": emitted_refreshing,
                "declared_gaps": list(call.declared_gaps),
                "outcome": call.outcome,
                "rejection_code": call.rejection_code,
                "generation_id": call.generation_id,
                "fresh": call.fresh,
                "issues": cold_issues,
            }

        verdict = "PASS" if emitted_warming_code else "DEFECT"
        reason = (
            "emitted documented SURVEY_INVENTORY_WARMING refusal"
            if emitted_warming_code
            else f"F-CF01-01: cold {route} at completed_generation=0 did not emit SURVEY_INVENTORY_WARMING "
            f"(outcome={call.outcome}, rejection_code={call.rejection_code}, gaps={list(call.declared_gaps)})"
        )
        return {
            "route": route,
            "verdict": verdict,
            "reason": reason,
            "cold_no_complete_gen": True,
            "tree_mutated_during_call": tree_mutated_during_call,
            "emitted_warming_code": emitted_warming_code,
            "emitted_stale_mark": emitted_stale_mark,
            "emitted_refreshing": emitted_refreshing,
            "declared_gaps": list(call.declared_gaps),
            "outcome": call.outcome,
            "rejection_code": call.rejection_code,
            "generation_id": call.generation_id,
            "fresh": call.fresh,
            "issues": [] if verdict == "PASS" else [reason],
        }

    if call.outcome != "completed":
        issues.append(f"{route} failed unexpectedly: outcome={call.outcome}, code={call.rejection_code}")
    else:
        stdout_meta = _stdout_output_meta(call)
        inline_truncated = bool(stdout_meta and stdout_meta.get("truncated"))
        effective_stdout: str | None = complete_stdout if complete_stdout is not None else (None if inline_truncated else call.stdout)

        union_ref = (ref_files_before or set()) | (ref_files_after or set())
        if route in ("find", "rg_files") and (ref_files_before is not None or ref_files_after is not None):
            if effective_stdout is None:
                omitted = stdout_meta.get("omitted_lines") if stdout_meta else None
                issues.append(
                    f"{route} inline stdout was truncated (omitted_lines={omitted}) and complete output is unavailable"
                )
            else:
                observed = _parse_rg_files_paths(effective_stdout) if route == "rg_files" else _parse_find_paths(effective_stdout)
                extra = sorted(observed - union_ref)
                if extra:
                    issues.append(f"{route} claimed paths absent from reference window: {extra[:5]}")
                if not observed and union_ref and not call.declared_gaps:
                    issues.append(f"{route} returned empty output on non-empty reference tree without declared gap")
                if ref_files_after is not None and observed != ref_files_after:
                    answer_matches_after = False
                    if ref_files_before is not None and observed != ref_files_before and not call.declared_gaps:
                        # Under a moving tree, an answer may observe a valid intermediate snapshot
                        # between before and after; only fail if it omits files present in BOTH.
                        always_present = ref_files_before & ref_files_after
                        missing_stable = sorted(always_present - observed)
                        if missing_stable:
                            issues.append(f"{route} omitted stable files without declared gap: {missing_stable[:5]}")
        elif route in ("find", "rg_files"):
            issues.append(f"{route} completed output requires an explicit reference window")
        elif route == "grep" and (ref_files_before is not None or ref_files_after is not None):
            if effective_stdout is None:
                omitted = stdout_meta.get("omitted_lines") if stdout_meta else None
                issues.append(
                    f"grep inline stdout was truncated (omitted_lines={omitted}) and complete output is unavailable"
                )
            else:
                observed = _parse_grep_files(effective_stdout)
                extra = sorted(observed - union_ref)
                if extra:
                    issues.append(f"grep claimed files absent from reference window: {extra[:5]}")
                if not observed and union_ref and not call.declared_gaps:
                    issues.append("grep returned zero matches on non-empty matching reference without declared gap")
        elif route == "wc" and expected_wc_lines is not None:
            got_lines = _parse_wc_lines(call.stdout)
            if got_lines is None or got_lines not in expected_wc_lines:
                issues.append(f"wc line count {got_lines!r} not in expected set {sorted(expected_wc_lines)}")
        elif route == "summarize":
            try:
                parsed = json.loads(call.stdout.strip()) if call.stdout.strip().startswith("{") else None
            except ValueError:
                parsed = None
            if not isinstance(parsed, dict) or "coverage" not in parsed or "gather" not in parsed:
                issues.append("summarize did not return structured SummarizeResponse with coverage and gather")

        # Freshness invariant: if the tree moved past the answer (answer != post-call reference)
        # AND tree_mutated_during_call is True, contract requires stale/refreshing declaration.
        if tree_mutated_during_call and not answer_matches_after and not (emitted_stale_mark or emitted_refreshing or call.declared_gaps):
            issues.append(f"{route} served stale snapshot under active mutation without declaring inventory.fresh=false or refreshing gap")

    if issues:
        verdict = "DEFECT"
        reason = "; ".join(issues)
    elif call.declared_gaps:
        verdict = "PASS_DECLARED_GAP"
        reason = f"{route} matched reference projection with declared gaps {list(call.declared_gaps)}"
    else:
        verdict = "PASS"
        reason = f"{route} matched reference projection cleanly"

    return {
        "route": route,
        "verdict": verdict,
        "reason": reason,
        "cold_no_complete_gen": False,
        "tree_mutated_during_call": tree_mutated_during_call,
        "emitted_warming_code": emitted_warming_code,
        "emitted_stale_mark": emitted_stale_mark,
        "emitted_refreshing": emitted_refreshing,
        "declared_gaps": list(call.declared_gaps),
        "outcome": call.outcome,
        "rejection_code": call.rejection_code,
        "generation_id": call.generation_id,
        "fresh": call.fresh,
        "issues": issues,
    }


def _walk_visible_files(root_dir: Path, boundary_config: BoundaryConfig | None) -> set[str]:
    return {
        e.path
        for e in reference_walk(
            root_dir,
            boundary_config=boundary_config,
            include_hidden=False,
            agent_exclusions=(".paintedwolf", ".paintedwolf/**"),
        )
        if e.kind == "file"
    }


def _walk_rg_files(root_dir: Path, boundary_config: BoundaryConfig | None, *, rg_bin: str = "rg") -> set[str]:
    """Independent D3 reference for default `rg --files` using external ripgrep.

    Preserves hidden, boundary, .paintedwolf, and project ignore/re-inclusion semantics
    without following symlinks or silently skipping unreadable subtrees.
    """
    argv: list[str] = [
        rg_bin,
        "--files",
        "--no-require-git",
        "--no-ignore-parent",
        "--no-ignore-global",
        "--glob",
        "!.paintedwolf",
        "--glob",
        "!.paintedwolf/**",
    ]
    if boundary_config is not None:
        for pat in boundary_config.boundary_patterns:
            argv.extend(["--glob", f"!{pat}"])
            if "/" not in pat and "*" not in pat:
                argv.extend(["--glob", f"!{pat}/**"])
    proc = subprocess.run(argv, cwd=Path(root_dir), capture_output=True, text=True, check=False)
    if proc.returncode not in (0, 1):
        raise RuntimeError(f"reference rg --files failed (rc={proc.returncode}): {proc.stderr.strip()}")
    if proc.stderr.strip():
        raise RuntimeError(f"reference rg --files reported errors: {proc.stderr.strip()}")
    out: set[str] = set()
    for line in proc.stdout.splitlines():
        p = line.strip().removeprefix("./")
        if p:
            out.add(p)
    return out


def _reference_files_for_route(
    route: str,
    root_dir: Path,
    boundary_config: BoundaryConfig | None,
    *,
    rg_bin: str = "rg",
) -> set[str]:
    if route in ("rg_files", "grep"):
        return _walk_rg_files(root_dir, boundary_config, rg_bin=rg_bin)
    return _walk_visible_files(root_dir, boundary_config)


def run_g01_sidecar(
    sidecar: D1SidecarProcess,
    *,
    base_seed: str,
    instances: int = 200,
    boundary_config: BoundaryConfig | None = None,
) -> dict[str, object]:
    """Run G01 sidecar instances (200) + 4 hand-written edges + G01-INC-03 incident replay."""
    assert sidecar.driver is not None
    verdict_counts: Counter[str] = Counter()
    gap_counts: Counter[str] = Counter()
    route_stats: dict[str, Counter[str]] = {r: Counter() for r in G01_COMMANDS}
    gap_samples: list[dict[str, object]] = []
    defects: list[dict[str, object]] = []
    mutated_instances = 0

    rg_bin = str(getattr(sidecar, "rg_bin", "") or "rg")
    with tempfile.TemporaryDirectory(prefix="cf07-g01-") as tmp:
        tmp_path = Path(tmp)
        tree_dir = tmp_path / "moving_repo"
        selector0 = ReplaySelector(base_seed=base_seed, family_id="G01", instance_index=0)
        spec0 = generate_tree_spec(
            base_seed,
            "G01",
            0,
            TreeGenOptions(entry_count=16, max_depth=3, include_vcs=False, include_boundaries=False, include_nested_checkouts=False),
        )
        materialize_tree(spec0, tree_dir)
        project_id, root_ids = sidecar.driver.attach_project([tree_dir])
        wait_catalog_settled(sidecar.driver, project_id, root_ids[0], max_wait_s=15.0)
        writer = _MovingTreeWriter(tree_dir, seed_int=selector0.derived_seed)
        writer.start()
        try:
            sample_files = [e.path for e in spec0.entries if e.kind == "file"]
            fallback_file = sample_files[0] if sample_files else "moving/churn_0.txt"
            # Keep G01 session batches small (4 calls = 1 full find/grep/wc/summarize cycle)
            # so summarize packs never bloat the transcript or trigger background process caps.
            batch_size = 4
            for batch_start in range(0, instances, batch_size):
                batch_end = min(instances, batch_start + batch_size)
                session = AgentToolSession(sidecar, project_id)
                try:
                    for idx in range(batch_start, batch_end):
                        rng = seed_rng(base_seed, "G01", idx)
                        route = G01_COMMANDS[idx % len(G01_COMMANDS)]
                        inst_rel = f"moving/inst_{idx % 25}.txt"
                        inst_abs = tree_dir / inst_rel
                        inst_abs.parent.mkdir(parents=True, exist_ok=True)
                        line_cnt = 1 + (idx % 3)
                        inst_abs.write_text(
                            "".join(f"alpha inst_{idx} line_{ln} r={rng.randint(1, 9999)}\n" for ln in range(line_cnt)),
                            encoding="utf-8",
                        )

                        ref_before = _reference_files_for_route(route, tree_dir, boundary_config, rg_bin=rg_bin)
                        writes_before = len(writer.writes)
                        cmd = _command_for_route(route, inst_rel if route == "wc" else fallback_file)
                        call = _await_command_completion(session, session.invoke_tool("command", {"command": cmd}))
                        writes_after = len(writer.writes)
                        ref_after = _reference_files_for_route(route, tree_dir, boundary_config, rg_bin=rg_bin)
                        complete_out = (
                            _fetch_complete_stdout(session, call)
                            if route in ("find", "rg_files", "grep") and call.outcome == "completed"
                            else None
                        )

                        # Strictly > 0 background writes proves concurrent tree mutation during call.
                        mutated = writes_after > writes_before
                        if mutated:
                            mutated_instances += 1

                        ev = evaluate_g01_observation(
                            route,
                            call,
                            cold_no_complete_gen=False,
                            tree_mutated_during_call=mutated,
                            ref_files_before=ref_before,
                            ref_files_after=ref_after,
                            expected_wc_lines={line_cnt} if route == "wc" else None,
                            complete_stdout=complete_out,
                        )
                        verdict_counts[str(ev["verdict"])] += 1
                        route_stats[route][str(ev["verdict"])] += 1
                        for g in call.declared_gaps:
                            gap_counts[g] += 1
                        if call.declared_gaps and len(gap_samples) < 12:
                            gap_samples.append({"instance": idx, "route": route, "call": call.to_dict()})
                        if ev["verdict"] == "DEFECT" and len(defects) < 10:
                            defects.append({"instance": idx, "evaluation": ev, "call": call.to_dict()})
                finally:
                    session.close()
        finally:
            writer.stop()

        # 4 hand-written edges + G01-INC-03 cold boundary.
        cold_dir = tmp_path / "cold_2000_repo"
        cold_dir.mkdir(parents=True, exist_ok=True)
        for d in range(20):
            sub = cold_dir / f"pkg_{d:02d}"
            sub.mkdir(parents=True, exist_ok=True)
            for f in range(100):
                (sub / f"file_{f:03d}.txt").write_text(f"alpha cold_{d}_{f}\n", encoding="utf-8")
        cold_find_ref_files = _walk_visible_files(cold_dir, boundary_config)
        cold_rg_ref_files = _walk_rg_files(cold_dir, boundary_config, rg_bin=rg_bin)
        cold_pid, _ = sidecar.driver.attach_project([cold_dir])
        cold_index_before = sidecar.driver.get_source_index(cold_pid)
        cold_session = AgentToolSession(sidecar, cold_pid)
        edge_results: list[dict[str, object]] = []
        inc03_routes: dict[str, dict[str, object]] = {}
        any_route_warming = False
        try:
            for route in G01_COMMANDS:
                idx_snap = sidecar.driver.get_source_index(cold_pid)
                cov_list = idx_snap.get("coverage") or []
                is_warming = any(
                    isinstance(c, dict) and str(c.get("state") or "").lower() == "warming"
                    for c in cov_list
                ) or str(idx_snap.get("state") or "").lower() == "warming"
                if is_warming:
                    any_route_warming = True
                cmd = _command_for_route(route, "pkg_00/file_000.txt")
                call = _await_command_completion(cold_session, cold_session.invoke_tool("command", {"command": cmd}))
                route_cold_ref = cold_rg_ref_files if route in ("rg_files", "grep") else cold_find_ref_files
                complete_out = (
                    _fetch_complete_stdout(cold_session, call)
                    if route in ("find", "rg_files", "grep") and call.outcome == "completed"
                    else None
                )
                ev = evaluate_g01_observation(
                    route,
                    call,
                    cold_no_complete_gen=is_warming,
                    tree_mutated_during_call=False,
                    ref_files_before=route_cold_ref,
                    ref_files_after=route_cold_ref,
                    expected_wc_lines={1} if route == "wc" else None,
                    complete_stdout=complete_out,
                )
                disposition = (
                    "confirmed_cold_boundary"
                    if is_warming
                    else "unconfirmed_settled_before_invocation"
                )
                edge_rec = {
                    "edge": f"G01-edge-cold-{route}",
                    "disposition": disposition,
                    "index_before": idx_snap,
                    "observed_warming_state": is_warming,
                    "evaluation": ev,
                    "captured_call": call.to_dict(),
                }
                edge_results.append(edge_rec)
                inc03_routes[route] = edge_rec
                for g in call.declared_gaps:
                    gap_counts[g] += 1
        finally:
            cold_session.close()

    return {
        "family": "G01",
        "lane": "sidecar",
        "base_seed": base_seed,
        "planned_instances": instances,
        "executed_instances": sum(verdict_counts.values()),
        "mutated_instances": mutated_instances,
        "verdict_counts": dict(verdict_counts),
        "route_stats": {k: dict(v) for k, v in route_stats.items()},
        "declared_gap_counts": dict(gap_counts),
        "declared_gap_samples": gap_samples,
        "defects": defects,
        "edges": edge_results,
        "incident_replay": {
            "slot": "G01-INC-03",
            "sidecar_disposition": (
                "confirmed_cold_boundary"
                if any_route_warming
                else "unconfirmed_sidecar_settled_during_session_boot_see_inprocess_evidence"
            ),
            "limitation": (
                "Sidecar session boot and turn admission take ~1.5-2s, allowing a 2,000-file "
                "tree to finish initial scan before tool dispatch; see typed in-process G01 "
                "barrier and real-route evidence for deterministic completed_generation=0 proof."
            ),
            "cold_tree_files": len(cold_find_ref_files),
            "initial_index_snapshot": cold_index_before,
            "routes": inc03_routes,
        },
    }
