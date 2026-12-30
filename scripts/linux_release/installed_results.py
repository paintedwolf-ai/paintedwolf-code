"""Admit complete installed Linux campaigns against the shared support matrix."""

from __future__ import annotations

import argparse
import json
from pathlib import Path
import sys
import time

from scripts.artifact_paths import artifact_root

from . import installed_evidence as evidence
from .installed_evidence import STATUSES, coverage
from .support_matrix import CATALOG, expand, variants as planned_variants_for


def outcome(value: object) -> str:
    if not isinstance(value, str) or value not in STATUSES:
        raise ValueError("unknown case/result status")
    return value


def _read_target_variant(path: Path, filename: str) -> tuple[str | None, str | None]:
    try:
        doc = json.loads(path.read_text(encoding="utf-8"))
    except (OSError, ValueError):
        return None, "is unreadable"
    if not isinstance(doc, dict):
        return None, "must be a JSON object"
    if filename == "variant.json":
        variant = doc.get("variant")
        variant_id = variant.get("id") if isinstance(variant, dict) else None
    else:
        variant_id = doc.get("variant_id")
    if not isinstance(variant_id, str) or not variant_id:
        return None, "is missing a valid variant_id"
    return variant_id, None


def _validate_case_journal(
    path: Path,
    *,
    source_commit: str,
    artifact: dict,
    environment_id: str,
    planned_variants: set[str],
    capability: str,
    case_id: str,
    case_status: str,
    require_binding: bool = True,
) -> tuple[list[str], str | None, bool]:
    errors: list[str] = []
    try:
        journal = json.loads(path.read_text(encoding="utf-8"))
    except (OSError, ValueError):
        return ["execution.json is unreadable"], None, False
    if not isinstance(journal, dict):
        return ["execution.json must be a JSON object"], None, False
    if journal.get("source_commit") != source_commit:
        errors.append("execution.json source_commit differs from campaign")
    if journal.get("artifact") != artifact:
        errors.append("execution.json artifact record/checksum differs from final artifact")
    if journal.get("capability") != capability or journal.get("case") != case_id:
        errors.append("execution.json case identity differs from case")
    rec_variant: str | None = None
    if require_binding:
        rec_env = journal.get("environment_id")
        if rec_env != environment_id:
            errors.append("execution.json environment_id differs from row environment")
        raw_variant = journal.get("variant_id")
        if not isinstance(raw_variant, str) or raw_variant not in planned_variants:
            errors.append("execution.json variant_id is missing or not planned for row")
        else:
            rec_variant = raw_variant
    raw_status = journal.get("status")
    record_failed = False
    if not isinstance(raw_status, str) or raw_status not in STATUSES:
        errors.append("execution.json status is invalid")
    else:
        if raw_status == "failed":
            record_failed = True
        if case_status == "passed" and raw_status != "passed":
            errors.append(f"execution.json status {raw_status} differs from passed case status")
        elif case_status != "failed" and raw_status == "failed":
            errors.append("execution.json status failed conflicts with non-failed case status")
    return errors, rec_variant, record_failed


def case_results(
    raw: object,
    required: list[str],
    root: Path,
    *,
    source_commit: str,
    artifact: dict,
    environment_id: str,
    planned_variants: set[str],
    capability: str,
) -> tuple[list[str], bool]:
    if not isinstance(raw, list):
        raise ValueError("cases must be a list")
    seen, errors, any_record_failed = set(), [], False
    for value in raw:
        case = evidence.object_fields(value, evidence.CaseResult.__required_keys__)
        key = case["id"]
        if not isinstance(key, str) or key not in required or key in seen:
            raise ValueError("unknown or duplicate case id")
        seen.add(key)
        status = outcome(case["status"])
        if status != "passed":
            errors.append(f"case {key}: {status}")
        records = case["evidence"]
        if not isinstance(records, list) or status == "passed" and not records:
            raise ValueError(f"case {key} has no retained evidence")
        paths = set()
        bound_variants: set[str] = set()
        target_variants: dict[str, str] = {}
        journals: list[tuple[Path, str | None, str, bool, bool]] = []
        for record in records:
            resolved = evidence.retained_file(record, root)
            if record["path"] in paths:
                raise ValueError(f"case {key} repeats an evidence file")
            paths.add(record["path"])
            parts = Path(record["path"]).parts
            if len(parts) == 2 and parts[1] in {"execution.json", "variant.json", "execution-request.json"}:
                target_id = parts[0]
                t_variant, t_err = _read_target_variant(resolved, parts[1])
                if t_err is not None:
                    errors.append(f"case {key}: target {target_id} {parts[1]} {t_err}")
                elif target_id in target_variants and target_variants[target_id] != t_variant:
                    errors.append(f"case {key}: target {target_id} declares conflicting variants")
                elif t_variant is not None:
                    target_variants[target_id] = t_variant
                continue
            if parts and parts[-1] == "execution.json":
                if len(parts) == 3 and parts == (capability, key, "execution.json"):
                    journals.append((resolved, None, key, True, True))
                elif len(parts) == 4 and parts[1:] == (capability, key, "execution.json"):
                    journals.append((resolved, parts[0], key, True, True))
                elif (capability, key) == ("installation", "clean-install-and-launch") and (
                    (len(parts) == 3 and parts in {
                        ("installation", "preinstallation-transaction", "execution.json"),
                        ("installation", "first-launch-transaction", "execution.json"),
                    }) or (len(parts) == 4 and parts[1:] in {
                        ("installation", "preinstallation-transaction", "execution.json"),
                        ("installation", "first-launch-transaction", "execution.json"),
                    })
                ):
                    target_id = parts[0] if len(parts) == 4 else None
                    aux_case = parts[-2]
                    journals.append((resolved, target_id, aux_case, False, aux_case != "preinstallation-transaction"))
                else:
                    errors.append(f"case {key}: execution.json path does not belong to {capability}/{key}")
        target_journal_variants: dict[str, str] = {}
        for resolved, target_id, expected_case, is_primary, require_binding in journals:
            rec_errors, rec_variant, rec_failed = _validate_case_journal(
                resolved,
                source_commit=source_commit,
                artifact=artifact,
                environment_id=environment_id,
                planned_variants=planned_variants,
                capability=capability,
                case_id=expected_case,
                case_status=status,
                require_binding=require_binding,
            )
            if target_id is not None and require_binding:
                if target_id in target_variants and rec_variant != target_variants[target_id]:
                    rec_errors.append(
                        f"execution.json under target {target_id} names variant {rec_variant!r} "
                        f"instead of target variant {target_variants[target_id]!r}"
                    )
                if rec_variant is not None:
                    prior = target_journal_variants.get(target_id)
                    if prior is not None and prior != rec_variant:
                        rec_errors.append(
                            f"execution.json under target {target_id} conflicts with prior variant {prior!r}"
                        )
                    else:
                        target_journal_variants[target_id] = rec_variant
            if rec_failed:
                any_record_failed = True
            errors.extend(f"case {key}: {err}" for err in rec_errors)
            if is_primary and not rec_errors and rec_variant is not None:
                bound_variants.add(rec_variant)
        if status == "passed":
            if not planned_variants:
                errors.append(f"case {key}: empty planned variants for row")
            elif not bound_variants:
                errors.append(f"case {key}: missing bound execution.json evidence")
            else:
                missing_variants = sorted(planned_variants - bound_variants)
                if missing_variants:
                    errors.append(
                        f"case {key}: missing bound execution.json evidence for planned variants {', '.join(missing_variants)}"
                    )
    errors.extend(f"case {key}: missing" for key in sorted(set(required) - seen))
    return errors, any_record_failed


def row_errors(item: dict, row: dict, artifact: dict, source_commit: str,
               facts: list[str], root: Path, environment: dict, capabilities: set[str]) -> tuple[list[str], bool]:
    errors = []
    if evidence.source(item["source_commit"]) != source_commit:
        errors.append("source commit differs from the final artifact source")
    if (artifact["installation"] != row["installation"]
            or artifact["architecture"] != row["architecture"]):
        errors.append("artifact installation/architecture differs from row")
    if item["tier"] != row["tier"]:
        errors.append("evidence tier differs from row")
    if item["execution"] not in ("native", "emulated"):
        raise ValueError("execution must be native or emulated")
    if item["execution"] == "emulated" and not row["emulation_allowed"]:
        errors.append("required native evidence cannot be replaced by emulation")
    status = outcome(item["status"])
    if status != "passed":
        errors.append(f"result: {status}")
    actual = item["environment_facts"]
    if not isinstance(actual, dict) or actual.keys() != set(facts):
        raise ValueError("environment facts must contain exactly the catalog's recorded fields")
    if any(not isinstance(value, str) or not value.strip() for value in actual.values()):
        raise ValueError("environment facts must contain nonempty recorded values")
    planned_variants = {v["id"] for v in planned_variants_for(environment, row["capability"], capabilities)}
    if not planned_variants:
        errors.append("row has no planned qualification variants")
    c_errors, record_failed = case_results(
        item["cases"],
        row["cases"],
        root,
        source_commit=source_commit,
        artifact=artifact,
        environment_id=row["environment"],
        planned_variants=planned_variants,
        capability=row["capability"],
    )
    errors.extend(c_errors)
    variant_errors, variant_failed = coverage(item["variants"], environment, row["capability"], capabilities)
    return errors + variant_errors, variant_failed or record_failed


def admit(catalog: dict, campaign: object, final_artifacts: object,
          source_commit: str, root: Path) -> dict:
    """Validate collector output; final_artifacts comes from the release owner."""
    evidence.source(source_commit)
    rows = expand(catalog)
    if not rows:
        raise ValueError("support matrix catalog expands to an empty plan")
    facts = catalog.get("recorded_environment_facts")
    if (not isinstance(facts, list) or not facts or len(set(facts)) != len(facts)
            or any(not isinstance(key, str) or not key for key in facts)):
        raise ValueError("catalog recorded_environment_facts must name distinct fields")
    expected_artifacts = evidence.artifacts(final_artifacts, source_commit)
    document = evidence.object_fields(campaign, evidence.Campaign.__required_keys__)
    if type(document["format_version"]) is not int or document["format_version"] != 1:
        raise ValueError("unsupported installed campaign format")
    manifest = {key: document[key] for key in evidence.FinalArtifacts.__required_keys__}
    actual_artifacts = evidence.artifacts(manifest, source_commit)
    if actual_artifacts != expected_artifacts:
        raise ValueError("campaign artifacts differ from the final release artifact set")
    if not isinstance(document["results"], list):
        raise ValueError("campaign results must be a list")
    known = {row["id"]: row for row in rows}
    environments = {item["id"]: item for item in catalog["environments"]}
    capabilities = {item["id"] for item in catalog["capabilities"]}
    actual, used_artifacts = {}, set()
    for value in document["results"]:
        item = evidence.object_fields(value, evidence.RowResult.__required_keys__)
        key, artifact_id = item["row_id"], item["artifact_id"]
        if not isinstance(key, str) or key not in known or key in actual:
            raise ValueError("unknown or duplicate support row")
        if not isinstance(artifact_id, str) or artifact_id not in actual_artifacts:
            raise ValueError("result does not identify a declared final artifact")
        used_artifacts.add(artifact_id)
        row = known[key]
        errors, variant_failed = row_errors(item, row, actual_artifacts[artifact_id], source_commit, facts, root,
                                            environments[row["environment"]], capabilities)
        failed = (variant_failed or item["status"] == "failed"
                  or any(case["status"] == "failed" for case in item["cases"]))
        actual[key] = {"status": "failed" if failed else "unverified" if errors else "passed", "errors": errors}
    results = [{**row, **actual.get(row["id"], {"status": "unverified", "errors": ["required row is missing"]})}
               for row in rows]
    errors = [f"artifact {key}: no installed results" for key in sorted(expected_artifacts.keys() - used_artifacts)]
    accepted = not errors and all(row["status"] == "passed" for row in results)
    return {"format_version": 1, "source_commit": source_commit, "accepted": accepted,
            "errors": errors, "rows": results,
            "manual_checklist": [{"row_id": row["id"], "tier": row["tier"], "cases": row["cases"], "status": row["status"]}
                                 for row in results if catalog["tiers"][row["tier"]]["manual_checklist"]]}


def main() -> int:
    if len(sys.argv) > 1 and sys.argv[1] == '--bootstrap-native-fixture':
        from .installed_cases.native_bootstrap import main as bootstrap_native
        return bootstrap_native(sys.argv[2:])
    if len(sys.argv) > 1 and sys.argv[1] == "--run-cases":
        from .campaign.execution import main as execute
        return execute(sys.argv[2:])
    if len(sys.argv) > 1 and sys.argv[1] in {"--prepare-qualification", "--retain-qualification"}:
        from .campaign.qualification_producer import main as qualification
        return qualification(["prepare" if sys.argv[1] == "--prepare-qualification" else "retain", *sys.argv[2:]])
    if len(sys.argv) > 1 and sys.argv[1] == "--execute-plan":
        from .campaign.guests import main as execute_plan
        return execute_plan(sys.argv[2:])
    if len(sys.argv) > 1 and sys.argv[1] == "--diagnose-first-launch":
        from .installed_cases.desktop import diagnostic_main
        return diagnostic_main(sys.argv[2:])
    if len(sys.argv) > 1 and sys.argv[1] == "--prepare-candidate":
        from .campaign.candidate_inputs import main as prepare_candidate
        return prepare_candidate(sys.argv[2:])
    if len(sys.argv) > 1 and sys.argv[1] == "--prepare-hosted-plan":
        from .hosted.plan import main as prepare_hosted_plan
        return prepare_hosted_plan(sys.argv[2:])
    if len(sys.argv) > 1 and sys.argv[1] == "--hosted-runtime":
        from .hosted.installed import main as hosted_runtime
        return hosted_runtime(sys.argv[2:])
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--catalog", type=Path, default=CATALOG)
    parser.add_argument("--campaign", type=Path, required=True)
    parser.add_argument("--final-artifacts", type=Path, required=True)
    parser.add_argument("--source-commit", required=True)
    parser.add_argument("--evidence-root", type=Path, required=True)
    parser.add_argument("--report", type=Path)
    args = parser.parse_args()
    output = (args.report or (artifact_root(Path(__file__).resolve().parents[2]) /
              "linux-installed" / f"campaign-{time.time_ns()}.json")).resolve()
    if output.is_relative_to(args.evidence_root.resolve()) or output in {
            args.catalog.resolve(), args.campaign.resolve(), args.final_artifacts.resolve()}:
        parser.error("campaign report must not replace its inputs or retained evidence")
    try:
        read = lambda path: json.loads(path.read_text(encoding="utf-8"))
        report = admit(read(args.catalog), read(args.campaign), read(args.final_artifacts),
                       args.source_commit, args.evidence_root)
    except (OSError, ValueError, TypeError, AttributeError) as exc:
        report = {"format_version": 1, "accepted": False, "errors": [str(exc)]}
    output.parent.mkdir(parents=True, exist_ok=True)
    with output.open("x", encoding="utf-8") as retained:
        json.dump(report, retained, indent=2)
        retained.write("\n")
    print(f"Installed Linux campaign report: {output}", file=sys.stderr)
    json.dump(report, sys.stdout, indent=2)
    sys.stdout.write("\n")
    return 0 if report["accepted"] else 1


if __name__ == "__main__":
    if len(sys.argv) > 1 and sys.argv[1] == '--diagnose-guest-input':
        from .installed_input.diagnostic import main as diagnostic_input_main
        raise SystemExit(diagnostic_input_main(sys.argv[2:]))
    raise SystemExit(main())
