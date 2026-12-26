#!/usr/bin/env python3
"""The record of a copied module accounts for the copy."""
import hashlib
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

SCRIPT = Path(__file__).resolve().parent / "license_policy" / "third_party_copy.py"
COPIES = Path(__file__).resolve().parent.parent / "third_party"


def run(*arguments):
    return subprocess.run([sys.executable, str(SCRIPT), *map(str, arguments)], capture_output=True, text=True, check=False)


class ThirdPartyCopyExecution(unittest.TestCase):
    def setUp(self):
        scratch = tempfile.TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.upstream = Path(scratch.name) / "upstream"
        self.copy = Path(scratch.name) / "module"
        sources = {"kept.go": "one\ntwo\n", "src/changed.go": "three\nfour\n", "dropped.go": "five\n"}
        for name, text in sources.items():
            for root in (self.upstream, self.copy):
                (root / name).parent.mkdir(parents=True, exist_ok=True)
                (root / name).write_text(text)
        (self.copy / "dropped.go").unlink()
        (self.copy / "src/changed.go").write_text("three\nfour, bounded\n")
        (self.copy / "src/added.go").write_text("six\n")
        (self.copy / "UPSTREAM-MANIFEST.json").write_text(json.dumps({"module": "example.test/module", "files": [
            {"path": name, "sha256": hashlib.sha256(text.encode()).hexdigest(), "included": False} for name, text in sources.items()]}))
        written = run("write", self.copy, self.upstream)
        self.assertEqual(written.returncode, 0, written.stdout + written.stderr)

    def refused(self, name):
        result = run("check", self.copy)
        self.assertEqual(result.returncode, 1, result.stdout + result.stderr)
        self.assertIn(name, result.stdout)

    def test_recorded_copy_passes(self):
        result = run("check", self.copy)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)

    def test_unrecorded_file_is_named(self):
        (self.copy / "src/extra.go").write_text("seven\n")
        self.refused("src/extra.go")

    def test_missing_file_is_named(self):
        (self.copy / "kept.go").unlink()
        self.refused("kept.go")

    def test_edit_outside_the_patch_is_named(self):
        (self.copy / "kept.go").write_text("one\n2\n")
        self.refused("kept.go")

    def test_edit_of_a_patched_file_is_named(self):
        (self.copy / "src/changed.go").write_text("three\nfour, unbounded\n")
        self.refused("src/changed.go")

    def test_write_refuses_another_upstream(self):
        (self.upstream / "kept.go").write_text("another release\n")
        self.assertNotEqual(run("write", self.copy, self.upstream).returncode, 0)

    def test_write_needs_the_upstream(self):
        self.assertEqual(run("write", self.copy).returncode, 2)

    def test_fzf_copy_is_its_record(self):
        result = run("check", COPIES / "fzf")
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)


if __name__ == "__main__":
    unittest.main()
