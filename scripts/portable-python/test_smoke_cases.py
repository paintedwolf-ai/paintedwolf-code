"""Exercise the guest smoke workloads with the pinned host Python packages."""

import contextlib
import io
from pathlib import Path
import runpy
import sys
import tempfile
import unittest
from unittest.mock import patch


SMOKE_CASES = Path(__file__).with_name("smoke-test") / "smoke_cases.py"
BUILDER = Path(__file__).with_name("build-image.py")


class SmokeCasesTests(unittest.TestCase):
    def test_all_smoke_workloads_complete(self):
        output = io.StringIO()
        with tempfile.TemporaryDirectory() as tmp:
            builder = runpy.run_path(str(BUILDER))
            builder["install_wasi_pure_python_rpds"](BUILDER.parent, {"version": "0.25.1"}, Path(tmp))
            with (patch.object(sys, "path", [tmp, *sys.path]),
                  patch.object(sys, "dont_write_bytecode", True),
                  contextlib.redirect_stdout(output)):
                runpy.run_path(str(SMOKE_CASES), run_name="__main__")
        self.assertIn("ALL 15 GUEST CHECKS PASSED", output.getvalue())

    def test_failure_is_collected(self):
        smoke = runpy.run_path(str(SMOKE_CASES))

        def fails():
            raise ValueError("fixture error")

        with contextlib.redirect_stdout(io.StringIO()), contextlib.redirect_stderr(io.StringIO()):
            smoke["check"]("fixture", fails)
        self.assertEqual(smoke["FAILURES"], [("fixture", "ValueError: fixture error")])
