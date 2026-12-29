"""Reconcile Snib invariant suite evidence across binaries and shards into CI summaries and artifacts.

Informational only: never introduces a new structural percentage gate, and preserves existing
test failures for rule violations or missing fixture enrollment.
"""

import argparse
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile

ROOT = Path(__file__).resolve().parent.parent
DEFAULT_EXPECTED_SUITES = ("invariants", "promptrender")
LIMITATIONS = [
    "Structural invariant evidence is reported separately from runtime Go statement coverage and carries no new percentage gate.",
    "Rule-level fixture enrollment is established only by an unfiltered, passing snibtest.Run under the verified dependency contract; filtered runs, repository evaluation alone, or fixture file presence do not prove enrollment.",
    "Multi-check rules do not claim per-check fixture proof; granularity is at most rule-level.",
    "Changed files without explicit invariant scope or direct evidence are labeled unknown; parsing, anchors, or naming never imply file protection.",
]


def _git_revision(repo=ROOT):
    try:
        result = subprocess.run(["git", "rev-parse", "HEAD"], cwd=repo, capture_output=True, text=True)
    except OSError:
        return ""
    return result.stdout.strip() if result.returncode == 0 else ""


def _git_working_tree_status(repo=ROOT):
    """Return 'clean', 'dirty', or 'unknown' when git status fails."""
    try:
        result = subprocess.run(["git", "status", "--porcelain"], cwd=repo, capture_output=True, text=True)
    except OSError:
        return "unknown"
    if result.returncode != 0:
        return "unknown"
    return "dirty" if result.stdout.strip() else "clean"


def _git_changed_files(base, repo=ROOT):
    """Return (status, files) where status is 'none', 'available', or 'unavailable'."""
    if not base:
        return "none", []
    try:
        result = subprocess.run(["git", "diff", "--name-only", f"{base}...HEAD"], cwd=repo, capture_output=True, text=True)
    except OSError:
        return "unavailable", []
    if result.returncode != 0:
        return "unavailable", []
    return "available", [line.strip() for line in result.stdout.splitlines() if line.strip()]


def _suite_signature(suite_record):
    """Canonical comparable snapshot of outcomes for duplicate-shard conflict detection."""
    sig = {}
    for fam in suite_record.get("families", []):
        for rule in fam.get("rules", []):
            sig[rule["id"]] = (
                rule.get("evaluated", False),
                rule.get("outcome", "not_evaluated"),
                rule.get("violation_count", 0),
                rule.get("missing_anchor_count", 0),
                rule.get("stale_exemption_count", 0),
            )
    active_filters = tuple(sorted((suite_record.get("active_filters") or {}).items()))
    return (
        suite_record.get("filtered", False),
        active_filters,
        suite_record.get("exit_code", 0),
        suite_record.get("fixture_evidence_status", "unknown"),
        tuple(sorted(sig.items())),
    )


def _summarize_suite(suite_name, records, expected_revision=None):
    if not records:
        return {
            "suite": suite_name,
            "status": "missing",
            "fixture_evidence_status": "missing",
            "fixture_evidence_granularity": "none",
            "shards": [],
            "revisions": [],
            "selections": [],
            "missing_revision": False,
            "revision_mismatch": False,
            "duplicate_shards": False,
            "conflicting_shards": False,
            "declared_rules": 0,
            "evaluated_rules": 0,
            "passed_rules": 0,
            "violated_rules": 0,
            "error_rules": 0,
            "not_evaluated_rules": 0,
            "total_exemptions": 0,
            "families": [],
        }

    shards = sorted({r.get("shard") or "unsharded" for r in records})
    revisions = sorted({str(r.get("revision") or "").strip() for r in records if str(r.get("revision") or "").strip()})
    selections = sorted({r["selection"] for r in records if r.get("selection")})
    missing_revision = any(not str(r.get("revision") or "").strip() for r in records)
    revision_mismatch = (
        len(revisions) > 1
        or (bool(expected_revision) and bool(revisions) and any(rev != expected_revision for rev in revisions))
    )
    duplicate_shards = len(records) > 1
    signatures = {_suite_signature(r) for r in records}
    conflicting_shards = len(signatures) > 1

    primary = records[0]
    families_out = []
    declared = evaluated = passed = violated = errored = not_eval = exemptions = 0
    for fam in primary.get("families", []):
        f_declared = f_eval = f_pass = f_viol = f_err = f_not_eval = f_exempt = 0
        rules_out = []
        for rule in fam.get("rules", []):
            f_declared += 1
            f_exempt += int(rule.get("exemption_count", 0))
            outcome = rule.get("outcome", "not_evaluated")
            is_eval = bool(rule.get("evaluated", False))
            if is_eval:
                f_eval += 1
                if outcome == "passed":
                    f_pass += 1
                elif outcome == "error":
                    f_err += 1
                else:
                    f_viol += 1
            else:
                f_not_eval += 1
            rules_out.append({
                "id": rule["id"],
                "name": rule["name"],
                "evaluated": is_eval,
                "outcome": outcome,
                "violation_count": int(rule.get("violation_count", 0)),
                "missing_anchor_count": int(rule.get("missing_anchor_count", 0)),
                "stale_exemption_count": int(rule.get("stale_exemption_count", 0)),
                "exemption_count": int(rule.get("exemption_count", 0)),
                "exemption_keys": list(rule.get("exemption_keys", [])),
            })
        declared += f_declared
        evaluated += f_eval
        passed += f_pass
        violated += f_viol
        errored += f_err
        not_eval += f_not_eval
        exemptions += f_exempt
        families_out.append({
            "name": fam["name"],
            "declared_rules": f_declared,
            "evaluated_rules": f_eval,
            "passed_rules": f_pass,
            "violated_rules": f_viol,
            "error_rules": f_err,
            "not_evaluated_rules": f_not_eval,
            "exemptions": f_exempt,
            "rules": rules_out,
        })

    filtered = any(r.get("filtered", False) for r in records)
    exit_codes = [int(r.get("exit_code", 0)) for r in records]
    if conflicting_shards or revision_mismatch or missing_revision:
        status = "unknown"
        fixture_status = "unknown"
    elif declared == 0:
        status = "missing"
        fixture_status = "missing"
    elif errored > 0 or violated > 0 or any(c != 0 for c in exit_codes):
        status = "failed"
        fixture_status = "unknown"
    elif filtered or evaluated < declared:
        status = "partial"
        fixture_status = "partial" if primary.get("snibtest_enrollment_enforced") else "unknown"
    else:
        status = "verified"
        fixture_status = primary.get("fixture_evidence_status", "unknown")

    return {
        "suite": suite_name,
        "package": primary.get("package", ""),
        "status": status,
        "filtered": filtered,
        "active_filters": primary.get("active_filters") or {},
        "exit_code": max(exit_codes) if exit_codes else 0,
        "snibtest_enrollment_enforced": bool(primary.get("snibtest_enrollment_enforced", False)),
        "fixture_evidence_granularity": primary.get("fixture_evidence_granularity", "none"),
        "fixture_evidence_status": fixture_status,
        "shards": shards,
        "revisions": revisions,
        "selections": selections,
        "missing_revision": missing_revision,
        "revision_mismatch": revision_mismatch,
        "shard_records": len(records),
        "duplicate_shards": duplicate_shards,
        "conflicting_shards": conflicting_shards,
        "declared_rules": declared,
        "evaluated_rules": evaluated,
        "passed_rules": passed,
        "violated_rules": violated,
        "error_rules": errored,
        "not_evaluated_rules": not_eval,
        "total_exemptions": exemptions,
        "families": families_out,
    }


def _map_changed_files(changed_files, explicit_scopes=None):
    """Map changed files ONLY where explicit scope establishes a relationship; label unmapped unknown."""
    mapped = []
    for path in sorted(set(changed_files)):
        matched = sorted(rule_id for rule_id, scopes in (explicit_scopes or {}).items()
                         if any(path == scope or path.startswith(scope.rstrip("/") + "/") for scope in scopes))
        if matched:
            mapped.append({"path": path, "status": "mapped", "rules": matched})
        else:
            mapped.append({"path": path, "status": "unknown", "rules": []})
    return mapped


def reconcile(evidence_dir, *, expected_suites=DEFAULT_EXPECTED_SUITES, revision=None, selection="",
              changed_files=None, changed_files_status=None, explicit_scopes=None, working_tree_status="clean"):
    """Reconcile all suite/shard JSON files in evidence_dir into one structured report."""
    by_suite = {}
    directory = Path(evidence_dir)
    if directory.is_dir():
        for file_path in sorted(directory.glob("*.json")):
            data = json.loads(file_path.read_text(encoding="utf-8"))
            suite_name = data.get("suite")
            if not suite_name:
                continue
            by_suite.setdefault(suite_name, []).append(data)

    all_suite_names = list(expected_suites)
    for extra in sorted(by_suite):
        if extra not in all_suite_names:
            all_suite_names.append(extra)

    expected_rev = revision if revision is not None else _git_revision()
    suites = [_summarize_suite(name, by_suite.get(name, []), expected_revision=expected_rev) for name in all_suite_names]
    statuses = {s["status"] for s in suites}
    if not by_suite:
        overall_status = "missing"
    elif "failed" in statuses:
        overall_status = "failed"
    elif "unknown" in statuses:
        overall_status = "unknown"
    elif "missing" in statuses or "partial" in statuses:
        overall_status = "partial"
    else:
        overall_status = "verified"

    fixture_statuses = {s["fixture_evidence_status"] for s in suites}
    if not by_suite:
        overall_fixture = "missing"
    elif fixture_statuses == {"verified"}:
        overall_fixture = "verified"
    elif "missing" in fixture_statuses:
        overall_fixture = "missing"
    elif "partial" in fixture_statuses:
        overall_fixture = "partial"
    else:
        overall_fixture = "unknown"

    if changed_files_status is None:
        changed_files_status = "available" if changed_files is not None else "none"
    mapped_changes = [] if changed_files_status == "unavailable" else _map_changed_files(changed_files or [], explicit_scopes)

    return {
        "schema_version": 1,
        "informational_only": True,
        "revision": expected_rev or "unknown",
        "working_tree_status": working_tree_status,
        "selection": selection,
        "expected_suites": list(expected_suites),
        "overall_status": overall_status,
        "overall_fixture_evidence": overall_fixture,
        "totals": {
            "declared_rules": sum(s["declared_rules"] for s in suites),
            "evaluated_rules": sum(s["evaluated_rules"] for s in suites),
            "passed_rules": sum(s["passed_rules"] for s in suites),
            "violated_rules": sum(s["violated_rules"] for s in suites),
            "error_rules": sum(s["error_rules"] for s in suites),
            "not_evaluated_rules": sum(s["not_evaluated_rules"] for s in suites),
            "exemptions": sum(s["total_exemptions"] for s in suites),
        },
        "suites": suites,
        "changed_files_status": changed_files_status,
        "changed_files": mapped_changes,
        "limitations": LIMITATIONS,
    }


def render_markdown(report):
    totals = report["totals"]
    wt_status = report.get("working_tree_status", "unknown")
    tree_note = {
        "clean": "clean",
        "dirty": "uncommitted changes present",
        "unknown": "unknown",
    }.get(wt_status, "unknown")
    lines = [
        "## Invariant Evidence Report (Informational)",
        "",
        f"- **Revision:** `{report['revision']}` ({tree_note})",
        f"- **Evaluation status:** `{report['overall_status']}`",
        f"- **Fixture enrollment evidence:** `{report['overall_fixture_evidence']}`",
        f"- **Rules:** {totals['evaluated_rules']}/{totals['declared_rules']} evaluated "
        f"({totals['passed_rules']} passed, {totals['violated_rules']} violated, "
        f"{totals['error_rules']} errors, {totals['exemptions']} exemptions)",
        "",
        "| Suite | Status | Fixture Evidence | Granularity | Rules Evaluated | Violations | Errors | Exemptions | Shards |",
        "| --- | --- | --- | --- | --- | --- | --- | --- | --- |",
    ]
    for s in report["suites"]:
        shard_note = ", ".join(s["shards"]) if s["shards"] else "none"
        if s["conflicting_shards"]:
            shard_note += " (CONFLICT)"
        elif s["duplicate_shards"]:
            shard_note += " (duplicate)"
        lines.append(
            f"| `{s['suite']}` | `{s['status']}` | `{s['fixture_evidence_status']}` | "
            f"`{s['fixture_evidence_granularity']}` | {s['evaluated_rules']}/{s['declared_rules']} | "
            f"{s['violated_rules']} | {s['error_rules']} | {s['total_exemptions']} | {shard_note} |"
        )
    cf_status = report.get("changed_files_status", "none")
    if cf_status == "unavailable":
        lines.extend([
            "",
            "### Changed Code Mapping: unavailable (git diff failed)",
        ])
    elif report.get("changed_files"):
        mapped = sum(1 for item in report["changed_files"] if item["status"] == "mapped")
        unknown = sum(1 for item in report["changed_files"] if item["status"] == "unknown")
        lines.extend([
            "",
            f"### Changed Code Mapping ({mapped} explicitly mapped, {unknown} unknown)",
        ])
    lines.extend(["", "### Limitations"])
    for item in report["limitations"]:
        lines.append(f"- {item}")
    lines.append("")
    return "\n".join(lines)


def main(arguments):
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest="command", required=True)

    rec = sub.add_parser("reconcile", help="Reconcile suite evidence JSON files into summary + artifact")
    rec.add_argument("--evidence-dir", required=True)
    rec.add_argument("--expected-suites", default=",".join(DEFAULT_EXPECTED_SUITES))
    rec.add_argument("--output-json", required=True)
    rec.add_argument("--output-md", default="")
    rec.add_argument("--revision", default="")
    rec.add_argument("--selection", default="")
    rec.add_argument("--change-base", default="", help="Git base ref for changed-file mapping")
    rec.add_argument("--step-summary", action="store_true", help="Append markdown summary to GITHUB_STEP_SUMMARY")

    loc = sub.add_parser("collect-local", help="Run invariant suites via ./task and generate local evidence report")
    loc.add_argument("--output-dir", default="", help="Directory for invariant-evidence.json and .md")
    loc.add_argument("--change-base", default="", help="Optional git base ref for changed-file mapping")

    args = parser.parse_args(arguments)
    if args.command == "collect-local":
        out_dir = Path(args.output_dir) if args.output_dir else ROOT / ".cache" / "invariant-evidence"
        out_dir.mkdir(parents=True, exist_ok=True)
        rev = _git_revision()
        wt_status = _git_working_tree_status()
        cf_status, changed = _git_changed_files(args.change_base)
        selection = "./test/contract/invariants ./test/contract/invariants/promptrender"
        with tempfile.TemporaryDirectory(prefix="pw-invariant-evidence-") as tmp:
            env = {
                **os.environ,
                "PW_INVARIANT_EVIDENCE_DIR": tmp,
                "PW_INVARIANT_EVIDENCE_REVISION": rev,
                "PW_INVARIANT_EVIDENCE_SELECTION": selection,
            }
            code = subprocess.call(
                ["./task", "test:contract", "--", "./test/contract/invariants", "./test/contract/invariants/promptrender"],
                cwd=ROOT,
                env=env,
            )
            report = reconcile(
                tmp,
                revision=rev,
                selection=selection,
                changed_files=changed,
                changed_files_status=cf_status,
                working_tree_status=wt_status,
            )
            md = render_markdown(report)
            (out_dir / "invariant-evidence.json").write_text(json.dumps(report, indent=2) + "\n", encoding="utf-8")
            (out_dir / "invariant-evidence.md").write_text(md, encoding="utf-8")
            print(md)
            return code

    expected = tuple(s.strip() for s in args.expected_suites.split(",") if s.strip())
    cf_status, changed = _git_changed_files(args.change_base)
    report = reconcile(
        args.evidence_dir,
        expected_suites=expected,
        revision=args.revision or None,
        selection=args.selection,
        changed_files=changed,
        changed_files_status=cf_status,
        working_tree_status=_git_working_tree_status(),
    )
    out_json = Path(args.output_json)
    out_json.parent.mkdir(parents=True, exist_ok=True)
    out_json.write_text(json.dumps(report, indent=2) + "\n", encoding="utf-8")
    md = render_markdown(report)
    if args.output_md:
        out_md = Path(args.output_md)
        out_md.parent.mkdir(parents=True, exist_ok=True)
        out_md.write_text(md, encoding="utf-8")
    if args.step_summary and os.environ.get("GITHUB_STEP_SUMMARY"):
        with Path(os.environ["GITHUB_STEP_SUMMARY"]).open("a", encoding="utf-8") as stream:
            stream.write(md + "\n")
    return 0


if __name__ == "__main__":
    raise SystemExit(main(sys.argv[1:]))
