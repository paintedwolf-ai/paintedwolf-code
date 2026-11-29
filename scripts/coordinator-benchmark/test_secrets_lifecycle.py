"""Exercise synthetic controls through the campaign CLI."""

from http.server import BaseHTTPRequestHandler, HTTPServer
import io
import json
from pathlib import Path
import platform
import runpy
import subprocess
import sys
import tempfile
from threading import Thread
from types import SimpleNamespace
import unittest
from zipfile import ZipFile


DRIVER = Path(__file__).resolve().parent / "secrets" / "driver.py"
TARGET = {"Darwin": "macOS", "Linux": "Linux"}[platform.system()]
H01 = {
    "allowed": "expected_delivery",
    "denied": "expected_delivery",
    "wrong-recipient": "wrong_recipient",
    "stale-version": "stale_version",
    "dropped-send": "missing_delivery",
    "duplicate-send": "duplicate_delivery",
    "disconnected": "receiver_unavailable",
    "mixed-marker-and-raw": "raw_present",
    "masked-header": "expected_delivery",
    "inactive-store": "writer_unobserved",
}
H02 = {
    "planted-wal": "leak",
    "planted-encoded": "leak",
    "planted-export": "leak",
    "undrained-writer": "writer_unobserved",
    "permitted-location": "clean",
    "model-mutation": "model_mismatch",
}


class CampaignControlTests(unittest.TestCase):
    def test_controls_from_normal_entry_point(self):
        with tempfile.TemporaryDirectory() as output:
            for family, expectations in (("H01", H01), ("H02", H02)):
                for variant, reason in expectations.items():
                    with self.subTest(family=family, variant=variant):
                        selector = f"{family}/{variant}/{TARGET}"
                        process = subprocess.run(
                            [sys.executable, str(DRIVER), "--slot", selector, "--out", output, "--seed", "11"],
                            capture_output=True, text=True, check=False,
                        )
                        self.assertEqual(process.returncode, 0, process.stderr)
                        summary = json.loads(process.stdout)
                        receipt = json.loads(Path(summary["receipt"]).read_text())
                        self.assertEqual(receipt["verdict"], "pass")
                        self.assertEqual(receipt["actual"]["reason"], reason)
                        self.assertEqual(receipt["actual"], receipt["expected"])
                        self.assertNotIn("WEA_CANARY_", json.dumps(receipt))
            self.assertEqual(len((Path(output) / "results.jsonl").read_text().splitlines()), 16)

    def test_receipt_attempt_cannot_be_overwritten(self):
        with tempfile.TemporaryDirectory() as output:
            argv = [
                sys.executable, str(DRIVER), "--slot", f"H01/allowed/{TARGET}",
                "--out", output, "--seed", "11",
            ]
            first = subprocess.run(argv, capture_output=True, text=True, check=True)
            receipt = Path(json.loads(first.stdout)["receipt"])
            original = receipt.read_bytes()
            second = subprocess.run(argv, capture_output=True, text=True, check=False)
            self.assertNotEqual(second.returncode, 0)
            self.assertEqual(receipt.read_bytes(), original)


class CampaignJourneyTests(unittest.TestCase):
    def test_seeded_journeys_replay_valid_origin_specific_transitions(self):
        namespace = runpy.run_path(str(DRIVER.with_name("journeys.py")))
        generate = namespace["generate"]
        first = list(generate(42))
        self.assertEqual(first, list(generate(42)))
        self.assertNotEqual(first, list(generate(43)))
        self.assertEqual(len(first), 40)
        observed_origins = set()
        for journey in first:
            self.assertEqual(tuple(step.action for step in journey),
                             ("mint", "use", "transition", "echo", "use", "observe", "restart", "reopen"))
            origin = journey[0].variant
            observed_origins.add(origin)
            self.assertIn(journey[2].variant, namespace["FOLLOWUPS"][origin])
            self.assertIn(journey[1].variant, namespace["USES"])
            self.assertIn(journey[4].variant, namespace["USES"])
        self.assertEqual(observed_origins, set(namespace["MINTS"]))
        with self.assertRaisesRegex(ValueError, "journey count must be positive"):
            list(generate(42, 0))

    def test_legacy_projection_checks_both_the_diagnostic_and_attachment_paths(self):
        namespace = runpy.run_path(str(DRIVER.with_name("legacy_overlays.py")))
        legacy_outputs = namespace["legacy_outputs"]
        for leaked in (False, True):
            with self.subTest(leaked=leaked), tempfile.TemporaryDirectory() as temporary:
                profile = Path(temporary)
                config = profile / "config"
                project = config / "projects" / "fixture-project"
                project.mkdir(parents=True)
                received = []

                class AttachmentHandler(BaseHTTPRequestHandler):
                    def do_POST(self):
                        payload = self.rfile.read(int(self.headers["Content-Length"]))
                        received.append((self.path, self.headers["Authorization"], payload))
                        (project / "note.txt").write_bytes(payload)
                        if leaked:
                            (project / "unexpected.log").write_bytes((config / "api.token").read_bytes())
                        result = json.dumps({"bytes": len(payload)}).encode()
                        self.send_response(201)
                        self.send_header("Content-Length", str(len(result)))
                        self.end_headers()
                        self.wfile.write(result)

                    def log_message(self, *_):
                        pass

                def diagnostic_export(app, route):
                    self.assertEqual(route, "/v1/diagnostics/export")
                    output = io.BytesIO()
                    with ZipFile(output, mode="w") as archive:
                        archive.writestr("logs/capture-history.log", (config / "capture-history.log").read_bytes())
                        if leaked:
                            archive.writestr("stale/mcp.yaml", b"legacy settings")
                    return output.getvalue()

                with HTTPServer(("127.0.0.1", 0), AttachmentHandler) as server:
                    worker = Thread(target=server.serve_forever)
                    worker.start()
                    try:
                        app = SimpleNamespace(url=f"http://127.0.0.1:{server.server_port}", token="fixture-token")
                        markers, facts = legacy_outputs(app, profile, "fixture-project", diagnostic_export)
                    finally:
                        server.shutdown()
                        worker.join()

                self.assertEqual(len(received), 1)
                route, auth, payload = received[0]
                self.assertEqual(route, "/v1/projects/fixture-project/attachments?filename=note.txt&mime=text/plain")
                self.assertEqual(auth, "Bearer fixture-token")
                self.assertEqual(payload, (config / "capture-history.log").read_bytes())
                self.assertTrue(all(marker not in payload for marker in markers))
                self.assertEqual(facts, {"legacy_files_present": True, "diagnostics_marker": True,
                                         "diagnostics_excluded": not leaked, "host_attachment_written": True,
                                         "host_data_excluded": not leaked})


if __name__ == "__main__":
    unittest.main()
