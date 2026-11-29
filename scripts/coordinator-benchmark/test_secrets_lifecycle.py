"""Exercise synthetic controls through the campaign CLI."""

import json
from pathlib import Path
import platform
import subprocess
import sys
import tempfile
import unittest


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


if __name__ == "__main__":
    unittest.main()
