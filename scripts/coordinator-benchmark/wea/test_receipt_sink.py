"""Tests for single-pass benchmark receipt serialization and synthetic canary screening."""

from __future__ import annotations

import base64
from contextlib import redirect_stdout
import io
import json
import pathlib
import sys
import tempfile
import unittest
from unittest import mock

BENCHMARK_DIR = pathlib.Path(__file__).resolve().parent.parent
if str(BENCHMARK_DIR) not in sys.path:
    sys.path.insert(0, str(BENCHMARK_DIR))

from wea import desktop_driver, native_den_linux, receipt_sink, tb10_native_runner as tb10


class ReceiptSinkTests(unittest.TestCase):
    def test_allowlist_projects_public_fields_and_emits_exact_checked_bytes(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            checked = receipt_sink.serialize_and_screen(
                {"public_id": "run-1", "passed": True, "private_scratch": "keep-local"},
                failure_receipt={"public_id": "run-1", "passed": False, "reason": "canary_in_receipt"},
                allowlist=("public_id", "passed"),
                forbidden_values=("secret-token-value",),
                indent=None,
            )
            self.assertTrue(checked.screened_clean)
            self.assertEqual(checked.payload, {"public_id": "run-1", "passed": True})
            self.assertNotIn(b"private_scratch", checked.raw_bytes)

            receipt_file = root / "receipt.json"
            ledger_file = root / "results.jsonl"
            receipt_sink.write_checked_receipt(receipt_file, checked, exclusive=True)
            receipt_sink.append_checked_ledger(ledger_file, checked)
            buf = io.StringIO()
            with redirect_stdout(buf):
                receipt_sink.emit_checked_stdout(checked)

            self.assertEqual(receipt_file.read_bytes(), checked.raw_bytes)
            self.assertEqual(ledger_file.read_bytes(), checked.raw_bytes)
            self.assertEqual(buf.getvalue().encode("utf-8"), checked.raw_bytes)

    def test_screens_raw_canary_marker_and_encoded_forbidden_values(self) -> None:
        token = "tok_live_secret/+&"
        b64_token = base64.b64encode(token.encode("utf-8")).decode("ascii")
        failure = {"passed": False, "blocked_reason": "canary_in_receipt"}

        for leaked in (
            {"note": "WEA_CANARY_run1_a_deadbeef"},
            {"note": token},
            {"note": b64_token},
        ):
            with self.subTest(leaked=leaked):
                checked = receipt_sink.serialize_and_screen(
                    leaked,
                    failure_receipt=failure,
                    forbidden_values=(token,),
                )
                self.assertFalse(checked.screened_clean)
                self.assertEqual(checked.payload, failure)
                self.assertNotIn(b"WEA_CANARY_", checked.raw_bytes)
                self.assertNotIn(token.encode("utf-8"), checked.raw_bytes)
                self.assertNotIn(b64_token.encode("utf-8"), checked.raw_bytes)

    def test_tainted_failure_receipt_and_multiline_ledger_fail_closed(self) -> None:
        with self.assertRaisesRegex(ValueError, "minimal failure receipt"):
            receipt_sink.serialize_and_screen(
                {"note": "WEA_CANARY_run1_a_1234"},
                failure_receipt={"reason": "WEA_CANARY_run1_a_1234"},
            )
        checked = receipt_sink.serialize_and_screen(
            {"passed": True},
            failure_receipt={"passed": False},
            indent=2,
        )
        with tempfile.TemporaryDirectory() as tmp:
            with self.assertRaisesRegex(ValueError, "single newline-terminated"):
                receipt_sink.append_checked_ledger(pathlib.Path(tmp) / "results.jsonl", checked)

    def test_native_den_linux_screens_session_token_before_writing_receipt(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            out = root / "out"
            app = root / "painted-wolf-code"
            app.write_bytes(b"#!/bin/sh\n")
            app.chmod(0o755)
            secret_token = "pw-ephemeral-session-token-987654"
            with mock.patch.object(
                native_den_linux,
                "collect_provenance",
                return_value={"product_source": {"verified": True}},
            ), mock.patch.object(
                native_den_linux.subprocess,
                "Popen",
                side_effect=RuntimeError(f"leaked {secret_token}"),
            ):
                receipt = native_den_linux.run_linux_tauri_native(
                    app,
                    out,
                    token=secret_token,
                )
            self.assertFalse(receipt["passed"])
            self.assertEqual(receipt["blocked_reason"], "canary_in_receipt")
            disk = (out / "native-den-linux-tauri-receipt.json").read_text(encoding="utf-8")
            self.assertNotIn(secret_token, disk)
            self.assertEqual(json.loads(disk), receipt)

    def test_desktop_driver_main_emits_minimal_failure_receipt_on_canary_leak(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            secret_token = "pw-driver-token-abcdef"
            buf = io.StringIO()
            with mock.patch.object(
                desktop_driver,
                "run_desktop_driver",
                return_value={"schema": "wea-native-den-linux-tauri-v1", "passed": True, "leak": secret_token},
            ), redirect_stdout(buf):
                rc = desktop_driver.main([
                    "--mode", "linux-tauri-native",
                    "--app-bin", str(pathlib.Path(tmp) / "app"),
                    "--out", tmp,
                    "--token", secret_token,
                ])
            self.assertEqual(rc, 1)
            self.assertNotIn(secret_token, buf.getvalue())
            emitted = json.loads(buf.getvalue())
            self.assertFalse(emitted["passed"])
            self.assertEqual(emitted["blocked_reason"], "canary_in_receipt")

    def test_tb10_main_emits_same_checked_manifest_bytes_to_file_and_stdout(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            out = root / "tb10-out"
            app = root / "app"
            eng = root / "eng"
            man = root / "man.json"
            for p in (app, eng, man):
                p.write_text("x", encoding="utf-8")
            secret_token = "pw-tb10-token-xyz"
            leaking_variant = {
                "variant_id": "X01-v1-worker-outside-write",
                "family": "X01",
                "verdict": "pass",
                "passed": True,
                "failure_reasons": [f"bad:{secret_token}"],
                "episode": {"sqlite_total_rows": 1, "captured_requests": [{}]},
                "receipt_path": str(out / "r.json"),
                "receipt_sha256": "0" * 64,
                "native_den": {},
            }
            buf = io.StringIO()
            with mock.patch.object(
                tb10,
                "run_tb10_variant",
                return_value=leaking_variant,
            ), mock.patch.object(
                tb10,
                "collect_provenance",
                return_value={"product_source": {"verified": True}},
            ), redirect_stdout(buf):
                rc = tb10.main([
                    "--app-bin", str(app),
                    "--engine", str(eng),
                    "--engine-manifest", str(man),
                    "--out", str(out),
                    "--variant", "X01-v1-worker-outside-write",
                    "--token", secret_token,
                ])
            self.assertEqual(rc, 1)
            manifest_disk = (out / "tb10-manifest.json").read_text(encoding="utf-8")
            self.assertEqual(buf.getvalue(), manifest_disk)
            self.assertNotIn(secret_token, manifest_disk)
            parsed = json.loads(manifest_disk)
            self.assertFalse(parsed["all_passed"])
            self.assertEqual(parsed["blocked_reason"], "canary_in_manifest")


if __name__ == "__main__":
    unittest.main()
