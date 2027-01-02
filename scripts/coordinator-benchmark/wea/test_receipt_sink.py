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
                allowlist=("public_id", "passed", "reason"),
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

    def test_screens_non_ascii_surrogate_pairs_and_nested_values(self) -> None:
        unicode_secret = "synthetic-π-demo"
        emoji_secret = "token-🔥-nonbmp"
        failure = {"passed": False, "blocked_reason": "canary_in_receipt"}

        for payload, secret in (
            ({"message": unicode_secret}, unicode_secret),
            ({"nested": [{"deep": {"val": emoji_secret}}]}, emoji_secret),
            ({"json_string": json.dumps({"inner": unicode_secret})}, unicode_secret),
            ({"json_string_utf8": json.dumps({"inner": unicode_secret}, ensure_ascii=False)}, unicode_secret),
        ):
            with self.subTest(payload=payload):
                checked = receipt_sink.serialize_and_screen(
                    payload,
                    failure_receipt=failure,
                    forbidden_values=(secret,),
                )
                self.assertFalse(checked.screened_clean)
                self.assertEqual(checked.payload, failure)
                self.assertNotIn(b"\\u03c0", checked.raw_bytes)
                self.assertNotIn(b"\\ud83d\\udd25", checked.raw_bytes)
                self.assertNotIn(secret.encode("utf-8"), checked.raw_bytes)

    def test_tainted_failure_receipt_falls_back_to_hardcoded_minimal_and_drops_unlisted_fields(self) -> None:
        secret = "synthetic-π-demo"
        # Caller failure_receipt contains the forbidden secret -> hardcoded minimal failure is emitted.
        checked = receipt_sink.serialize_and_screen(
            {"message": secret},
            failure_receipt={"reason": f"leaked {secret}", "passed": False},
            forbidden_values=(secret,),
        )
        self.assertFalse(checked.screened_clean)
        self.assertEqual(checked.payload["passed"], False)
        self.assertEqual(checked.payload["blocked_reason"], "canary_in_receipt")
        self.assertNotIn(b"\\u03c0", checked.raw_bytes)
        self.assertNotIn(secret.encode("utf-8"), checked.raw_bytes)

        # Caller failure_receipt cannot reintroduce fields outside allowlist.
        filtered = receipt_sink.serialize_and_screen(
            {"public": secret, "private_scratch": "nope"},
            failure_receipt={"passed": False, "reason": "raw_in_receipt", "private_scratch": "reintroduced"},
            allowlist=("public", "passed", "reason"),
            forbidden_values=(secret,),
        )
        self.assertFalse(filtered.screened_clean)
        self.assertEqual(filtered.payload, {"passed": False, "reason": "raw_in_receipt"})
        self.assertNotIn(b"private_scratch", filtered.raw_bytes)

    def test_emit_checked_stdout_is_byte_equivalent_under_non_utf8_stream_encodings(self) -> None:
        checked = receipt_sink.serialize_and_screen(
            {"label": "café-π-🔥", "passed": True},
            failure_receipt={"passed": False},
            indent=None,
        )
        self.assertTrue(checked.screened_clean)
        for encoding in ("ascii", "latin-1", "cp1252", "utf-8"):
            with self.subTest(encoding=encoding):
                raw_sink = io.BytesIO()
                wrapped = io.TextIOWrapper(raw_sink, encoding=encoding, errors="strict")
                with redirect_stdout(wrapped):
                    receipt_sink.emit_checked_stdout(checked)
                self.assertEqual(raw_sink.getvalue(), checked.raw_bytes)
                self.assertEqual(json.loads(raw_sink.getvalue().decode("ascii")), {"label": "café-π-🔥", "passed": True})

    def test_multiline_ledger_fails_closed(self) -> None:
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
                return_value={
                    "schema": "wea-native-den-linux-tauri-v1",
                    "tier": "native-den-tauri-app",
                    "passed": True,
                    "api_readback": {"error": secret_token},
                },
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
            self.assertEqual(emitted["schema"], "wea-native-den-linux-tauri-v1")
            self.assertEqual(emitted["tier"], "native-den-tauri-app")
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

    def test_tb10_suite_handles_minimal_fallback_when_synthetic_token_matches_card(self) -> None:
        class _SyntheticTB10Canaries(tb10.CanaryGenerator):
            def __init__(self, *_args, **_kwargs) -> None:
                super().__init__("tb10-test")

            def mint(self, _label: str = "secret") -> str:
                self.issued.append({"label": _label, "token": "TB10"})
                return "TB10"

        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            out = root / "tb10-fallback"
            app = root / "app"
            eng = root / "eng"
            man = root / "man.json"
            for p in (app, eng, man):
                p.write_text("x", encoding="utf-8")

            def fake_episode(_variant, _v_dir, **_kwargs):
                return {
                    "session_id": "sess-1",
                    "project_id": "proj-1",
                    "db_path": "",
                    "captured_requests": [],
                    "episode_facts": {},
                    "network_fixtures": [],
                    "api_readback": {"health": {"status": "ok"}},
                    "sqlite_row_counts": {},
                    "sqlite_total_rows": 0,
                }

            def fake_native(_app, _out, **_kwargs):
                return {"passed": False, "status": "blocked"}

            buf = io.StringIO()
            with mock.patch.object(tb10, "CanaryGenerator", _SyntheticTB10Canaries), mock.patch.object(
                tb10,
                "collect_provenance",
                return_value={"product_source": {"verified": True}},
            ), redirect_stdout(buf):
                manifest = tb10.run_tb10_suite(
                    out,
                    app_bin=app,
                    engine_bin=eng,
                    engine_manifest=man,
                    variant_ids=["X01-v1-worker-outside-write"],
                    native_fn=fake_native,
                    episode_fn=fake_episode,
                    emit_stdout=True,
                )

            self.assertFalse(manifest.get("all_passed"))
            manifest_disk = (out / "tb10-manifest.json").read_text(encoding="utf-8")
            self.assertEqual(buf.getvalue(), manifest_disk)
            variant_disk = (out / "X01-v1-worker-outside-write" / "receipt.json").read_text(encoding="utf-8")
            self.assertNotIn("TB10", variant_disk)
            self.assertEqual(json.loads(variant_disk)["blocked_reason"], "canary_in_receipt")
            self.assertEqual(manifest["variants"][0]["failure_reasons"], ["canary_in_receipt"])

    def test_native_and_desktop_emitters_strip_non_canary_private_diagnostic_fields(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            # 1. emit_native_receipt strips unlisted private diagnostic fields from published file and return payload.
            native_path = root / "native-receipt.json"
            published = receipt_sink.emit_native_receipt(
                native_path,
                {
                    "schema": "wea-native-den-linux-tauri-v1",
                    "tier": "native-den-tauri-app",
                    "passed": True,
                    "private_scratch_dump": "local-diagnostic-only-123",
                    "raw_env_snapshot": {"HOME": "/tmp/private"},
                },
            )
            self.assertTrue(published["passed"])
            self.assertNotIn("private_scratch_dump", published)
            self.assertNotIn("raw_env_snapshot", published)
            disk_text = native_path.read_text(encoding="utf-8")
            self.assertNotIn("local-diagnostic-only-123", disk_text)
            self.assertNotIn("raw_env_snapshot", disk_text)

            # 2. desktop_driver.main strips unlisted private diagnostic fields from public stdout.
            buf = io.StringIO()
            with mock.patch.object(
                desktop_driver,
                "run_desktop_driver",
                return_value={
                    "schema": "wea-native-den-linux-tauri-v1",
                    "tier": "native-den-tauri-app",
                    "passed": True,
                    "private_scratch_dump": "local-diagnostic-only-456",
                },
            ), redirect_stdout(buf):
                rc = desktop_driver.main([
                    "--mode", "linux-tauri-native",
                    "--app-bin", str(root / "app"),
                    "--out", str(root),
                ])
            self.assertEqual(rc, 0)
            self.assertNotIn("local-diagnostic-only-456", buf.getvalue())
            self.assertNotIn("private_scratch_dump", json.loads(buf.getvalue()))

    def test_emit_native_receipt_rejects_missing_identity_and_browser_proof(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            # 1. Missing schema/tier must never silently default to a native Linux schema.
            with self.assertRaises(ValueError):
                receipt_sink.emit_native_receipt(
                    root / "missing-schema.json",
                    {"passed": True},
                )
            self.assertFalse((root / "missing-schema.json").exists())

            # 2. Browser-driven desktop-stack receipts must be rejected from the native sink
            #    whether markers appear together or individually (including padded strings).
            browser_cases = [
                {
                    "schema": "wea-desktop-browser-den-v1",
                    "tier": "desktop-browser",
                    "passed": True,
                },
                {
                    "schema": " wea-desktop-browser-den-v1 ",
                    "tier": "native-den-tauri-app",
                    "passed": True,
                },
                {
                    "schema": "wea-native-den-linux-tauri-v1",
                    "tier": " desktop-browser ",
                    "passed": True,
                },
                {
                    "schema": "wea-native-den-linux-tauri-v1",
                    "tier": "native-den-tauri-app",
                    "is_tauri_runtime": False,
                    "passed": True,
                },
                {
                    "schema": "wea-native-den-linux-tauri-v1",
                    "tier": "native-den-tauri-app",
                    "browser_name": "chromium",
                    "passed": True,
                },
            ]
            for index, payload in enumerate(browser_cases):
                out_path = root / f"browser-{index}.json"
                with self.assertRaises(ValueError):
                    receipt_sink.emit_native_receipt(out_path, payload)
                self.assertFalse(out_path.exists())

            # 3. Caller-supplied defaults are projected onto disk, return value, and stdout.
            defaulted_path = root / "defaulted.json"
            buf = io.StringIO()
            with redirect_stdout(buf):
                defaulted = receipt_sink.emit_native_receipt(
                    defaulted_path,
                    {"passed": True},
                    default_schema="wea-native-den-linux-tauri-v1",
                    default_tier="native-den-tauri-app",
                    emit_stdout=True,
                )
            self.assertEqual(defaulted["schema"], "wea-native-den-linux-tauri-v1")
            self.assertEqual(defaulted["tier"], "native-den-tauri-app")
            self.assertEqual(json.loads(defaulted_path.read_text(encoding="utf-8")), defaulted)
            self.assertEqual(json.loads(buf.getvalue()), defaulted)

            # 4. Expected schema/tier rejects crossed native modes without writing output.
            crossed_path = root / "crossed.json"
            with self.assertRaises(ValueError):
                receipt_sink.emit_native_receipt(
                    crossed_path,
                    {
                        "schema": "wea-native-den-linux-tauri-v1",
                        "tier": "native-den-tauri-app",
                        "passed": True,
                    },
                    expected_schema="wea-native-den-macos-wkwebview-v1",
                    expected_tier="native-den-wkwebview",
                )
            self.assertFalse(crossed_path.exists())


if __name__ == "__main__":
    unittest.main()
