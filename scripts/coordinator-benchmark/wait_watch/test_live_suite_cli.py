"""Receipt and selection controls for the live Wait and Watch entry points."""

from contextlib import redirect_stderr, redirect_stdout
import hashlib
import io
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

from wait_watch import suite_ww03, suite_ww04, suite_ww08


class LiveSuiteCLIControls(unittest.TestCase):
    def test_empty_and_duplicate_sidecar_selections_are_refused_before_launch(self):
        with tempfile.TemporaryDirectory() as temp:
            out = Path(temp) / "receipt"
            cases = (
                (suite_ww03, suite_ww03.WW03_SIDECAR_SLOTS[0]),
                (suite_ww04, suite_ww04.WW04_SLOTS[0]),
            )
            for suite, slot in cases:
                for selection in ([], [slot, slot]):
                    with self.subTest(suite=suite.__name__, selection=selection), redirect_stderr(io.StringIO()):
                        with self.assertRaises(SystemExit) as failure:
                            suite.main(["--engine", "unused", "--out", str(out), "--slots", *selection])
                        self.assertEqual(failure.exception.code, 2)
                        self.assertFalse(out.exists())
            for selection in ("", ",", ",".join((suite_ww08.SIDECAR_SLOTS[0],) * 2)):
                with self.subTest(suite="WW08", selection=selection), redirect_stderr(io.StringIO()):
                    with self.assertRaises(SystemExit) as failure:
                        suite_ww08.main(["--out", str(out), "--slots", selection])
                    self.assertEqual(failure.exception.code, 2)
                    self.assertFalse(out.exists())

    def test_ww03_runner_failure_is_recorded_with_an_exact_bundle_digest(self):
        with tempfile.TemporaryDirectory() as temp, redirect_stdout(io.StringIO()):
            root = Path(temp)
            engine = root / "engine"
            engine.write_bytes(b"fixture engine")
            slot = suite_ww03.WW03_SIDECAR_SLOTS[0]
            bundle = {"status": "failed", "run_id": "fixture", "assertions": {"delivered": False}, "elapsed_ms": 0}
            with patch.dict(suite_ww03.SLOT_RUNNERS, {slot: lambda *args, **kwargs: bundle}):
                code = suite_ww03.main(["--engine", str(engine), "--out", str(root), "--slots", slot])
            self.assertEqual(code, 1)
            summary = json.loads((root / "ww03-summary.json").read_text())
            self.assertFalse(summary["all_passed"])
            entry, = summary["slots"]
            saved = Path(entry["bundle_path"]).read_bytes()
            self.assertEqual(json.loads(saved), bundle)
            self.assertEqual(entry["bundle_sha256"], hashlib.sha256(saved).hexdigest())

    def test_ww08_browser_witness_is_written_but_does_not_qualify_native_slots(self):
        with tempfile.TemporaryDirectory() as temp, redirect_stdout(io.StringIO()):
            root = Path(temp)
            code = suite_ww08.main(["--out", str(root), "--native-den-guest", "--surface", "browser"])
            self.assertEqual(code, 1)
            receipt = json.loads((root / "ww08-browser-slot.json").read_text())
            self.assertEqual(receipt["den"]["status"], "not_run")
            self.assertFalse(receipt["satisfies_native_slot"])

    def test_ww08_requires_passed_native_scenario_even_when_keyboard_smoke_passes(self):
        cases = (
            ("blocked", True, True, 1),
            ("passed", False, False, 1),
            ("passed", True, False, 1),
            ("passed", True, True, 0),
        )
        with tempfile.TemporaryDirectory() as temp:
            for status, slot, scenario, expected in cases:
                with self.subTest(status=status, slot=slot, scenario=scenario), redirect_stdout(io.StringIO()):
                    receipt = {"den": {"status": status}, "satisfies_native_slot": slot, "scenario_verified": scenario}
                    with patch.object(suite_ww08, "run_native_den_guest", return_value=receipt):
                        self.assertEqual(suite_ww08.main(["--out", temp, "--native-den-guest"]), expected)
