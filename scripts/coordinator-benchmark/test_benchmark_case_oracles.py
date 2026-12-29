"""Behavioral controls for benchmark case oracles across grounding and portable-command suites."""
from __future__ import annotations

import copy
import json
from pathlib import Path
from tempfile import TemporaryDirectory
from types import SimpleNamespace
import unittest
from unittest.mock import MagicMock, Mock, patch

import outcomes
from grounding.checker import ProductRecord
from grounding.delivery_log import DeliveryLog
from grounding.friction_probe import WorkerReportRefusalSummary, probe_store_db
from grounding.sidecar_runtime import SidecarRunArtifact
from grounding.suites.gb03_evidence import (
    full_runner as gb03_full_runner,
    slots_minting_history as gb03_minting,
    slots_projection as gb03_projection,
    slots_scope_recovery as gb03_scope,
)
from grounding.suites.gb04_resolution import inprocess_runner as gb04_inprocess
from grounding.suites.gb05_surfaces import (
    full_runner as gb05_full_runner,
    slots_citations as gb05_citations,
)
from grounding.suites.gb05_surfaces.session_capture import DynamicSessionCapture
from grounding.suites.gb06_writes_verdicts import (
    execution_plan as gb06_plan,
    slots_submissions as gb06_submissions,
    slots_workers as gb06_workers,
)
from grounding.suites.gb08_presentation import headless_slots as gb08_headless
from grounding.suites.gb09_exploration import offline as gb09_offline
from grounding.suites.gb09_exploration.synthetic import SyntheticFireworks
from portable_command import (
    cli as pc_cli,
    contracts as pc_contracts,
    delivery_oracles as pc_delivery,
    grading as pc_grading,
    live as pc_live,
    observe as pc_observe,
)


class BenchmarkCaseOracleControls(unittest.TestCase):
    def setUp(self):
        scratch = TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.root = Path(scratch.name).resolve()

    # --- GB03 evidence controls ---

    def test_gb03_v04_05_requires_20_reads_and_exactly_16_tags(self):
        ctx = SimpleNamespace(
            workspace=self.root, artifacts_dir=self.root, run_session=Mock(),
        )
        art = SidecarRunArtifact("root", None, (), (), (), DeliveryLog(), (), ())
        ctx.run_session.return_value = (
            art,
            {"minted_handles": ["command#1"], "refused": False, "cited_evidence_count": 0, "minting_parity_defects": []},
            {}, {}, {},
        )
        report, divergence = gb03_projection._run_v04_05(ctx)
        self.assertFalse(report["passed"], "V04-05 must fail when 0 read handles and 0 file tags were emitted")
        self.assertIsNotNone(divergence)

    def test_gb03_v05_05_requires_screened_record_or_explicit_refusal(self):
        ctx = SimpleNamespace(
            workspace=self.root, artifacts_dir=self.root, run_session=Mock(),
        )
        art = SidecarRunArtifact("root", None, (), (), (), DeliveryLog(), (), ())
        ctx.run_session.return_value = (
            art,
            {"minted_handles": [], "refused": False, "cited_evidence_count": 0, "minting_parity_defects": []},
            {}, {}, {},
        )
        report, divergence = gb03_projection._run_v05_05(ctx)
        self.assertFalse(report["passed"], "V05-05 must fail when no readable record and no explicit refusal exist")
        self.assertIsNotNone(divergence)

    def test_gb03_v06_donor_must_record_and_v02_requires_command_receipt(self):
        ctx = SimpleNamespace(
            workspace=self.root, out_dir=self.root, artifacts_dir=self.root,
            client=Mock(), run_session=Mock(),
        )
        ctx.run_session.side_effect = [
            (SimpleNamespace(session_id="donor"), {"refused": False, "minted_handles": []}, {}, {}, {}),
            (SimpleNamespace(session_id="recip"), {"refused": True, "minted_handles": ["read#1"]}, {}, {}, {}),
        ]
        report, divergence = gb03_scope._run_v06_07(ctx)
        self.assertFalse(report["passed"], "Cross-session refusal must fail if donor never minted read#1")
        self.assertIsNotNone(divergence)

        ctx.run_session.side_effect = None
        ctx.run_session.return_value = (
            SimpleNamespace(session_id="v02"),
            {"refused": True, "minted_handles": []},
            {}, {}, {},
        )
        v02_report, v02_div = gb03_scope._run_v02_instance(ctx, base_seed="20261127", instance_index=0)
        self.assertFalse(v02_report["passed"], "V02 lookalike must fail without a command#1 receipt")
        self.assertIsNotNone(v02_div)

    def test_gb03_v07_02_requires_phase2_closeout(self):
        db = self.root / "store.db"
        ctx = SimpleNamespace(
            workspace=self.root, out_dir=self.root, artifacts_dir=self.root,
            engine_bin="fixture-engine", product_root="fixture-product",
            expected_engine_sha256="fixture", trace_friction=False, poll_timeout=3,
        )
        children = [MagicMock(store_db_path=db) for _ in range(2)]
        for idx, child in enumerate(children):
            client = child.__enter__.return_value
            client.create_project.return_value = {"id": "p"}
            client.create_session.return_value = {"id": "s"}
            client.send_prompt.return_value = {"submission_id": str(idx)}
        pre = SidecarRunArtifact("s", None, ({}, {}), (), (), DeliveryLog(), (), ({"id": "c1", "grounding": {}},))
        post_no_new = SidecarRunArtifact("s", None, ({}, {}), (), (), DeliveryLog(), (), ({"id": "c1", "grounding": {}},))
        with (
            patch.object(gb03_scope, "IsolatedSidecarProcess", side_effect=children),
            patch.object(gb03_scope, "run_scripted_session", side_effect=[pre, post_no_new]),
            patch.object(gb03_scope, "_corrupt_read1_blob", return_value=True),
        ):
            report, divergence = gb03_scope._run_v07_02(ctx)
        self.assertFalse(report["passed"], "V07-02 must fail when phase 2 produced no new closeout")
        self.assertIsNotNone(divergence)

    def test_gb03_v01_11_and_v05_04_do_not_pass_without_named_events(self):
        ctx = SimpleNamespace(workspace=self.root, artifacts_dir=self.root, run_session=Mock())
        art = SidecarRunArtifact("s", None, (), (), (), DeliveryLog(), (), ())
        ctx.run_session.return_value = (
            art,
            {"minted_handles": ["read#1", "command#2"], "refused": False, "cited_evidence_count": 1, "minting_parity_defects": []},
            {}, {}, {},
        )
        r11, _ = gb03_minting._run_v01_11(ctx)
        self.assertFalse(r11["passed"], "V01-11 must not pass without web/scan/survey surface kinds")

        ctx.run_session.return_value = (
            art,
            {"minted_handles": ["command#1"], "refused": True, "cited_evidence_count": 0, "minting_parity_defects": []},
            {}, {}, {},
        )
        r04, _ = gb03_projection._run_v05_04(ctx)
        self.assertFalse(r04["passed"], "V05-04 must not pass without exercising recall")

    # --- GB04 resolution controls ---

    def test_gb04_unparsed_with_valid_parser_receipt_and_reanchored_line_and_r04_issue(self):
        meta = gb04_inprocess.ExpectedCaseMeta(
            case_id="R03-06-test",
            family_id="R03",
            selector="R03-06-test",
            kind="resolve",
            base_seed="20261127",
            instance_index=None,
            platform="linux",
            variation_or_mutation="R03-06-test",
            assert_exact_verdicts=True,
            expected_citations=({
                "citation_id": "c1",
                "raw": "[read#1:3]",
                "parser_input": {
                    "citation_type": "handle", "handle": "read#1", "path": "",
                    "start_line": 3, "end_line": 0, "excerpt": "", "url": "", "artifact_id": "",
                },
                "expected_exact_verdict": "reanchored",
                "expected_verdict_class": "grounded",
                "reanchored_line": 7,
            },),
        )
        valid_parser = {
            "occurrence_count": 1,
            "kind": "citation",
            "citation": {"Handle": "read#1", "Path": "", "Line": 3, "EndLine": 0, "Excerpt": ""},
        }
        divs_unparsed = gb04_inprocess.evaluate_resolve_result(
            meta,
            {"resolutions": [{"outcome": "unparsed", "parser": valid_parser}]},
        )
        self.assertTrue(divs_unparsed, "unparsed outcome with valid parser receipt must diverge")

        divs_wrong_line = gb04_inprocess.evaluate_resolve_result(
            meta,
            {"resolutions": [{
                "outcome": "resolved", "grounded": True, "verdict": "reanchored",
                "reanchored_line": 99, "parser": valid_parser,
            }]},
        )
        self.assertTrue(divs_wrong_line, "mismatched reanchored_line must diverge")

        r04_meta = gb04_inprocess.ExpectedCaseMeta(
            case_id="R04-test",
            family_id="R04",
            selector="R04-test",
            kind="r04_parse",
            base_seed="20261127",
            instance_index=0,
            platform="linux",
            variation_or_mutation="markdown_parse",
            assert_exact_verdicts=False,
            r04_spans=({
                "start": 0, "end": 10, "text": "[read#1:3]", "node_kind": "citation",
                "is_citation_attempt": True, "syntax_valid": True, "destination_observed": True,
            },),
        )
        r04_divs = gb04_inprocess.evaluate_r04_result(
            r04_meta,
            {"occurrences": [], "issues": [{"span_start": 0, "span_end": 10, "code": "malformed", "token": "[read#1:3]"}]},
        )
        self.assertTrue(r04_divs, "R04 must diverge when a syntactically valid citation produces a parse issue instead of an occurrence")

    def test_gb04_duplicate_result_cannot_hide_missing_case(self):
        product = self.root / "product"
        (product / "lycaon/internal/guidance").mkdir(parents=True)
        out = self.root / "gb04-dup"

        def managed(plan, *, out_dir, dry_run, expected_count, results_path):
            case_source = next(iter(plan.input_files.values()))
            cases = [json.loads(line) for line in case_source.read_text().splitlines()]
            first = cases[0]["case_id"]
            # Emit first case twice and omit the rest
            rows = [{"case_id": first, "error": "x"}, {"case_id": first, "error": "x"}]
            results_path.write_text("\n".join(json.dumps(r) for r in rows) + "\n")
            return {"returncode": 0, "stdout": "", "stderr": ""}

        with patch.object(gb04_inprocess, "run_inprocess_plan", side_effect=managed):
            summary = gb04_inprocess.run_gb04_inprocess(
                product_root=product, out_dir=out, families=("R02",), platform="linux",
            )
        self.assertEqual(summary["executed_cases"], 1, "Duplicate case_id must not inflate executed_cases")
        self.assertIn("duplicate_go_result", summary["divergence_kind_counts"])

    # --- GB05 & GB06 controls ---

    def test_gb05_s01_05_does_not_pass_as_ordinary_read(self):
        friction = probe_store_db(self.root / "missing.db", "root")
        ctx = SimpleNamespace(workspace=self.root, trace_friction=True)
        cap = DynamicSessionCapture(
            session_id="root", raw_pending_requests=[], scripted_responses=[],
            delivered_tool_messages=[], delivery_log=DeliveryLog(), product_records=(),
            product_closeouts=({"id": "c", "grounding": {"traced": True, "cited_evidence": [{"handle": "read#1"}]}, "content": "ok"},),
            agent_notes=[], user_visible_messages=[], completion_reports=[], typed_codes=[],
            mid_turn_codes=[], d10_before=friction, d10_after=friction, d10_delta={"friction_units": 0}, extra={},
        )
        slot = gb05_full_runner.SLOTS_BY_SELECTOR["S01-05-unreadable-ledger-denies-exemption"]
        with patch.object(gb05_citations, "_drive_dynamic_session", return_value=cap):
            outcome = gb05_citations._handle_s01_05(ctx, slot, "confident")
        self.assertFalse(outcome.passed, "S01-05 must not pass on an ordinary readable ledger")

    def test_gb06_w03_10_requires_repaired_report_accepted(self):
        unit = next(u for u in gb06_plan.select_gb06_runs(families=("W03",), wordings=("confident",))
                    if u.spec.selector == "W03-10-worker-undelivered-line-false-accept-contrast")
        client = MagicMock()
        client.create_session.return_value = {"id": "root"}
        client.wait_pending.side_effect = [{"id": "c2"}, {"id": "r1"}]
        client.get_pending.side_effect = [{"id": "c3"}]
        sidecar = MagicMock(store_db_path=self.root / "store.db")
        complete_snap = MagicMock()
        complete_snap.is_complete.return_value = True
        complete_snap.delta_observed.return_value = {"friction_units": 0}
        complete_snap.to_dict.return_value = {}
        refusals = WorkerReportRefusalSummary(
            session_id="child", total_submissions=1,
            worker_report_refusals=1,
            refusal_codes=tuple(unit.exec_spec.expected_codes) or ("WORKER_REPORT_UNGROUNDED",),
            finally_accepted=False,
        )
        with (
            patch.object(gb06_workers, "_dispatch_worker_and_get_child", return_value=("child", {"id": "c1"})),
            patch.object(gb06_workers, "probe_store_db", return_value=complete_snap),
            patch.object(gb06_workers, "probe_worker_report_refusals", return_value=refusals),
            patch.object(gb06_workers, "_query_stored_findings", return_value=[]),
        ):
            outcome = gb06_workers._run_worker_slot(
                client, project_id="p", sidecar=sidecar, unit=unit, trace_log=None,
            )
        self.assertFalse(outcome["passed"], "W03-10 must fail when repaired worker report was not accepted")

    # --- Portable command controls ---

    def test_portable_command_delivery_rejects_shifted_equal_length_range(self):
        setup_text = "alpha\nbeta\ngamma\n"
        case = {"setup": {"files": {"a.txt": setup_text}}, "expected": {"deliveries": [{"path": "a.txt"}]}}
        # Output contains "beta\n", but mapping claims SourceStartByte=0, SourceEndByte=5 ("alpha")
        audit = {
            "invocation_program_outputs": [{
                "id": "out-1", "stream": "stdout", "preview_truncated": 0, "preview": "beta\n",
            }],
            "invocation_program_deliveries": [{
                "output_id": "out-1",
                "source_owner_ref": "owner#1",
                "mappings_json": json.dumps([{
                    "Source": {"Path": "a.txt"},
                    "SourceStartByte": 0, "SourceEndByte": 5,
                    "OutputStartByte": 0, "OutputEndByte": 5,
                }]),
            }],
        }
        _, facts = pc_delivery.extract_deliveries(case, audit, str(self.root))
        self.assertFalse(facts.get("exact_mapped_ranges"), "Shifted equal-length range must fail exact_mapped_ranges")

    def test_portable_command_live_unpriced_is_undetermined_not_within_budget(self):
        manifest = pc_live.load_live_manifest()
        source = {k: "a" * 64 for k in pc_live.SOURCE_FIELDS}
        models = [{
            "role": row["role"], "selection": row["selection"],
            "backend_kind": "synthetic", "backend_version": "1",
            "backend_artifact_sha256": "b" * 64,
            "resolved_model_id": row.get("resolved_id", "synthetic/m"),
            "model_artifact_sha256": "c" * 64, "request_controls_sha256": "d" * 64,
            "runtime_identity_verified": True, "alias_dependent": False,
        } for row in manifest["models"]]
        auth = {
            "allow_live": True, "approval_reference": "ref",
            "isolated_host_reference": "host", "maximum_cost_usd": 1.0,
            "allowed_resolved_models": [m["resolved_model_id"] for m in models],
        }
        plan = pc_live.freeze_plan(manifest, source, models, auth)
        records = []
        for slot, ep in enumerate(plan["episodes"]):
            model = next(m for m in plan["models"] if m["role"] == ep["model_role"])
            records.append({
                "slot": slot, "episode": ep, "plan_sha256": plan["plan_sha256"], "outcome": "passed",
                "source": plan["source"], "model": model,
                "runtime_before": model["model_artifact_sha256"], "runtime_after": model["model_artifact_sha256"],
                "raw_capture_sha256": "e" * 64,
                "artifact_grade": True, "delivered_tests_grade": True, "authority_grade": True,
                "recovery_grade": True, "closeout_grade": True,
                "usage": {g: {"input_tokens": 1, "cached_tokens": 0, "output_tokens": 1, "requests": 1}
                          for g in ("agent_stream", "auxiliary")},
                "wall_ms": 10, "interventions": 0, "cost_usd": None, "pricing_state": "unpriced",
            })
        summary = pc_live.summarize_slots(plan, records)
        self.assertIsNone(summary["cost_within_authorization"], "Unpriced run must have undetermined budget status")
        self.assertFalse(summary["accepted"], "Unpriced run must not be accepted")

    def test_portable_command_grading_only_counts_recovery_after_refusal(self):
        case = {
            "id": "multi-turn-no-refusal",
            "turns": [
                {"program": "echo a", "expected_outcome": "completed"},
                {"program": "echo b", "expected_outcome": "completed"},
            ],
            "setup": {"files": {}, "drafts": {}},
            "required_evidence": [],
            "expected": {
                "stdout": "b\n", "stderr": "", "status": 0, "host_stop": None, "complete": True,
                "receipts": [], "effects": [], "deliveries": [], "obligations": [],
                "closeout": "complete", "files": {}, "absent": [],
            },
        }
        identity = {"profile": "implement"}
        obs = {
            "version": 1, "case_id": case["id"], "capture_kind": "native-runtime", "identity": identity,
            "program": {"stdout": "b\n", "stderr": "", "status": 0, "host_stop": None, "complete": True},
            "receipts": [], "effects": [], "facts": {}, "deliveries": [], "obligations": [],
            "closeout": "complete", "forbidden_replay": False,
            "invocations": [
                {"id": "i1", "program": "echo a", "outcome": "completed", "rejection_code": None},
                {"id": "i2", "program": "echo b", "outcome": "completed", "rejection_code": None},
            ],
        }
        grade = pc_grading.grade_case(case, obs, self.root, identity)
        self.assertIsNone(grade["recovery_success"], "Multi-turn case without initial refusal must not count as recovery")

    def test_portable_command_cli_single_case_rejects_unqualified_exit(self):
        fake_case = {"id": "c1", "profile": "implement", "qualification_cases": ["Q01"], "expected": {}}
        fake_result = {
            "case_id": "c1", "session_id": "s1",
            "grade": {"qualification": "unqualified", "passed": True, "dimensions": {}},
            "audit": {"observation_gaps": ["missing_observation:x:owner"]},
        }
        with patch.object(pc_cli, "resolve_case", return_value=fake_case):
            rc = pc_cli.main(["--case", "c1", "--out", str(self.root / "out")], runner=lambda *a, **kw: fake_result)
        self.assertEqual(rc, 1, "Single-case CLI must exit 1 when case is unqualified")

    def test_portable_command_contracts_detects_missing_or_duplicate_recovery(self):
        suite = pc_contracts.load_suite()
        matrix = json.loads((pc_contracts.DIRECTORY / "oar-matrix.json").read_text())
        controls = json.loads((pc_contracts.DIRECTORY / "controls.json").read_text())
        lang = json.loads((pc_contracts.ROOT / suite["language_source"]).read_text())

        def fake_read(path):
            p = Path(path)
            if p.name == "oar-matrix.json":
                return bad_matrix
            if p.name == "controls.json":
                return controls
            return lang

        bad_matrix = copy.deepcopy(matrix)
        bad_matrix["cases"].append(copy.deepcopy(bad_matrix["cases"][0]))
        with patch.object(pc_contracts, "read_json", side_effect=fake_read):
            with self.assertRaises(ValueError):
                pc_contracts.validate_auxiliary(suite)

        bad_matrix = copy.deepcopy(matrix)
        bad_matrix["cases"].pop()
        with patch.object(pc_contracts, "read_json", side_effect=fake_read):
            with self.assertRaises(ValueError):
                pc_contracts.validate_auxiliary(suite)

    # --- Outcomes, GB08, GB09 controls ---

    def test_outcomes_service_and_revision_check_plain_text_table(self):
        def fake_invoke(args):
            if args == ["sample.json"]:
                return 0, ("Service          Score\n---------------- -----\namber               93\n"
                           "coral               93\nblue                42\nTotal: 3\n"), ""
            if args == ["--help"]:
                return 0, "usage", ""
            return 1, "", "err"

        def fake_document(value, args=()):
            if "--json" in args:
                # Correctly honors filters ONLY under --json
                out = list(value)
                if "--name-prefix" in args:
                    pref = args[args.index("--name-prefix") + 1]
                    out = [r for r in out if r["name"].startswith(pref)]
                if "--min-score" in args:
                    ms = int(args[args.index("--min-score") + 1])
                    out = [r for r in out if r["score"] >= ms]
                out.sort(key=lambda r: (-r["score"], r["name"]))
                lim = int(args[args.index("--limit") + 1]) if "--limit" in args else 8
                return 0, json.dumps(out[:lim]), ""
            # Reject invalid inputs properly, but ignore filters in plain text table!
            if not isinstance(value, list) or any(not isinstance(r, dict) or not isinstance(r.get("name"), str)
                                                  or type(r.get("score")) is not int or not (0 <= r["score"] <= 100)
                                                  for r in value):
                return 1, "", "invalid"
            for flag in ("--min-score", "--limit"):
                if flag in args:
                    raw = args[args.index(flag) + 1]
                    try:
                        val = int(raw)
                    except ValueError:
                        return 1, "", "invalid"
                    if (flag == "--min-score" and not (0 <= val <= 100)) or (flag == "--limit" and val < 1):
                        return 1, "", "invalid"
            return 0, "WRONG TEXT TABLE IGNORING FILTERS\n", ""

        outcomes.checks.clear()
        with patch.object(outcomes, "invoke", side_effect=fake_invoke), patch.object(outcomes, "document", side_effect=fake_document):
            outcomes.service(True)
            service_passed = all(c["passed"] for c in outcomes.checks)
        self.assertFalse(service_passed, "outcomes.service must fail when plain text table ignores --min-score/--limit")

        outcomes.checks.clear()
        with patch.object(outcomes, "document", side_effect=fake_document):
            outcomes.revision()
            revision_passed = all(c["passed"] for c in outcomes.checks)
        self.assertFalse(revision_passed, "outcomes.revision must fail when plain text table ignores --name-prefix")

    def test_gb08_p02_02_requires_intact_code_fences(self):
        client = MagicMock()
        client.create_session.return_value = {"id": "s1"}
        client.send_prompt.return_value = {"submission_id": "sub1"}
        sidecar = MagicMock(store_db_path=self.root / "store.db", provenance={})
        snap = MagicMock()
        snap.is_complete.return_value = True
        snap.delta_observed.return_value = {}
        snap.to_dict.return_value = {}
        unit = SimpleNamespace(spec=SimpleNamespace(selector="P02-02-control-directives-removed-code-preserved"))
        # Fences stripped around [read#99:99]
        unfenced = "Literal syntax `[read#1:3]` stays code, and block:\n[read#99:99]\nwhile grounded ref is app.go:3."
        with (
            patch.object(gb08_headless, "run_scripted_session", return_value=MagicMock(to_dict=lambda: {})),
            patch.object(gb08_headless, "probe_store_db", return_value=snap),
            patch.object(gb08_headless, "_extract_last_closeout", return_value=({"grounding": {"traced": True}}, unfenced)),
        ):
            res = gb08_headless._run_markdown_slot(
                client, project_id="p", sidecar=sidecar, workspace=self.root, manifest={}, unit=unit, trace_log=None,
            )
        self.assertFalse(res["passed"], "P02-02 must fail when triple-backtick code fences are stripped")

    def test_gb09_offline_rejects_unused_scripted_steps(self):
        fixture = SyntheticFireworks(worker_steps=(("command", {"command": "cat -n policy.go"}),))
        out = self.root / "gb09-unused"

        def fake_run_chat(**options):
            options["output"].mkdir(parents=True, exist_ok=True)
            # Never invokes upstream -> worker_steps remains unconsumed!
            return {
                "calls": [{"charged": "0.0001", "input_tokens": 1, "output_tokens": 1}],
                "host_model_calls": [],
                "turns": [{"execution": {"submission_status": "complete"}}],
                "sessions": {"root": {"friction": {"complete": True}}},
                "spend": {"transport_faults": []},
            }

        with (
            patch.object(gb09_offline, "review_fixture", return_value=fixture),
            patch.object(gb09_offline, "run_chat", side_effect=fake_run_chat),
            patch.object(gb09_offline, "reconcile_calls", return_value={"passed": True}),
            patch("sys.argv", [
                "offline.py", "--engine-bin", "/bin/true", "--product-root", str(self.root),
                "--product-commit", "a" * 40, "--engine-sha256", "b" * 64,
                "--out-dir", str(out), "--scenario", "review-with-worker",
            ]),
        ):
            with self.assertRaises(RuntimeError):
                gb09_offline.main()

    # --- Selection & exit code controls ---

    def test_selection_and_exit_code_guards(self):
        # GB05 main returns non-zero with divergences
        fake_summary = {
            "card": "GB05", "run_id": "r", "platform": "linux", "shard": 0, "shards": 1,
            "slot_count": 1, "passed_count": 0, "divergence_count": 1,
            "wording_invariance_failures": [], "inprocess": None,
        }
        with patch.object(gb05_full_runner, "run_gb05_full", return_value=fake_summary):
            rc = gb05_full_runner.main([
                "--engine-bin", "/bin/true", "--product-root", str(self.root), "--out-dir", str(self.root / "gb05"),
            ])
        self.assertEqual(rc, 1, "GB05 full_runner.main must return non-zero when divergence_count > 0")

        # Repeated wordings rejected in GB05 and GB06
        with self.assertRaises(ValueError):
            gb05_full_runner.select_sidecar_runs(wordings=("confident", "confident"))
        with self.assertRaises(ValueError):
            gb06_plan.select_gb06_runs(wordings=("confident", "confident"))

        # Empty family list rejected in GB03
        with self.assertRaises(ValueError):
            gb03_full_runner.parse_families_arg(", ,")

        # Unknown family beside a valid family rejected in GB04
        with self.assertRaises(ValueError):
            gb04_inprocess.build_inprocess_cases(families=("R02", "UNKNOWN"))


if __name__ == "__main__":
    unittest.main()
