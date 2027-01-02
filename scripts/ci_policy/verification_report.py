"""Receipt interpretation and hosted failure summaries."""
import json
import os
from pathlib import Path
import re
import subprocess
import time

from artifact_paths import artifact_root
from ci_policy.evidence import failure_signature
from ci_policy.step_summary import STEP_SUMMARY_MAX_BYTES, append_summary
from ci_policy import memory_budgets, retained_go_failures

ROOT = Path(__file__).resolve().parents[2]
EXCERPT_LINES = 60
TOP_MEMORY_PACKAGES = 10
KIB = 1024
MIB = 1024 * 1024
EXCERPT_MAX_BYTES = 16 * KIB
EXCERPT_LINE_MAX_BYTES = 4 * KIB
LINE_TRUNCATED_SUFFIX = " ... [line truncated]"
EXCERPT_TRUNCATED_NOTE = "[output truncated; full evidence is preserved in the uploaded verification artifacts]"
FALLBACK_SUMMARY = "\n".join([
    "### Verification summary",
    "",
    "Summary omitted to stay within the step summary size limit; full evidence is preserved in the uploaded verification artifacts.",
    "",
])
GO_PROGRESS = re.compile(r"^=== (RUN|PAUSE|CONT|NAME)\b|^\s*--- (PASS|SKIP):")


def failures(root):
    """Stages and packages this job's receipts did not pass, with the tests a digest named."""
    found = []
    for receipt in sorted((root / "verification").glob("*/[0-9]*.json")):
        if receipt.name.endswith(".progress.json"):
            continue
        record = json.loads(receipt.read_text())
        if record.get("status") == "passed":
            continue
        stages = [{"stage": evidence["stage"], "subject": subject, "status": result.get("status"), "exit_code": result.get("exit_code"),
                   "tests": result.get("tests", []), "output": result.get("output"), "log": result.get("log"), "resource_limit": result.get("resource_limit")}
                  for evidence in record.get("evidence", [])
                  for subject, result in evidence.get("results", {}).items() if result.get("status") != "passed"]
        # A run stopped before any stage reported, such as a cancellation, has only the receipt's reason.
        found += stages or [{"stage": ", ".join(record.get("names", [])), "subject": "", "status": record.get("status"),
                             "tests": [], "output": None, "log": None, "reason": record.get("reason")}]
        found += retained_go_failures.failures(root, record, stages)
    for batch_dir in sorted((root / "verification").glob("*")):
        if not batch_dir.is_dir() or (batch_dir / "finished.json").exists():
            continue
        if any(not p.name.endswith(".progress.json") for p in batch_dir.glob("[0-9]*.json")):
            continue
        stage_logs = sorted(batch_dir.glob("stage-*.log"))
        if not stage_logs:
            continue
        plan_path = batch_dir / "plan.json"
        plan_data = json.loads(plan_path.read_text()) if plan_path.is_file() else {}
        names = [name for req in plan_data.get("requests", []) for name in (req.get("plan", {}).get("names") or ())]
        stage_name = ", ".join(dict.fromkeys(names)) or stage_logs[-1].stem
        found.append({
            "stage": stage_name, "subject": stage_logs[-1].stem, "status": "unverified",
            "exit_code": None, "tests": [], "output": None, "log": str(stage_logs[-1]),
            "reason": "Stage did not finish before the job stopped",
        })
    return found


def passed_stages(root):
    """Stages whose receipts recorded a complete pass before the job stopped."""
    passed = []
    for receipt in sorted((root / "verification").glob("*/[0-9]*.json")):
        if receipt.name.endswith(".progress.json"):
            continue
        record = json.loads(receipt.read_text())
        for evidence in record.get("evidence", []):
            results = evidence.get("results", {})
            if results and all(result.get("status") == "passed" for result in results.values()):
                if evidence["stage"] not in passed:
                    passed.append(evidence["stage"])
    return passed


def package_memory(root):
    """Peak RSS observations recorded in this job's verification receipts, closest to ceiling first."""
    measured = {}
    unavailable = set()
    for receipt in sorted((root / "verification").glob("*/[0-9]*.json")):
        if receipt.name.endswith(".progress.json"):
            continue
        record = json.loads(receipt.read_text())
        for evidence in record.get("evidence", []):
            stage = evidence.get("stage", "")
            for subject, result in evidence.get("results", {}).items():
                memory = result.get("memory")
                if not isinstance(memory, dict):
                    continue
                key = (stage, subject)
                peak = memory.get("peak_bytes")
                limit = memory.get("limit_bytes")
                ratio = memory.get("ratio")
                if type(peak) is int and type(limit) is int and limit > 0 and type(ratio) in (int, float):
                    entry = {
                        "stage": stage, "package": subject, "peak_bytes": peak, "limit_bytes": limit,
                        "ratio": float(ratio), "source": str(memory.get("source") or "unknown"),
                        "lower_bound": bool(memory.get("lower_bound")),
                    }
                    previous = measured.get(key)
                    if previous is None or (entry["ratio"], entry["peak_bytes"]) > (previous["ratio"], previous["peak_bytes"]):
                        measured[key] = entry
                    unavailable.discard(key)
                elif key not in measured:
                    unavailable.add(key)
    ranked = sorted(measured.values(), key=lambda row: (-row["ratio"], -row["peak_bytes"], row["stage"], row["package"]))
    return ranked, len(unavailable)


def package_launch(root):
    """Bounded package planning and launch attribution recorded in ci/timings.json."""
    path = root / "ci" / "timings.json"
    try:
        data = json.loads(path.read_text())
    except (OSError, ValueError):
        return None
    launch = data.get("launch") if isinstance(data, dict) else None
    return launch if isinstance(launch, dict) else None


def launch_summary_lines(launch):
    if not isinstance(launch, dict):
        return []
    selected = launch.get("selected")
    measured = launch.get("measured")
    unmeasured = launch.get("unmeasured")
    launched = launch.get("launched")
    lines = ["#### Package launch", ""]
    counts = []
    if type(selected) is int and type(measured) is int and type(unmeasured) is int:
        counts += [f"{selected} selected", f"{measured} measured", f"{unmeasured} unmeasured"]
    else:
        counts.append("plan unavailable")
    if type(launched) is int:
        counts.append(f"{launched} launched")
    else:
        counts.append("launch stream unavailable")
    lines += [", ".join(counts) + ".", ""]
    largest = launch.get("largest")
    if isinstance(largest, dict) and isinstance(largest.get("package"), str):
        planned = str(largest["planned_rank"]) if type(largest.get("planned_rank")) is int else "unavailable"
        observed = str(largest["observed_rank"]) if type(largest.get("observed_rank")) is int else "unavailable"
        offset_val = largest.get("start_offset")
        offset = f"{offset_val:.3f}s" if type(offset_val) in (int, float) else "unavailable"
        seconds_val = largest.get("seconds")
        duration = f"{seconds_val:.3f}s" if type(seconds_val) in (int, float) else "unavailable"
        lines += [
            "| Largest package | Planned rank | Observed rank | Start offset | Duration |",
            "|---|---:|---:|---:|---:|",
            f"| `{largest['package']}` | {planned} | {observed} | {offset} | {duration} |",
            "",
        ]
    return lines


def memory_summary_lines(measured, unavailable_count, limit=TOP_MEMORY_PACKAGES):
    if not measured and not unavailable_count:
        return []
    lines = ["#### Peak package memory", ""]
    if measured:
        lines += ["| Stage | Package | Peak | Ceiling | Share | Source |",
                  "|---|---|---:|---:|---:|---|"]
        for row in measured[:limit]:
            source = f"`{row['source']}` (lower bound)" if row["lower_bound"] else f"`{row['source']}`"
            lines.append(f"| `{row['stage']}` | `{row['package']}` | {row['peak_bytes'] / MIB:.1f} MiB | "
                         f"{row['limit_bytes'] / MIB:.1f} MiB | {row['ratio'] * 100:.1f}% | {source} |")
        lines.append("")
    if unavailable_count:
        noun = "package" if unavailable_count == 1 else "packages"
        lines += [f"{unavailable_count} {noun} had unavailable memory observations.", ""]
    return lines


def _utf8_len(text):
    return len(text.encode("utf-8"))


def _lines_bytes(lines):
    return _utf8_len("\n".join(lines)) if lines else 0


def _truncate_utf8(text, max_bytes, suffix=""):
    """Truncate text to at most max_bytes UTF-8 bytes on a valid character boundary."""
    raw = text.encode("utf-8")
    if len(raw) <= max_bytes:
        return text, False
    if max_bytes <= 0:
        return "", True
    suffix_raw = suffix.encode("utf-8")
    if len(suffix_raw) >= max_bytes:
        return suffix_raw[:max_bytes].decode("utf-8", errors="ignore"), True
    kept = raw[: max_bytes - len(suffix_raw)].decode("utf-8", errors="ignore")
    return kept + suffix, True


def _code_fence(lines):
    """Return a backtick fence longer than any backtick run in lines."""
    longest = 0
    for line in lines:
        for match in re.finditer(r"`+", line):
            longest = max(longest, len(match.group(0)))
    return "`" * max(3, longest + 1)


def _fit_lines(lines, budget, tail=False):
    ordered = reversed(lines) if tail else lines
    kept = []
    used = 0
    for line in ordered:
        sep = 1 if kept else 0
        line_bytes = _utf8_len(line)
        if used + sep + line_bytes <= budget:
            kept.append(line)
            used += sep + line_bytes
        else:
            if not kept:
                base = line.removesuffix(LINE_TRUNCATED_SUFFIX)
                clipped, _ = _truncate_utf8(base, budget, suffix=LINE_TRUNCATED_SUFFIX)
                if clipped:
                    kept.append(clipped)
            break
    if tail:
        kept.reverse()
    return kept


def excerpt(failure, max_bytes=EXCERPT_MAX_BYTES, max_line_bytes=EXCERPT_LINE_MAX_BYTES):
    """The digest's failure output, or the end of the stage log when no digest isolated one."""
    for key, tail in (("output", False), ("log", True)):
        path = failure.get(key)
        if not (path and Path(path).is_file()):
            continue
        raw_lines = [line for line in Path(path).read_text(errors="replace").splitlines() if not GO_PROGRESS.match(line)]
        selected = raw_lines[-EXCERPT_LINES:] if tail else raw_lines[:EXCERPT_LINES]
        if not selected:
            return []
        line_cap = min(max_line_bytes, max_bytes)
        bounded = []
        truncated = False
        for line in selected:
            clipped, was_clipped = _truncate_utf8(line, line_cap, suffix=LINE_TRUNCATED_SUFFIX)
            bounded.append(clipped)
            truncated = truncated or was_clipped
        total_bytes = _lines_bytes(bounded)
        if total_bytes <= max_bytes and not truncated:
            return bounded
        notice = EXCERPT_TRUNCATED_NOTE
        notice_bytes = _utf8_len(notice)
        if total_bytes <= max_bytes and total_bytes + 1 + notice_bytes <= max_bytes:
            return [*bounded, notice]
        budget = max_bytes - notice_bytes - 1
        if budget <= 0:
            note_only, _ = _truncate_utf8(notice, max_bytes)
            return [note_only] if note_only else []
        kept = _fit_lines(bounded, budget, tail=tail)
        return [notice, *kept] if tail else [*kept, notice]
    return []


def named_subject(failure):
    """The failing package, or nothing for a stage that reports as a single task."""
    return failure["subject"] if failure["subject"] not in {"", "task"} else ""


def annotation(failure):
    """A workflow error the pull request's checks show without opening the log."""
    message = ": ".join(part for part in (named_subject(failure), ", ".join(failure["tests"])) if part)
    message = message or failure.get("reason") or "see the job summary"
    return f"::error title={failure['stage']} {failure['status']}::{message}".replace("\n", "%0A")


def _failure_heading(failure):
    subject = f" · `{named_subject(failure)}`" if named_subject(failure) else ""
    tests = ", ".join(f"`{test}`" for test in failure["tests"])
    reason = f" ({failure['reason']})" if failure.get("reason") else ""
    heading = f"- **{failure['status']}** `{failure['stage']}`{subject}" + (f": {tests}" if tests else "") + reason
    clipped, _ = _truncate_utf8(heading, EXCERPT_LINE_MAX_BYTES, suffix=LINE_TRUNCATED_SUFFIX)
    return clipped


def _wrap_excerpt(heading, body):
    if not body:
        return [heading]
    fence = _code_fence(body)
    return [
        heading,
        "  <details><summary>Output</summary>",
        "",
        f"  {fence}text",
        *(f"  {line}" for line in body),
        f"  {fence}",
        "  </details>",
    ]


def summary_lines(failure, max_excerpt_bytes=EXCERPT_MAX_BYTES):
    heading = _failure_heading(failure)
    body = excerpt(failure, max_bytes=max_excerpt_bytes)
    return _wrap_excerpt(heading, body)


def _summary_truncation_notice(omitted_failures):
    if omitted_failures > 0:
        noun = "failure" if omitted_failures == 1 else "failures"
        return (f"_{omitted_failures} additional {noun} omitted to stay within the step summary size limit; "
                "full evidence is preserved in the uploaded verification artifacts._")
    return ("_Some failure output was truncated to stay within the step summary size limit; "
            "full evidence is preserved in the uploaded verification artifacts._")


def _fallback_summary(max_bytes):
    return FALLBACK_SUMMARY if _utf8_len(FALLBACK_SUMMARY) <= max_bytes else ""


def render_summary(status, record, found, measured, unavailable_count, launch=None, max_bytes=STEP_SUMMARY_MAX_BYTES):
    """Render a UTF-8 byte-bounded Markdown step summary from measured sections."""
    header = [f"### Verification: {status}", ""]
    if record:
        elapsed = (record.get("finished_at", time.time()) - record["started_at"]) / 60
        header += [f"Targets: `{', '.join(record['targets'])}`", "", f"Elapsed: {elapsed:.1f} minutes.", ""]
        if record["status"] == "running":
            header += ["The task invocation did not return a verdict; inspect the retained evidence.", ""]
    else:
        header += ["No catalog task invocation was recorded; inspect the setup or custom job steps.", ""]
    launch_section = launch_summary_lines(launch)
    memory_section = memory_summary_lines(measured, unavailable_count)
    artifact_footer = ["Receipts, stage logs, and available reports are retained with this job's artifacts.", ""]
    if _lines_bytes([*header, *artifact_footer]) > max_bytes:
        return _fallback_summary(max_bytes)
    footer = list(artifact_footer)
    for section in (memory_section, launch_section):
        if section and _lines_bytes([*header, *section, *footer]) <= max_bytes:
            footer = [*section, *footer]
    if not found:
        return "\n".join([*header, *footer])
    not_passed_header = ["#### Not passed", ""]
    notice_reserve = 1 + max(
        _utf8_len(_summary_truncation_notice(len(found))),
        _utf8_len(_summary_truncation_notice(0)),
    )
    lines = [*header, *not_passed_header]
    used_bytes = _lines_bytes(lines)
    tail_reserve = 1 + 1 + _lines_bytes(footer)
    if used_bytes + notice_reserve + tail_reserve > max_bytes:
        footer = artifact_footer
        tail_reserve = 1 + 1 + _lines_bytes(footer)
        if used_bytes + notice_reserve + tail_reserve > max_bytes:
            return _fallback_summary(max_bytes)
    rendered = [summary_lines(failure) for failure in found]
    heading_costs = [1 + _utf8_len(block[0]) for block in rendered]
    remaining_headings = sum(heading_costs)
    summary_truncated = False
    omitted_failures = 0
    for index, (block, heading_cost) in enumerate(zip(rendered, heading_costs)):
        remaining_headings -= heading_cost
        available = max_bytes - used_bytes - tail_reserve - notice_reserve
        if heading_cost > available:
            omitted_failures = len(found) - index
            summary_truncated = True
            break
        block_cost = 1 + _lines_bytes(block)
        if block_cost <= available - remaining_headings:
            chosen = block
        else:
            chosen = [block[0]]
            if len(block) > 1:
                summary_truncated = True
        lines += chosen
        used_bytes += 1 + _lines_bytes(chosen)
    if summary_truncated:
        lines.append(_summary_truncation_notice(omitted_failures))
    lines.append("")
    lines += footer
    return "\n".join(lines)


def source():
    """The commit and tree this job checked out; a run dispatched on a named commit verifies that one."""
    revision = lambda name: subprocess.check_output(["git", "rev-parse", name], cwd=ROOT, text=True).strip()
    return {"sha": revision("HEAD"), "tree": revision("HEAD^{tree}")}


def report(status):
    root = artifact_root(ROOT)
    path = root / "ci" / "run.json"
    record = json.loads(path.read_text()) if path.exists() else {}
    found = failures(root)
    for failure in found:
        failure["signature"] = failure_signature(failure)
    (root / "ci").mkdir(parents=True, exist_ok=True)
    (root / "ci" / "failures.json").write_text(json.dumps(found, indent=2) + "\n")
    src = source()
    (root / "ci" / "source.json").write_text(json.dumps(src, indent=2) + "\n")
    measured_obs, unavailable_obs = memory_budgets.latest_observations(root, src["tree"])
    if measured_obs or unavailable_obs:
        lanes = sorted({obs["lane"] for obs in measured_obs.values()} | set(unavailable_obs))
        memory_payload = {
            "schema_version": 1,
            "source_sha": src["sha"],
            "source_tree": src["tree"],
            "status": status,
            "lanes": lanes,
            "observations": [obs for _, obs in sorted(measured_obs.items())],
            "unavailable": unavailable_obs,
        }
        (root / "ci" / "memory.json").write_text(json.dumps(memory_payload, indent=2) + "\n")
    if record:
        record["passed_stages"] = passed_stages(root)
        path.write_text(json.dumps(record, indent=2) + "\n")
    for failure in found:
        print("\n".join([annotation(failure), *excerpt(failure), ""]), flush=True)
    measured, unavailable_count = package_memory(root)
    launch = package_launch(root)
    append_summary(os.environ["GITHUB_STEP_SUMMARY"], lambda remaining: render_summary(
        status, record, found, measured, unavailable_count, launch=launch, max_bytes=remaining))
