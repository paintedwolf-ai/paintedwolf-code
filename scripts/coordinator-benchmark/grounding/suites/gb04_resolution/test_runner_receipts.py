from contextlib import redirect_stdout
from dataclasses import replace
from io import StringIO
import json
from pathlib import Path
from tempfile import TemporaryDirectory
from types import SimpleNamespace
import unittest
from unittest.mock import MagicMock, patch

from grounding.delivery_log import DeliveryLog
from grounding.sidecar_runtime import SidecarRunArtifact

from . import inprocess_runner, sidecar_runner


class GB04RunnerReceiptTests(unittest.TestCase):
    def setUp(self):
        scratch = TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.root = Path(scratch.name).resolve()

    def test_sidecar_mixed_verdicts_keep_per_slot_and_per_family_typed_evidence(self):
        base = sidecar_runner.build_sidecar_slot_plan(families=("R01",), base_seed="20261127", platform="linux")[0]
        fixed = replace(base, expected_class="grounded")
        rejected = replace(fixed, selector="fixture-false-reject")
        accepted = replace(fixed, selector="fixture-false-accept", is_fixed=False, expected_class="ungrounded",
                           base_seed="fixture-seed", instance_index=1, variation_or_mutation="fixture mutation")
        skipped = replace(fixed, selector="fixture-unavailable", expected_class="unavailable", setup_commands=(), reply_text="")
        client = MagicMock()
        sidecar = MagicMock(store_db_path=self.root / "fixture-store.db")
        sidecar.__enter__.return_value = client
        sidecar.build_run_manifest.return_value = SimpleNamespace(to_dict=lambda: {"engine_sha256": "fixture"})
        client.create_project.return_value = {"id": "project"}
        client.create_session.side_effect = [{"id": str(index)} for index in range(3)]
        client.send_prompt.side_effect = [{"submission_id": "one"}, {"id": "two"}, {"submission_id": "three"}]
        closeouts = iter((
            {"traced": True, "cited_evidence": [{"handle": "read#1"}]},
            {"retry_count": 1, "hint_code": "CITATION_REFUSED"},
            {"traced": True, "cited_evidence": [{"handle": "read#1"}]},
        ))
        submissions = []

        def settle(actual, **options):
            self.assertIs(actual, client)
            self.assertTrue(options["wait_for_settlement"])
            self.assertEqual(options["poll_timeout"], 9)
            submissions.append(options["submission_id"])
            return SidecarRunArtifact(
                options["session_id"], None, tuple({} for _ in options["turns"]), (), (), DeliveryLog(), (),
                ({"grounding": next(closeouts)},),
            )

        out = self.root / "sidecar"
        with (
            patch.object(sidecar_runner, "IsolatedSidecarProcess", return_value=sidecar),
            patch.object(sidecar_runner, "build_sidecar_slot_plan", return_value=[skipped, fixed, rejected, accepted]),
            patch.object(sidecar_runner, "run_scripted_session", side_effect=settle),
        ):
            reply = sidecar_runner.run_gb04_sidecar(
                engine_bin="fixture-engine", product_root=self.root, out_dir=out, platform="linux",
                families=("R01",), poll_timeout=9, trace_friction=False,
            )
        self.assertEqual(submissions, ["one", "two", "three"])
        self.assertEqual(reply["family_stats"], {"R01": {"total": 4, "passed": 1, "diverged": 2, "unavailable": 1}})
        self.assertEqual(reply["unavailable_slots"], ["fixture-unavailable"])
        self.assertEqual(reply["observed_slot_count"], 3)
        self.assertEqual(reply["slots"][0]["status"], "unavailable")
        self.assertEqual([slot["passed"] for slot in reply["slots"]], [False, True, False, False])
        self.assertIn("d10_delta", reply["slots"][1])
        self.assertNotIn("d10_delta", reply["slots"][3])
        self.assertTrue(reply["slots"][2]["summary"]["refused"])
        divergences = [json.loads(line) for line in (out / "gb04-sidecar-divergences.jsonl").read_text().splitlines()]
        self.assertEqual([(entry["selector"], entry["kind"]) for entry in divergences], [
            (rejected.selector, "false_reject"), (accepted.selector, "false_accept"),
        ])
        self.assertEqual(divergences[-1]["instance_index"], 1)
        self.assertEqual(json.loads((out / "gb04-sidecar-summary.json").read_text()), reply)
        first_fixture = fixed.files[0]
        self.assertEqual((out / "workspace" / first_fixture[0]).read_text(), first_fixture[1])

    def test_in_process_joins_receipts_by_case_id_and_preserves_typed_failures(self):
        out = self.root / "inprocess"
        product = self.root / "product"
        (product / "lycaon/internal/guidance").mkdir(parents=True)
        arrivals = []

        def managed(plan, *, out_dir, dry_run, expected_count, results_path):
            case_source = next(iter(plan.input_files.values()))
            cases = [json.loads(line) for line in case_source.read_text().splitlines()]
            self.assertFalse(dry_run)
            self.assertEqual(expected_count, len(cases))
            self.assertEqual(plan.expected_commit, "fixture-commit")
            self.assertEqual(plan.expected_tree, "fixture-tree")
            self.assertEqual(plan.build_command(), [
                "./task", "test:digest", "--", "-run", "^TestGB04InProcess$", "./internal/guidance",
            ])
            self.assertEqual(out_dir, out / "managed-inprocess")
            arrivals.extend(case["case_id"] for case in cases)
            events = [
                {"case_id": arrivals[1], "resolutions": []},
                {"case_id": arrivals[0], "error": "fixture child receipt"},
            ]
            results_path.write_text("\n" + "\n".join(map(json.dumps, events)) + "\n")
            return {"returncode": 3, "stdout": "fixture stdout", "stderr": "fixture stderr"}

        with patch.object(inprocess_runner, "run_inprocess_plan", side_effect=managed):
            reply = inprocess_runner.run_gb04_inprocess(
                product_root=product, out_dir=out, families=("R02",), platform="linux",
                expected_commit="fixture-commit", expected_tree="fixture-tree",
            )
        self.assertEqual(reply["executed_cases"], 2)
        self.assertEqual(reply["go_returncode"], 3)
        self.assertEqual(reply["total_cases"], len(arrivals))
        self.assertEqual(reply["divergence_kind_counts"], {
            "go_runner_error": 1, "resolution_count_mismatch": 1, "missing_go_result": len(arrivals) - 2,
        })
        rows = [json.loads(line) for line in (out / "gb04-inprocess-divergences.jsonl").read_text().splitlines()]
        by_case = {row["case_id"]: row["kind"] for row in rows}
        self.assertEqual(set(by_case), set(arrivals))
        self.assertEqual(by_case[arrivals[0]], "go_runner_error")
        self.assertEqual(by_case[arrivals[1]], "resolution_count_mismatch")
        self.assertEqual(json.loads((out / "gb04-inprocess-summary.json").read_text()), reply)

    def test_in_process_exit_code_reports_a_single_divergence(self):
        product = self.root / "product"
        (product / "lycaon/internal/guidance").mkdir(parents=True)

        def exit_code(name, answered):
            def managed(plan, *, results_path, **_options):
                case_source = next(iter(plan.input_files.values()))
                cases = [json.loads(line) for line in case_source.read_text().splitlines()]
                results_path.write_text("".join(json.dumps({"case_id": case["case_id"]}) + "\n" for case in cases[answered]))
                return {"returncode": 0}

            with (
                patch.object(inprocess_runner, "run_inprocess_plan", side_effect=managed),
                patch.object(inprocess_runner, "evaluate_resolve_result", return_value=[]),
                redirect_stdout(StringIO()),
            ):
                return inprocess_runner.main([
                    "--product-root", str(product), "--out-dir", str(self.root / name),
                    "--platform", "linux", "--families", "R02",
                ])

        self.assertEqual(exit_code("complete", slice(None)), 0)
        self.assertEqual(exit_code("one-missing", slice(1, None)), 1)

    def test_r05_marks_offers_unverifiable_even_if_rendered_feedback_contains_a_handle(self):
        plan = sidecar_runner.build_sidecar_slot_plan(families=("R05",), base_seed="20261127", platform="linux")
        unique, ambiguous = plan[-2:]
        self.assertEqual((unique.expected_suggested_replacement, ambiguous.expected_suggested_replacement), ("read#2", None))
        client = MagicMock()
        sidecar = MagicMock(store_db_path=self.root / "fixture-store.db")
        sidecar.__enter__.return_value = client
        sidecar.build_run_manifest.return_value = SimpleNamespace(to_dict=lambda: {})
        client.create_project.return_value = {"id": "project"}
        client.create_session.side_effect = [{"id": "unique"}, {"id": "ambiguous"}]
        client.send_prompt.return_value = {"submission_id": "operation"}

        def settle(_client, **options):
            sid = options["session_id"]
            refused = sid == "unique"
            closeout = {"retry_count": 1, "hint_code": "CITATION_UNGROUNDED"} if refused else {
                "traced": True, "retry_count": 0,
            }
            pending = tuple({} for _ in options["turns"])
            if refused:
                pending += ({"messages": [{"role": "user", "content": "Try read#2."}]},)
            return SidecarRunArtifact(sid, None, pending, (), (), DeliveryLog(), (), ({"grounding": closeout},))

        out = self.root / "r05"
        with (
            patch.object(sidecar_runner, "IsolatedSidecarProcess", return_value=sidecar),
            patch.object(sidecar_runner, "build_sidecar_slot_plan", return_value=[unique, ambiguous]),
            patch.object(sidecar_runner, "run_scripted_session", side_effect=settle),
        ):
            summary = sidecar_runner.run_gb04_sidecar(
                engine_bin="fixture", product_root=self.root, out_dir=out, platform="linux", families=("R05",),
                trace_friction=False,
            )
        self.assertEqual([row["status"] for row in summary["slots"]], ["unverifiable_by_type"] * 2)
        self.assertEqual([row["reason_code"] for row in summary["slots"]], ["replacement_handle_not_exposed"] * 2)
        self.assertTrue(summary["slots"][0]["summary"]["refused"])
        self.assertFalse(summary["slots"][1]["summary"]["refused"])
        self.assertFalse(any(row["passed"] for row in summary["slots"]))
        failures = [json.loads(line) for line in (out / "gb04-sidecar-divergences.jsonl").read_text().splitlines()]
        self.assertEqual([(row["selector"], row["kind"]) for row in failures], [
            (unique.selector, "unverifiable_by_type"),
            (ambiguous.selector, "unverifiable_by_type"),
            (ambiguous.selector, "false_accept_r05"),
        ])
        self.assertEqual(failures[0]["expected_suggested_replacement"], "read#2")
