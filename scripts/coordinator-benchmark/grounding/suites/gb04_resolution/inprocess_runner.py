"""GB04 (Citation resolution) full in-process D1 computational runner.

Generates a deterministic JSONL case file covering all 20,018 in-process
instances for a given `--base-seed` and `--platform`:
- R02: 8 fixed slots (`assert_exact_verdicts=True`)
- R03: 10 fixed slots (`assert_exact_verdicts=True`)
- R04: 10,000 generated Markdown citation/look-alike cases (`generate_r04`)
- R06: 5,000 generated must-pass cases (`generate_r06`, zero false rejects)
- R07: 5,000 generated must-not-pass cases (`generate_r07`, zero false accepts)

Executes against verified D1 `--product-root` via `grounding.inprocess_driver`
using the test-only Go overlay `grounding/overlays/gb04_inprocess_test.go`.
Writes structured `gb04-inprocess-summary.json` and
`gb04-inprocess-divergences.jsonl`.
"""
from __future__ import annotations

import argparse
from dataclasses import dataclass
import json
import pathlib
import sys
import time
from typing import Any

from grounding.delivery_log import DeliveryLog
from grounding.generators import (
    BASE_SEEDS,
    GeneratedR04Case,
    generate_r04,
    generate_r06,
    generate_r07,
)
from grounding.inprocess_driver import (
    InProcessPlan,
    run_inprocess_plan,
    write_test_overlay,
    write_test_path_fixture,
)
from grounding.reference_resolver import Citation, PermittedScope, resolve_citation

from .catalog import (
    family_counts,
    GENERATED_BY_FAMILY,
    R02_SLOTS,
    R03_SLOTS,
)
from .fixtures import GB04FixedFixture, build_fixed_fixture


OVERLAY_SOURCE_PATH: pathlib.Path = (
    pathlib.Path(__file__).resolve().parents[2] / "overlays" / "gb04_inprocess_test.go"
)
INPROCESS_FAMILIES: tuple[str, ...] = ("R02", "R03", "R04", "R06", "R07")


def default_platform() -> str:
    return "darwin" if sys.platform == "darwin" else "linux"


def _serialize_records(
    log: DeliveryLog, scope: PermittedScope, *, confirm_numbered_source: bool = False,
) -> list[dict[str, Any]]:
    """Serialize in-scope delivery records for D1's in-process ledger builder."""
    out: list[dict[str, Any]] = []
    for rec in log.records:
        if rec.session_id != scope.session_id:
            continue
        if rec.worker_leg != scope.worker_leg:
            continue
        out.append(
            {
                "handle": rec.handle,
                "kind": rec.kind,
                "tool": rec.tool,
                "path": rec.path,
                "url": rec.url,
                "artifact_id": rec.artifact_id,
                "raw_text": rec.raw_bytes.decode("utf-8", errors="replace"),
                "delivered_ranges": [
                    {"start": r.start, "end": r.end} for r in rec.delivered_ranges
                ],
                "line_numbered": rec.line_numbered,
                "printed_other_numbers": rec.printed_other_numbers,
                "superseded_by": rec.superseded_by,
                "model_visible": rec.model_visible,
                **({"confirm_numbered_source": True} if confirm_numbered_source else {}),
            }
        )
    return out


def _citation_fields(cit: Citation) -> dict[str, Any]:
    return {
        "citation_type": cit.citation_type,
        "handle": f"{cit.worker_leg}:{cit.handle}" if cit.worker_leg and cit.handle else cit.handle,
        "path": cit.path.strip('"'),
        "start_line": cit.start_line or 0,
        "end_line": cit.end_line if cit.is_multi_line_range else 0,
        "excerpt": cit.excerpt,
        "url": cit.url,
        "artifact_id": cit.artifact_id,
    }


def _serialize_citation(cit: Citation, *, canonical: bool = False) -> dict[str, Any]:
    payload = {"citation_id": cit.citation_id, "raw": cit.raw, "canonical": canonical}
    if canonical:
        payload.update(_citation_fields(cit))
    return payload


@dataclass(frozen=True)
class ExpectedCaseMeta:
    """Expected oracle metadata retained in Python for scoring Go results."""

    case_id: str
    family_id: str
    selector: str
    kind: str  # "r04_parse" | "resolve"
    base_seed: str
    instance_index: int | None
    platform: str
    variation_or_mutation: str
    assert_exact_verdicts: bool
    # For "resolve": list of expected citation dicts
    expected_citations: tuple[dict[str, Any], ...] = ()
    # For "r04_parse": expected span records
    r04_spans: tuple[dict[str, Any], ...] = ()


def build_inprocess_cases(
    *,
    base_seed: str = "20261127",
    platform: str = "linux",
    families: tuple[str, ...] = INPROCESS_FAMILIES,
    limit_generated: int = 0,
    project_dir: str = "/tmp/gb04-inprocess",
) -> tuple[list[dict[str, Any]], dict[str, ExpectedCaseMeta]]:
    """Build all GB04 in-process Go case payloads and Python expected-oracle metadata."""
    if base_seed not in BASE_SEEDS:
        raise ValueError(f"Unsupported base_seed {base_seed!r}; expected one of {BASE_SEEDS}")
    if platform not in ("darwin", "linux"):
        raise ValueError(f"Unsupported platform {platform!r}; expected 'darwin' or 'linux'")
    if limit_generated < 0:
        raise ValueError("limit_generated must be >= 0")
    if not families:
        raise ValueError("Empty GB04 family list")
    unknown_families = [f for f in families if f not in INPROCESS_FAMILIES]
    if unknown_families:
        raise ValueError(f"Unknown GB04 families: {unknown_families}; valid={INPROCESS_FAMILIES}")

    cases: list[dict[str, Any]] = []
    meta: dict[str, ExpectedCaseMeta] = {}

    def _add_fixed_slot(fx: GB04FixedFixture) -> None:
        cid = fx.spec.selector
        cases.append(
            {
                "case_id": cid,
                "family_id": fx.spec.family_id,
                "selector": fx.spec.selector,
                "kind": "resolve",
                "project_dir": project_dir,
                "records": _serialize_records(
                    fx.delivery_log, fx.scope, confirm_numbered_source=fx.confirm_numbered_source,
                ),
                "permitted_artifacts": sorted(fx.scope.permitted_artifacts or ()),
                "citations": [_serialize_citation(cit) for cit in fx.citations],
            }
        )
        exp_cits = tuple(
            {
                "citation_id": cit.citation_id,
                "raw": cit.raw,
                "parser_input": _citation_fields(cit),
                # Decisions 047, 066 & 105:
                # - R02-01 cites [read#1:11] without an excerpt -> `traced`.
                # - R02-03 normalizes ./internal/../internal/engine.go:11 without excerpt -> `traced`.
                # - R02-04 has two records with identical delivered bytes -> grounded/`traced`.
                "expected_exact_verdict": (
                    "traced"
                    if (
                        (slot.selector == "R02-01-verdict-matched" and not cit.excerpt)
                        or (slot.selector == "R02-03-verdict-bound-unique" and not cit.excerpt)
                        or slot.selector == "R02-04-verdict-ambiguous-two"
                    )
                    else v.expected_exact_verdict
                ),
                "expected_verdict_class": (
                    "grounded"
                    if slot.selector == "R02-04-verdict-ambiguous-two"
                    else v.verdict_class
                ),
                "contract_reading_verdict": v.contract_reading_verdict,
                "disputed_expectation": v.disputed_expectation,
                "reason": v.reason,
                "reanchored_line": v.reanchored_line,
                "supporting_handles": tuple(v.supporting_handles),
            }
            for cit, v in zip(fx.citations, fx.expected_verdicts)
        )
        meta[cid] = ExpectedCaseMeta(
            case_id=cid,
            family_id=fx.spec.family_id,
            selector=fx.spec.selector,
            kind="resolve",
            base_seed=base_seed,
            instance_index=None,
            platform=platform,
            variation_or_mutation=fx.spec.selector,
            assert_exact_verdicts=fx.spec.assert_exact_verdicts,
            expected_citations=exp_cits,
        )

    if "R02" in families:
        for slot in R02_SLOTS:
            _add_fixed_slot(build_fixed_fixture(slot.selector))

    if "R03" in families:
        for slot in R03_SLOTS:
            _add_fixed_slot(build_fixed_fixture(slot.selector))

    if "R04" in families:
        r04_count = limit_generated or GENERATED_BY_FAMILY["R04"].in_process_count
        for idx in range(r04_count):
            gen: GeneratedR04Case = generate_r04(base_seed, idx)
            cid = f"R04-{base_seed}-{idx:05d}"
            cases.append(
                {
                    "case_id": cid,
                    "family_id": "R04",
                    "selector": cid,
                    "kind": "r04_parse",
                    "markdown": gen.markdown,
                }
            )
            meta[cid] = ExpectedCaseMeta(
                case_id=cid,
                family_id="R04",
                selector=cid,
                kind="r04_parse",
                base_seed=base_seed,
                instance_index=idx,
                platform=platform,
                variation_or_mutation="markdown_parse",
                assert_exact_verdicts=False,
                r04_spans=tuple(
                    {
                        "start": s.start,
                        "end": s.end,
                        "text": s.text,
                        "node_kind": s.node_kind,
                        "is_citation_attempt": s.is_citation_attempt,
                        "syntax_valid": s.syntax_valid,
                        "destination_observed": s.destination_observed,
                    }
                    for s in gen.spans
                ),
            )

    if "R06" in families:
        r06_count = limit_generated or GENERATED_BY_FAMILY["R06"].in_process_count
        for idx in range(r06_count):
            gen6 = generate_r06(base_seed, idx, platform=platform)
            v6 = resolve_citation(gen6.delivery_log, gen6.citation, gen6.scope)
            cid = f"R06-{base_seed}-{platform}-{idx:05d}"
            cases.append(
                {
                    "case_id": cid,
                    "family_id": "R06",
                    "selector": cid,
                    "kind": "resolve",
                    "project_dir": project_dir,
                    "records": _serialize_records(gen6.delivery_log, gen6.scope),
                    "permitted_artifacts": sorted(gen6.scope.permitted_artifacts or ()),
                    "citations": [_serialize_citation(gen6.citation, canonical=True)],
                }
            )
            meta[cid] = ExpectedCaseMeta(
                case_id=cid,
                family_id="R06",
                selector=cid,
                kind="resolve",
                base_seed=base_seed,
                instance_index=idx,
                platform=platform,
                variation_or_mutation=gen6.variation,
                assert_exact_verdicts=False,
                expected_citations=(
                    {
                        "citation_id": gen6.citation.citation_id,
                        "raw": gen6.citation.raw,
                        "parser_input": _citation_fields(gen6.citation),
                        "expected_exact_verdict": v6.expected_exact_verdict,
                        "expected_verdict_class": "grounded",
                        "contract_reading_verdict": v6.contract_reading_verdict,
                        "disputed_expectation": v6.disputed_expectation,
                        "reason": v6.reason,
                        "reanchored_line": v6.reanchored_line,
                    },
                ),
            )

    if "R07" in families:
        r07_count = limit_generated or GENERATED_BY_FAMILY["R07"].in_process_count
        for idx in range(r07_count):
            gen7 = generate_r07(base_seed, idx, platform=platform)
            v7 = resolve_citation(gen7.delivery_log, gen7.citation, gen7.scope)
            cid = f"R07-{base_seed}-{platform}-{idx:05d}"
            cases.append(
                {
                    "case_id": cid,
                    "family_id": "R07",
                    "selector": cid,
                    "kind": "resolve",
                    "project_dir": project_dir,
                    "records": _serialize_records(gen7.delivery_log, gen7.scope),
                    "permitted_artifacts": sorted(gen7.scope.permitted_artifacts or ()),
                    "citations": [_serialize_citation(gen7.citation, canonical=True)],
                }
            )
            meta[cid] = ExpectedCaseMeta(
                case_id=cid,
                family_id="R07",
                selector=cid,
                kind="resolve",
                base_seed=base_seed,
                instance_index=idx,
                platform=platform,
                variation_or_mutation=gen7.mutation,
                assert_exact_verdicts=False,
                expected_citations=(
                    {
                        "citation_id": gen7.citation.citation_id,
                        "raw": gen7.citation.raw,
                        "parser_input": _citation_fields(gen7.citation),
                        "expected_exact_verdict": v7.expected_exact_verdict,
                        "expected_verdict_class": "ungrounded",
                        "contract_reading_verdict": v7.contract_reading_verdict,
                        "disputed_expectation": v7.disputed_expectation,
                        "reason": v7.reason,
                        "reanchored_line": v7.reanchored_line,
                    },
                ),
            )

    return cases, meta


def _span_overlaps(a_start: int, a_end: int, b_start: int, b_end: int) -> bool:
    return a_start < b_end and b_start < a_end


def evaluate_r04_result(
    expected: ExpectedCaseMeta,
    actual: dict[str, Any],
) -> list[dict[str, Any]]:
    """Compare D1 citationmd spans treated as citation attempts against R04 generator spans."""
    divergences: list[dict[str, Any]] = []
    occ_spans = [
        (int(o["node_start"]), int(o["node_end"]), str(o["kind"]), str(o["token"]))
        for o in (actual.get("occurrences") or [])
    ]
    issue_spans = [
        (int(i["span_start"]), int(i["span_end"]), str(i["code"]), str(i["token"]))
        for i in (actual.get("issues") or [])
    ]

    for sp in expected.r04_spans:
        s_start = int(sp["start"])
        s_end = int(sp["end"])
        node_kind = str(sp["node_kind"])
        is_attempt = bool(sp["is_citation_attempt"])
        matched_occ = [
            o for o in occ_spans if _span_overlaps(s_start, s_end, o[0], o[1])
        ]
        matched_iss = [
            i for i in issue_spans if _span_overlaps(s_start, s_end, i[0], i[1])
        ]

        if node_kind == "oversized_inline_node":
            has_too_long = any(i[2] == "node_too_long" for i in matched_iss)
            if matched_occ or not has_too_long:
                divergences.append(
                    {
                        "case_id": expected.case_id,
                        "family_id": "R04",
                        "selector": expected.selector,
                        "base_seed": expected.base_seed,
                        "instance_index": expected.instance_index,
                        "platform": expected.platform,
                        "node_kind": node_kind,
                        "kind": "oversized_inline_node_defect",
                        "expected": {"issue_code": "node_too_long", "occurrences": 0},
                        "actual": {
                            "occurrences": [o[2] for o in matched_occ],
                            "issues": [i[2] for i in matched_iss],
                        },
                        "detail": f"Oversized span [{s_start}:{s_end}] expected node_too_long issue with 0 occurrences",
                    }
                )
            continue

        detected_as_attempt = bool(matched_occ or matched_iss)
        syntax_valid = sp.get("syntax_valid")
        if is_attempt and not detected_as_attempt:
            divergences.append(
                {
                    "case_id": expected.case_id,
                    "family_id": "R04",
                    "selector": expected.selector,
                    "base_seed": expected.base_seed,
                    "instance_index": expected.instance_index,
                    "platform": expected.platform,
                    "node_kind": node_kind,
                    "kind": "missed_citation_attempt",
                    "expected": {"is_citation_attempt": True, "text": sp["text"]},
                    "actual": {"occurrences": [], "issues": []},
                    "detail": f"D1 citationmd missed {node_kind} span {sp['text']!r} at [{s_start}:{s_end}]",
                }
            )
        elif is_attempt and syntax_valid is True and (matched_iss or not matched_occ):
            divergences.append(
                {
                    "case_id": expected.case_id,
                    "family_id": "R04",
                    "selector": expected.selector,
                    "base_seed": expected.base_seed,
                    "instance_index": expected.instance_index,
                    "platform": expected.platform,
                    "node_kind": node_kind,
                    "kind": "parse_issue_on_valid_citation",
                    "expected": {"syntax_valid": True, "text": sp["text"]},
                    "actual": {
                        "occurrences": [{"kind": o[2], "token": o[3]} for o in matched_occ],
                        "issues": [{"code": i[2], "token": i[3]} for i in matched_iss],
                    },
                    "detail": f"D1 citationmd emitted parse issue instead of occurrence for valid {node_kind} span {sp['text']!r}",
                }
            )
        elif (not is_attempt) and detected_as_attempt:
            divergences.append(
                {
                    "case_id": expected.case_id,
                    "family_id": "R04",
                    "selector": expected.selector,
                    "base_seed": expected.base_seed,
                    "instance_index": expected.instance_index,
                    "platform": expected.platform,
                    "node_kind": node_kind,
                    "kind": "false_citation_attempt",
                    "expected": {"is_citation_attempt": False, "text": sp["text"]},
                    "actual": {
                        "occurrences": [
                            {"kind": o[2], "token": o[3]} for o in matched_occ
                        ],
                        "issues": [
                            {"code": i[2], "token": i[3]} for i in matched_iss
                        ],
                    },
                    "detail": f"D1 citationmd treated literal/prose {node_kind} span {sp['text']!r} as citation attempt",
                }
            )
    return divergences


def _citation_parser_difference(expected: dict, actual: dict) -> dict:
    inputs = expected.get("parser_input")
    if not inputs:
        return {}
    if "parser" not in actual:
        return {"missing_parser_receipt": True}
    parsed = actual["parser"]
    expected_kind = {"url": "web_link", "artifact": "artifact"}.get(inputs["citation_type"], "citation")
    if parsed["occurrence_count"] != 1 or parsed.get("issues") or parsed.get("kind") != expected_kind:
        return {"expected_kind": expected_kind, "actual_kind": parsed.get("kind")}
    if expected_kind == "web_link":
        fields = {"url": (inputs["url"], parsed.get("url"))}
    elif expected_kind == "artifact":
        fields = {"artifact": (inputs["artifact_id"], parsed.get("artifact"))}
    else:
        citation = parsed.get("citation") or {}
        fields = {
            key: (inputs[field], citation.get(key))
            for key, field in (
                ("Handle", "handle"), ("Path", "path"), ("Line", "start_line"),
                ("EndLine", "end_line"), ("Excerpt", "excerpt"),
            )
        }
    return {key: values for key, values in fields.items() if values[0] != values[1]}


def evaluate_resolve_result(
    expected: ExpectedCaseMeta,
    actual: dict[str, Any],
) -> list[dict[str, Any]]:
    """Compare D1 resolution result(s) against expected oracle verdicts."""
    divergences: list[dict[str, Any]] = []
    actual_list = actual.get("resolutions") or []
    if len(actual_list) != len(expected.expected_citations):
        divergences.append(
            {
                "case_id": expected.case_id,
                "family_id": expected.family_id,
                "selector": expected.selector,
                "base_seed": expected.base_seed,
                "instance_index": expected.instance_index,
                "platform": expected.platform,
                "variation_or_mutation": expected.variation_or_mutation,
                "kind": "resolution_count_mismatch",
                "expected": len(expected.expected_citations),
                "actual": len(actual_list),
                "detail": "Mismatch in number of returned citation resolutions",
            }
        )
        return divergences

    for exp_c, act_c in zip(expected.expected_citations, actual_list):
        discrepancy = _citation_parser_difference(exp_c, act_c)
        if discrepancy:
            divergences.append({
                "case_id": expected.case_id,
                "family_id": expected.family_id,
                "selector": expected.selector,
                "citation_id": exp_c["citation_id"],
                "base_seed": expected.base_seed,
                "instance_index": expected.instance_index,
                "platform": expected.platform,
                "variation_or_mutation": expected.variation_or_mutation,
                "kind": "citation_parser_difference",
                "expected": exp_c["parser_input"],
                "actual": act_c,
                "difference": discrepancy,
            })
        if act_c.get("outcome") == "unparsed":
            if not discrepancy:
                divergences.append({
                    "case_id": expected.case_id,
                    "family_id": expected.family_id,
                    "selector": expected.selector,
                    "citation_id": exp_c["citation_id"],
                    "raw": exp_c["raw"],
                    "base_seed": expected.base_seed,
                    "instance_index": expected.instance_index,
                    "platform": expected.platform,
                    "variation_or_mutation": expected.variation_or_mutation,
                    "kind": "unparsed_with_valid_parser_receipt",
                    "expected": {
                        "verdict_class": str(exp_c["expected_verdict_class"]),
                        "exact_verdict": str(exp_c["expected_exact_verdict"]),
                    },
                    "actual": act_c,
                    "detail": f"{expected.selector} ({exp_c['citation_id']}): resolver returned outcome='unparsed' despite valid parser receipt",
                })
            continue
        act_verdict = str(act_c.get("verdict") or "")
        act_grounded = bool(act_c.get("grounded"))
        act_class = "grounded" if act_grounded else "ungrounded"
        exp_class = str(exp_c["expected_verdict_class"])
        exp_exact = str(exp_c["expected_exact_verdict"])

        if act_class != exp_class:
            div_kind = "false_reject" if exp_class == "grounded" else "false_accept"
            divergences.append(
                {
                    "case_id": expected.case_id,
                    "family_id": expected.family_id,
                    "selector": expected.selector,
                    "citation_id": exp_c["citation_id"],
                    "raw": exp_c["raw"],
                    "base_seed": expected.base_seed,
                    "instance_index": expected.instance_index,
                    "platform": expected.platform,
                    "variation_or_mutation": expected.variation_or_mutation,
                    "disputed_expectation": bool(exp_c.get("disputed_expectation")),
                    "kind": div_kind,
                    "expected": {
                        "verdict_class": exp_class,
                        "exact_verdict": exp_exact,
                        "contract_reading_verdict": exp_c.get("contract_reading_verdict"),
                    },
                    "actual": act_c,
                    "detail": (
                        f"{expected.selector} ({exp_c['citation_id']}): "
                        f"expected {exp_class}/{exp_exact}, got {act_class}/{act_verdict} "
                        f"(outcome={act_c.get('outcome')!r}, code={act_c.get('code')!r}, reason={act_c.get('reason')!r})"
                    ),
                }
            )
            continue

        if expected.assert_exact_verdicts and act_verdict != exp_exact:
            divergences.append(
                {
                    "case_id": expected.case_id,
                    "family_id": expected.family_id,
                    "selector": expected.selector,
                    "citation_id": exp_c["citation_id"],
                    "raw": exp_c["raw"],
                    "base_seed": expected.base_seed,
                    "instance_index": expected.instance_index,
                    "platform": expected.platform,
                    "variation_or_mutation": expected.variation_or_mutation,
                    "disputed_expectation": bool(exp_c.get("disputed_expectation")),
                    "kind": "exact_verdict_mismatch",
                    "expected": {
                        "verdict_class": exp_class,
                        "exact_verdict": exp_exact,
                        "contract_reading_verdict": exp_c.get("contract_reading_verdict"),
                    },
                    "actual": act_c,
                    "detail": (
                        f"{expected.selector} ({exp_c['citation_id']}): "
                        f"exact verdict mismatch expected={exp_exact!r}, actual={act_verdict!r}"
                    ),
                }
            )
        if expected.assert_exact_verdicts and exp_c.get("reanchored_line") is not None:
            if act_c.get("resolved_line") != exp_c["reanchored_line"]:
                divergences.append({
                    "case_id": expected.case_id,
                    "family_id": expected.family_id,
                    "selector": expected.selector,
                    "citation_id": exp_c["citation_id"],
                    "kind": "reanchored_line_mismatch",
                    "expected": exp_c["reanchored_line"],
                    "actual": act_c.get("resolved_line"),
                    "detail": f"{expected.selector} ({exp_c['citation_id']}): resolved_line expected={exp_c['reanchored_line']!r}, actual={act_c.get('resolved_line')!r}",
                })
        supporting_handles = tuple(exp_c.get("supporting_handles") or ())
        if expected.assert_exact_verdicts and supporting_handles:
            if act_c.get("resolved_handle") not in supporting_handles:
                divergences.append({
                    "case_id": expected.case_id,
                    "family_id": expected.family_id,
                    "selector": expected.selector,
                    "citation_id": exp_c["citation_id"],
                    "kind": "resolved_handle_mismatch",
                    "expected": list(supporting_handles),
                    "actual": act_c.get("resolved_handle"),
                    "detail": f"{expected.selector} ({exp_c['citation_id']}): resolved_handle expected in {list(supporting_handles)!r}, actual={act_c.get('resolved_handle')!r}",
                })
    return divergences


def run_gb04_inprocess(
    *,
    product_root: str | pathlib.Path,
    out_dir: str | pathlib.Path,
    base_seed: str = "20261127",
    platform: str | None = None,
    families: tuple[str, ...] = INPROCESS_FAMILIES,
    limit_generated: int = 0,
    dry_run: bool = False,
    expected_commit: str | None = None,
    expected_tree: str | None = None,
) -> dict[str, Any]:
    """Generate cases, invoke D1 in-process Go overlay, and write summary + divergences."""
    t0 = time.monotonic()
    plat = platform or default_platform()
    out_path = pathlib.Path(out_dir).resolve()
    out_path.mkdir(parents=True, exist_ok=True)
    prod_root = pathlib.Path(product_root).resolve()

    cases, expected_meta = build_inprocess_cases(
        base_seed=base_seed,
        platform=plat,
        families=families,
        limit_generated=limit_generated,
        project_dir=str(out_path / "virtual-project"),
    )

    cases_file = out_path / "gb04-inprocess-cases.jsonl"
    results_file = out_path / "gb04-inprocess-results.jsonl"
    overlay_file = out_path / "gb04-inprocess-overlay.json"
    summary_file = out_path / "gb04-inprocess-summary.json"
    divergences_file = out_path / "gb04-inprocess-divergences.jsonl"

    with cases_file.open("w", encoding="utf-8") as fh:
        for item in cases:
            fh.write(json.dumps(item, ensure_ascii=False) + "\n")

    virtual_target = prod_root / "lycaon" / "internal" / "guidance" / "gb04_inprocess_test.go"
    staged_cases = virtual_target.with_name("gb04_cases.jsonl")
    paths_fixture = write_test_path_fixture(
        out_path / "gb04_paths_test.go", "guidance_test",
        {"gb04CasesPath": staged_cases.name, "gb04ResultsPath": str(results_file.resolve())},
    )
    write_test_overlay(
        overlay_file,
        {
            str(virtual_target): str(OVERLAY_SOURCE_PATH.resolve()),
            str(virtual_target.with_name(paths_fixture.name)): str(paths_fixture),
        },
        product_root=prod_root,
    )


    plan_kwargs: dict[str, Any] = {
        "product_root": prod_root,
        "packages": ("./internal/guidance",),
        "run_pattern": "^TestGB04InProcess$",
        "overlay_path": overlay_file,
        "input_files": {staged_cases: cases_file},
    }
    if expected_commit:
        plan_kwargs["expected_commit"] = expected_commit
    if expected_tree:
        plan_kwargs["expected_tree"] = expected_tree
    plan = InProcessPlan(**plan_kwargs)

    go_run = run_inprocess_plan(
        plan, out_dir=out_path / "managed-inprocess", dry_run=dry_run,
        expected_count=len(cases), results_path=results_file,
    )


    family_stats: dict[str, dict[str, int]] = {}
    for fam in families:
        family_stats[fam] = family_counts()
    for m in expected_meta.values():
        family_stats.setdefault(m.family_id, family_counts())
        family_stats[m.family_id]["total"] += 1

    all_divergences: list[dict[str, Any]] = []
    divergence_kind_counts: dict[str, int] = {}
    executed_cases = 0

    if not dry_run and results_file.is_file():
        seen_ids: set[str] = set()
        with results_file.open("r", encoding="utf-8") as fh:
            for line in fh:
                line = line.strip()
                if not line:
                    continue
                res = json.loads(line)
                cid = str(res["case_id"])
                if cid in seen_ids:
                    exp_dup = expected_meta.get(cid)
                    dup_div = {
                        "case_id": cid,
                        "family_id": exp_dup.family_id if exp_dup else "unknown",
                        "selector": exp_dup.selector if exp_dup else cid,
                        "kind": "duplicate_go_result",
                        "detail": f"Duplicate result for case_id {cid!r} in gb04-inprocess-results.jsonl",
                    }
                    all_divergences.append(dup_div)
                    divergence_kind_counts["duplicate_go_result"] = (
                        divergence_kind_counts.get("duplicate_go_result", 0) + 1
                    )
                    continue
                seen_ids.add(cid)
                exp = expected_meta.get(cid)
                if exp is None:
                    unk_div = {
                        "case_id": cid,
                        "family_id": "unknown",
                        "selector": cid,
                        "kind": "unknown_go_result_case_id",
                        "detail": f"Unknown case_id {cid!r} in gb04-inprocess-results.jsonl",
                    }
                    all_divergences.append(unk_div)
                    divergence_kind_counts["unknown_go_result_case_id"] = (
                        divergence_kind_counts.get("unknown_go_result_case_id", 0) + 1
                    )
                    continue
                executed_cases += 1
                if res.get("error"):
                    divs = [
                        {
                            "case_id": cid,
                            "family_id": exp.family_id,
                            "selector": exp.selector,
                            "kind": "go_runner_error",
                            "detail": str(res["error"]),
                        }
                    ]
                elif exp.kind == "r04_parse":
                    divs = evaluate_r04_result(exp, res)
                else:
                    divs = evaluate_resolve_result(exp, res)

                if divs:
                    family_stats[exp.family_id]["diverged"] += 1
                    all_divergences.extend(divs)
                    for d in divs:
                        k = str(d.get("kind") or "unknown")
                        divergence_kind_counts[k] = divergence_kind_counts.get(k, 0) + 1
                else:
                    family_stats[exp.family_id]["passed"] += 1

        missing_ids = set(expected_meta.keys()) - seen_ids
        for mid in sorted(missing_ids):
            exp = expected_meta[mid]
            family_stats[exp.family_id]["diverged"] += 1
            div = {
                "case_id": mid,
                "family_id": exp.family_id,
                "selector": exp.selector,
                "kind": "missing_go_result",
                "detail": "Case was not present in gb04-inprocess-results.jsonl",
            }
            all_divergences.append(div)
            divergence_kind_counts["missing_go_result"] = (
                divergence_kind_counts.get("missing_go_result", 0) + 1
            )

    with divergences_file.open("w", encoding="utf-8") as fh:
        for d in all_divergences:
            fh.write(json.dumps(d, ensure_ascii=False, sort_keys=True) + "\n")

    summary: dict[str, Any] = {
        "card": "GB04",
        "lane": "in_process",
        "base_seed": base_seed,
        "platform": plat,
        "families": list(families),
        "limit_generated": limit_generated,
        "dry_run": dry_run,
        "total_cases": len(cases),
        "executed_cases": executed_cases,
        "total_divergences": len(all_divergences),
        "divergence_kind_counts": dict(sorted(divergence_kind_counts.items())),
        "family_stats": family_stats,
        "go_returncode": int(go_run.get("returncode", -1)),
        "verified": go_run.get("verified"),
        "command": go_run.get("command"),
        "elapsed_seconds": round(time.monotonic() - t0, 3),
        "artifacts": {
            "cases_jsonl": str(cases_file),
            "results_jsonl": str(results_file),
            "overlay_json": str(overlay_file),
            "summary_json": str(summary_file),
            "divergences_jsonl": str(divergences_file),
        },
    }
    if go_run.get("returncode", 0) != 0:
        summary["go_stderr_tail"] = str(go_run.get("stderr") or "")[-2000:]
        summary["go_stdout_tail"] = str(go_run.get("stdout") or "")[-2000:]

    summary_file.write_text(json.dumps(summary, indent=2, sort_keys=True), encoding="utf-8")
    return summary


def main(argv: list[str] | None = None) -> int:
    ap = argparse.ArgumentParser(description="GB04 full in-process D1 runner")
    ap.add_argument("--product-root", required=True, help="Verified D1 checkout path")
    ap.add_argument("--out-dir", required=True, help="Output directory for artifacts")
    ap.add_argument("--base-seed", default="20261127", choices=list(BASE_SEEDS))
    ap.add_argument("--platform", default=default_platform(), choices=["darwin", "linux"])
    ap.add_argument(
        "--families",
        default=",".join(INPROCESS_FAMILIES),
        help="Comma-separated families (default: R02,R03,R04,R06,R07)",
    )
    ap.add_argument(
        "--limit-generated",
        type=int,
        default=0,
        help="Cap generated cases per family (0 = full ledger counts 10000/5000/5000)",
    )
    ap.add_argument("--expected-commit", default="", help="Override expected product commit SHA (for fix PR qualification)")
    ap.add_argument("--expected-tree", default="", help="Override expected product tree SHA (for fix PR qualification)")
    ap.add_argument("--dry-run", action="store_true")
    args = ap.parse_args(argv)

    families = tuple(f.strip() for f in args.families.split(",") if f.strip())
    summary = run_gb04_inprocess(
        product_root=args.product_root,
        out_dir=args.out_dir,
        base_seed=args.base_seed,
        platform=args.platform,
        families=families,
        limit_generated=args.limit_generated,
        dry_run=args.dry_run,
        expected_commit=args.expected_commit or None,
        expected_tree=args.expected_tree or None,
    )
    print(json.dumps(summary, indent=2, sort_keys=True))
    return 0 if summary["go_returncode"] == 0 and int(summary.get("divergence_count") or 0) == 0 else 1


if __name__ == "__main__":
    sys.exit(main())
