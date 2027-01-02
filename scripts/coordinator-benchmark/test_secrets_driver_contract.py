"""Exercise qualification outcomes with controlled API and writer evidence."""

from contextlib import ExitStack, redirect_stderr, redirect_stdout
from http.server import BaseHTTPRequestHandler, HTTPServer
import io
import json
import os
from pathlib import Path
import platform
import sys
import tempfile
from threading import Thread
from types import SimpleNamespace
import unittest
from unittest.mock import patch
from zipfile import ZipFile


DRIVER_ROOT = Path(__file__).resolve().parent / "secrets"
sys.path.insert(0, str(DRIVER_ROOT))

import driver
from capture_exports import CaptureWitness
from checker import Grade


class SelectorContractTests(unittest.TestCase):
    def setUp(self):
        output = tempfile.TemporaryDirectory()
        self.addCleanup(output.cleanup)
        self.root = Path(output.name)
        self.target = {"Darwin": "macOS", "Linux": "Linux"}[platform.system()]
        self.enterContext(patch.object(driver, "inspect_harness_source", return_value={
            "git_head": "a" * 40, "git_tree": "b" * 40, "dirty": False,
        }))

    def arguments(self, slot, **overrides):
        args = dict(slot=slot, out=self.root, attempt=1, seed=12, engine=Path("/product/lycaon-dev"),
                    engine_root=Path("/product"), engine_manifest=Path("/product/manifest.json"))
        args.update(overrides)
        return SimpleNamespace(**args)

    def test_app_selectors_keep_provenance_routing_and_distinct_outcomes(self):
        routes = {
            "A01/already-protected": ("file_mark", "pass"),
            "A01/composer-mark": ("composer_export", "pass"),
            "A01/generate-chat": ("generated_origin", "pass"),
            "A01/generate-project": ("generated_origin", "pass"),
            "A01/protected-answer": ("protected_answer", "blocked"),
            "A01/settings-enter": ("settings_enter", "pass"),
            "A03/file-change": ("file_discovery", "unobserved"),
            "A03/stale-editor-range": ("changed_editor_revision", "pass"),
            "D01/backup-restore": ("backup_restore", "pass"),
            "D01/search-export": ("composer_export", "fail"),
            "L01/project-delete": ("project_removal", "pass"),
            "L01/unavailable-restore": ("unavailable_restore", "pass"),
            "V02/confirmed-reset": ("confirmed_reset", "pass"),
            "V02/legacy-files": ("backup_restore", "pass"),
            "V02/missing-key": ("vault_recovery", "pass"),
            "V02/permissions": ("permissions", "pass"),
            "V02/unknown-entry-shape": ("unknown_entry", "pass"),
        }
        with patch.object(driver, "_product_source", return_value={
            "verified": True, "effective_git_head": "c" * 40, "effective_git_tree": "d" * 40,
        }), redirect_stdout(io.StringIO()):
            for selector, (function, verdict) in routes.items():
                with self.subTest(selector=selector), patch.object(driver, function, return_value=(
                    {"driver_fixture": True}, Grade(verdict, "controlled_receipt"), {"observed": "value-free"},
                )) as execute:
                    slot = f"{selector}/{self.target}"
                    code = driver.run(self.arguments(slot), "verify synthetic fixture")
                    execute.assert_called_once()
                    self.assertEqual(code, {"pass": 0, "fail": 1, "unobserved": 2, "blocked": 2}[verdict])
                    receipt = json.loads((self.root / "results.jsonl").read_text().splitlines()[-1])
                    self.assertEqual(receipt["selector"], slot)
                    self.assertEqual(receipt["verdict"], verdict)
                    self.assertEqual(receipt["lane"], "app")
                    self.assertEqual(receipt["product_sha"], "c" * 40)
                    self.assertEqual(receipt["harness_sha"], "a" * 40)
                    self.assertNotIn("WEA_CANARY_", json.dumps(receipt))
                    self.assertTrue((self.root / receipt["evidence"][0]).is_file())

    def test_selector_refuses_unpinned_or_mismatched_execution_without_receipt(self):
        target = "Linux" if self.target == "macOS" else "macOS"
        with self.assertRaisesRegex(ValueError, "platform differs"):
            driver.run(self.arguments(f"A01/settings-enter/{target}"), "fixture")
        with self.assertRaisesRegex(ValueError, "unknown driver selector"):
            driver.run(self.arguments(f"A01/unknown/{self.target}"), "fixture")
        picker = f"A01/settings-enter/{self.target}"
        with self.assertRaisesRegex(ValueError, "staged resource root"):
            driver.run(self.arguments(picker, engine_root=None), "fixture")
        with patch.object(driver, "_product_source", return_value={"verified": False}):
            with self.assertRaisesRegex(ValueError, "provenance verification failed"):
                driver.run(self.arguments(picker), "fixture")
        self.assertFalse((self.root / "results.jsonl").exists())
        with redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
            driver.main(["--slot", picker, "--out", str(self.root), "--seed", "12", "--attempt", "0"])

    def test_value_in_driver_observation_is_rejected_before_receipt_persistence(self):
        with patch.object(driver, "_product_source", return_value={"verified": True}), patch.object(
            driver, "settings_enter", side_effect=lambda args, scratch, value: (
                {"fixture": True}, Grade("pass", "control"), {"unsafe_observer": value},
            ),
        ), redirect_stdout(io.StringIO()):
            code = driver.run(self.arguments(f"A01/settings-enter/{self.target}"), "fixture")
        self.assertEqual(code, 1)
        ledger = (self.root / "results.jsonl").read_text()
        data = json.loads(ledger)
        self.assertEqual(data["reason"], "raw_in_receipt")
        self.assertEqual(data["observation"], {})
        self.assertNotIn("WEA_CANARY_", ledger)
        receipt_file = (self.root / data["evidence"][0]).read_bytes()
        self.assertEqual(receipt_file, (self.root / "results.jsonl").read_bytes())

    def test_product_probe_restores_the_callers_profile_after_verification(self):
        config_env = "LYCAON_CONFIG_DIR"
        args = self.arguments(f"A01/settings-enter/{self.target}")

        def inspect(_, *, engine_bin, engine_manifest):
            self.assertEqual((engine_bin, engine_manifest), (args.engine, args.engine_manifest))
            self.assertEqual(os.environ[config_env], str(self.root / "config"))
            return {"verified": True}

        with patch.dict(os.environ, {config_env: "/caller"}), patch.object(
            driver, "inspect_product_source", side_effect=inspect,
        ):
            self.assertTrue(driver._product_source(args, self.root)["verified"])
            self.assertEqual(os.environ[config_env], "/caller")

    def test_restart_component_uses_named_result_and_independent_pids(self):
        package = "github.com/lycaon/lycaon/test/wea"
        test = "TestManagedCapabilityReopensLockedWithRetiredScreening"
        receipt = self.root / "receipt.json"
        events = self.root / "managed-go.json"
        receipt.write_text(json.dumps({"evidence": [{"results": {package: {
            "report": str(self.root / "report.json"), "stage_id": "managed",
        }}}]}))
        expected = {"locked": True, "version": 2}
        for child, expected_grade in (
            (222, driver.Grade("unobserved", "restart_verified_receiver_unobserved")),
            (111, driver.Grade("fail", "restart_contract_mismatch")),
        ):
            with self.subTest(child=child):
                witness = dict(expected, parent_pid=111, child_pid=child)
                events.write_text("\n".join(json.dumps(row) for row in [
                    {"Action": "output", "Test": test, "Package": package,
                     "Output": "restart-observation " + json.dumps(witness)},
                    {"Action": "pass", "Test": "unrelated", "Package": package},
                    {"Action": "pass", "Test": test, "Package": package},
                ]))
                output = "(source a0f; receipt " + str(receipt) + ")\n"
                with patch.object(driver.subprocess, "run", return_value=SimpleNamespace(returncode=0, stdout=output)), (
                    redirect_stderr(io.StringIO())
                ):
                    grade, facts = driver._restart_component(expected)
                self.assertEqual(grade, expected_grade)
                self.assertEqual(facts["child_pid"], child)


class CaptureContractTests(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name)
        self.marker = "public fixture marker"
        self.tokens = {"A": "qualification-fixture-3ef2fb3a"}

    def test_live_event_capture_requires_a_real_subscriber_and_writer(self):
        session = "qualification-session"
        body = f": connected\n\nevent: qualification\ndata: {session}\n\n".encode()

        class EventHandler(BaseHTTPRequestHandler):
            def do_GET(self):
                self.server.request_path = self.path
                self.server.authorization = self.headers.get("Authorization")
                self.send_response(200)
                self.send_header("Content-Type", "text/event-stream")
                self.end_headers()
                self.wfile.write(body)

            def log_message(self, *_):
                pass

        with HTTPServer(("127.0.0.1", 0), EventHandler) as server:
            thread = Thread(target=server.serve_forever)
            thread.start()
            try:
                application = SimpleNamespace(url=f"http://127.0.0.1:{server.server_port}", token="local-fixture")
                witness = CaptureWitness(self.root, "events", self.marker)
                witness.files["SSE"].write_bytes(body)
                with ExitStack() as stack:
                    witness.subscribe(stack, application, "fixture-project")
                    grade, facts = witness.observe(application, "fixture-project", session, "", self.tokens)
                self.assertEqual(grade, Grade("pass", "clean"), facts)
                self.assertEqual(server.request_path, "/v1/events?project_id=fixture-project")
                self.assertEqual(server.authorization, "Bearer local-fixture")
            finally:
                server.shutdown()
                thread.join()

    def test_diagnostic_export_grades_withheld_capture_and_reports_planted_leak(self):
        product = object()
        witness = CaptureWitness(self.root, "diagnostic-export", self.marker)
        witness.files["LOG"].parent.mkdir(parents=True)
        witness.files["LOG"].write_text(self.marker)
        witness.files["LLM"].write_text(json.dumps({
            "session_id": "session", "tools": [{"ArgsSchema": {"type": "object"}}], "prompt": self.marker,
        }))

        def request(app, route, body):
            self.assertIs(app, product)
            self.assertIn("/secrets/ref-fixture/reveal-challenges/", route)
            self.assertEqual(body["signature"], "")
            witness.files["HTTP"].write_text(json.dumps({
                "path": route, "status": 400, "response_body": "[WITHHELD: response body carries a credential]",
            }))
            return 400, {}

        def archive(leaked):
            data = io.BytesIO()
            with ZipFile(data, "w") as output:
                output.writestr("entries.txt", self.marker + (self.tokens["A"] if leaked else ""))
            return data.getvalue()

        with patch("capture_exports._api_call", side_effect=request):
            for leaked in (False, True):
                with self.subTest(leaked=leaked), patch("capture_exports.transfer", return_value=archive(leaked)):
                    grade, facts = witness.observe(product, "fixture", "session", "ref-fixture", self.tokens)
                    self.assertEqual(grade, Grade("fail", "leak") if leaked else Grade("pass", "clean"), facts)
                    self.assertNotIn(self.tokens["A"], json.dumps(facts))
        log_only = CaptureWitness(self.root, "managed-log", self.marker)
        self.assertEqual(log_only.observe(product, "fixture", "session", "", self.tokens)[0], Grade("pass", "clean"))
        self.assertIsNone(CaptureWitness(self.root, "composer-mark", self.marker).observe(product, "", "", "", self.tokens))
