"""Managed macOS desktop entry point, opt-in after the native seat release."""
from __future__ import annotations

import os
from pathlib import Path
import subprocess
import sys
import unittest

from grounding.suites.gb08_presentation.native_cases import NATIVE_CASES


@unittest.skipUnless(
    sys.platform == "darwin" and os.environ.get("GND_DEN_NATIVE_MACOS") == "1",
    "Run only during an authorized macOS native seat.",
)
class TestMacOSNativeDen(unittest.TestCase):
    def test_scripted_den_slots(self):
        root = Path(os.environ["GND_DEN_EVIDENCE"]).resolve(strict=True)
        if not root.is_dir():
            self.fail("Native evidence must reside in its pre-created campaign directory.")
        inputs = {
            "--app": "GND_DEN_APP",
            "--desktop-sha256": "GND_DEN_APP_SHA256",
            "--engine": "GND_DEN_ENGINE",
            "--engine-sha256": "GND_DEN_ENGINE_SHA256",
            "--product-root": "GND_DEN_PRODUCT_ROOT",
            "--product-commit": "GND_DEN_PRODUCT_COMMIT",
        }
        args = [part for flag, var in inputs.items() for part in (flag, os.environ[var])]
        for case in NATIVE_CASES:
            with self.subTest(case=case.selector):
                subprocess.run([
                    sys.executable, "-B", "-m",
                    "grounding.suites.gb08_presentation.native_desktop", *args,
                    "--selector", case.selector, "--output", str(root / case.selector),
                ], env={**os.environ, "PYTHONPATH": str(Path(__file__).resolve().parents[3])}, check=True)
