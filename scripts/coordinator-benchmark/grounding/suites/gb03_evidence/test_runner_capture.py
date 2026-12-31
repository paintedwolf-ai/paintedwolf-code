from contextlib import redirect_stdout
from io import StringIO
import json
from pathlib import Path
from tempfile import TemporaryDirectory
import unittest
from unittest.mock import patch

from grounding.delivery_log import DeliveryLog
from grounding.sidecar_runtime import EngineBinaryProvenance, ScriptedTurn, SidecarRunArtifact, SidecarRunManifest

from . import full_runner, sidecar_support


class FixtureSidecar:
    def __init__(self, engine, *, product_root, config_dir, workspace_dir, expected_sha256, trace_friction):
        self.provenance = EngineBinaryProvenance(engine, expected_sha256, "fixture-build", "darwin", "arm64")
        self.store_db_path = config_dir / "store.db"
        self.log_path = config_dir / "trace.log"
        self.manifest = SidecarRunManifest(
            product_root, "fixture-product", "fixture-harness", str(config_dir), str(config_dir),
            engine, expected_sha256, "fixture-build", "darwin", "arm64", str(workspace_dir),
            manual_boundary_verified=True,
        )
        self.projects = []
        self.sessions = []
        self.ready = []
        self.prompts = []
        self.closed = False

    def __enter__(self):
        return self

    def __exit__(self, *_error):
        self.closed = True

    def build_run_manifest(self):
        return self.manifest

    def create_project(self, workspace):
        self.projects.append(workspace)
        return {"id": "project"}

    def create_session(self, project):
        self.sessions.append(project)
        return {"id": "session"}

    def wait_session_ready(self, session):
        self.ready.append(session)

    def send_prompt(self, session, prompt):
        self.prompts.append((session, prompt))
        return {"submission_id": "own-submission"}


class RunnerCaptureTests(unittest.TestCase):
    def setUp(self):
        scratch = TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.root = Path(scratch.name)

    def test_full_runner_records_slot_errors_without_losing_fixed_and_generated_receipts(self):
        success, failure = full_runner.FIXED_SIDECAR_SELECTORS[:2]
        items = (
            full_runner.GB03WorkItem("V01", success),
            full_runner.GB03WorkItem("V01", failure),
            full_runner.GB03WorkItem("V02", "generated-fixture", "20261127A", 0),
        )

        def capture(ctx):
            _, info, before, after, delta = ctx.run_session(
                selector=success, prompt="Inspect the fixture", turns=(ScriptedTurn(content="fixture"),),
            )
            self.assertEqual(info["cited_evidence_count"], 1)
            self.assertEqual(info["cited_evidence"], ["read#1"])
            self.assertFalse(info["refused"])
            return sidecar_support._make_report(
                selector=success, family_id="V01", passed=True, info=info,
                d10_before=before, d10_after=after, d10_delta=delta,
            )

        def fixture_capture(client, **kwargs):
            self.assertEqual(kwargs["submission_id"], "own-submission")
            self.assertTrue(kwargs["wait_for_settlement"])
            self.assertEqual(kwargs["poll_timeout"], 7)
            return SidecarRunArtifact(
                kwargs["session_id"], client.provenance, ({},), (), (), DeliveryLog(), (),
                ({"grounding": {"cited_evidence": ["read#1"]}},), run_manifest=client.manifest,
            )

        def failed_slot(_ctx):
            raise ValueError("fixture response invalid")

        def generated_slot(ctx, *, base_seed, instance_index):
            self.assertEqual((base_seed, instance_index), ("20261127A", 0))
            self.assertEqual(ctx.project_id, "project")
            return {"selector": "generated-fixture", "family_id": "V02", "passed": True}, None

        output = self.root / "run"
        sidecar = FixtureSidecar(
            "fixture-engine", product_root="fixture-product", config_dir=output / "config",
            workspace_dir=output / "workspace", expected_sha256="fixture-digest", trace_friction=False,
        )
        handlers = {success: capture, failure: failed_slot}
        with (
            patch.object(full_runner, "IsolatedSidecarProcess", return_value=sidecar) as launch,
            patch.object(full_runner, "select_gb03_work_items", return_value=items),
            patch.object(full_runner, "SIDECAR_SLOT_HANDLERS", handlers),
            patch.object(full_runner, "_run_v02_instance", side_effect=generated_slot),
            patch.object(sidecar_support, "run_scripted_session", side_effect=fixture_capture),
            redirect_stdout(StringIO()) as stdout,
        ):
            code = full_runner.main([
                "--engine-bin", "fixture-engine", "--product-root", "fixture-product",
                "--expected-engine-sha256", "fixture-digest", "--out-dir", str(output),
                "--families", "V01,V02", "--no-trace-friction", "--poll-timeout", "7",
            ])
        self.assertEqual(code, 1)
        self.assertEqual(launch.call_args.kwargs["expected_sha256"], "fixture-digest")
        self.assertFalse(launch.call_args.kwargs["trace_friction"])
        self.assertEqual(sidecar.ready, ["session"])
        self.assertEqual(sidecar.prompts, [("session", "Inspect the fixture")])
        self.assertTrue(sidecar.closed)
        self.assertTrue((output / "workspace/internal/a.go").is_file())
        summary = json.loads((output / "gb03-sidecar-summary.json").read_text())
        self.assertEqual(summary["platform"], "macos")
        self.assertEqual(summary["executed_slots"], 3)
        self.assertEqual(summary["passed_slots"], 2)
        self.assertFalse(summary["passed"])
        self.assertEqual(summary["per_family"]["V01"], {"executed": 2, "passed": 1, "not_observable": 0, "unavailable": 0, "divergences": 1})
        self.assertEqual(json.loads(stdout.getvalue())["divergence_count"], 1)
        divergence = json.loads((output / "gb03-sidecar-divergences.jsonl").read_text())
        self.assertEqual((divergence["selector"], divergence["kind"]), (failure, "runner_exception"))
        self.assertEqual(divergence, summary["divergences"][0])
        artifact = json.loads((output / "artifacts" / (success + ".json")).read_text())
        self.assertEqual(artifact["session_id"], "session")
        self.assertEqual(artifact["run_manifest"]["engine_sha256"], "fixture-digest")
