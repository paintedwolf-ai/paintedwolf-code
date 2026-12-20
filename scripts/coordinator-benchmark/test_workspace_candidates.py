import contextlib
import hashlib
import io
import json
import pathlib
import runpy
import shutil
import sys
import tempfile
import types
import unittest
from unittest import mock

import workspace_candidates as wc

STEPS = wc.PLATFORM / "host/next-steps/COMMAND_DATABASE_STOPPED.yaml"
TRACE_ENTRY = wc.PLATFORM / "skills" / wc.TRACE / "SKILL.md"


def digest(text):
    return hashlib.sha256(text.encode()).hexdigest()


class CandidateTreeTests(unittest.TestCase):
    """Each case stages against a small private config and fixture tree."""

    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.tmp = pathlib.Path(tmp.name)
        # The same layout as the checkout, so the program form finds it too.
        self.base = self.tmp / "lycaon" / "config"
        self.fixtures = self.tmp / "lycaon" / "internal/testsetup/relationships/testdata"
        for rel, text in {
            STEPS: "steps: stock\n",
            TRACE_ENTRY: "trace body\n",
            wc.PLATFORM / "skills/inspect-a-database/SKILL.md": "unrelated\n",
        }.items():
            (self.base / rel).parent.mkdir(parents=True, exist_ok=True)
            (self.base / rel).write_text(text)
        self.fixtures.mkdir(parents=True)
        for name, text in {"SKILL.md": "dedicated\n", "pointer.md": "pointer\n", "callers.md": "callers\n", "tables.yaml": "steps: tables\n"}.items():
            (self.fixtures / name).write_text(text)
        for name, value in {"BASE": self.base, "FIXTURES": self.fixtures}.items():
            patcher = mock.patch.object(wc, name, value)
            patcher.start()
            self.addCleanup(patcher.stop)

    def test_each_registered_candidate_changes_only_its_owned_resources(self):
        reference = lambda skill: (wc.PLATFORM / "skills" / skill / "references/callers.md").as_posix()
        self.assertEqual(wc.changes("stock", "targeted"), {})
        self.assertEqual(wc.changes("stock", "tables"), {STEPS.as_posix(): "steps: tables\n"})
        self.assertEqual(wc.changes(wc.TRACE, "targeted"),
                         {TRACE_ENTRY.as_posix(): "trace body\npointer\n", reference(wc.TRACE): "callers\n"})
        dedicated = wc.PLATFORM / "skills" / wc.DEDICATED / "SKILL.md"
        self.assertEqual(wc.changes(wc.DEDICATED, "tables"),
                         {dedicated.as_posix(): "dedicated\n", reference(wc.DEDICATED): "callers\n", STEPS.as_posix(): "steps: tables\n"})

    def test_unregistered_or_conflicting_candidates_are_refused(self):
        for skill, recovery in (("other", "targeted"), ("stock", "other")):
            with self.assertRaisesRegex(ValueError, "unregistered"):
                wc.changes(skill, recovery)
        (self.base / wc.PLATFORM / "skills" / wc.DEDICATED).mkdir(parents=True)
        with self.assertRaisesRegex(ValueError, "conflicts"):
            wc.changes(wc.DEDICATED, "targeted")
        reference = self.base / wc.PLATFORM / "skills" / wc.TRACE / "references/callers.md"
        reference.parent.mkdir(parents=True)
        reference.write_text("installed\n")
        with self.assertRaisesRegex(ValueError, "conflicts"):
            wc.changes(wc.TRACE, "targeted")
        (self.base / STEPS).unlink()
        with self.assertRaisesRegex(ValueError, "missing recovery owner"):
            wc.changes("stock", "tables")

    def test_stage_copies_the_complete_tree_and_records_each_change(self):
        source = wc.inventory(self.base)
        receipt = wc.stage(self.tmp / "cell", wc.TRACE, "tables")
        staged = self.tmp / "cell" / "config"
        self.assertEqual(wc.inventory(self.base), source)
        self.assertEqual((staged / "packs/painted-wolf/platform/skills/inspect-a-database/SKILL.md").read_text(), "unrelated\n")
        self.assertEqual((staged / STEPS).read_text(), "steps: tables\n")
        expected = dict(source, **{name: digest(text) for name, text in wc.changes(wc.TRACE, "tables").items()})
        self.assertEqual(wc.inventory(staged), expected)
        self.assertEqual(receipt["config_root"], str((self.tmp / "cell").resolve()))
        self.assertEqual(receipt["config_sha256"], hashlib.sha256(json.dumps(expected, sort_keys=True).encode()).hexdigest())
        self.assertEqual(receipt["changes"][STEPS.as_posix()], {"before": source[STEPS.as_posix()], "after": digest("steps: tables\n")})
        reference = (wc.PLATFORM / "skills" / wc.TRACE / "references/callers.md").as_posix()
        self.assertIsNone(receipt["changes"][reference]["before"])
        with self.assertRaises(FileExistsError):
            wc.stage(self.tmp / "cell", "stock", "targeted")

    def test_stage_refuses_the_source_tree_and_removes_a_drifted_copy(self):
        with self.assertRaisesRegex(ValueError, "outside the source config"):
            wc.stage(self.base / "nested", "stock", "targeted")
        self.assertFalse((self.base / "nested").exists())

        def drifting(src, dst):
            shutil.copytree(src, dst)
            (pathlib.Path(dst) / "stray.md").write_text("stray\n")

        # Replace only the stager's reference; shutil recurses through its own name.
        with mock.patch.object(wc, "shutil", types.SimpleNamespace(copytree=drifting, rmtree=shutil.rmtree)):
            with self.assertRaisesRegex(ValueError, "drift"):
                wc.stage(self.tmp / "drift", "stock", "tables")
        self.assertFalse((self.tmp / "drift").exists())

    def test_command_line_prints_the_receipt(self):
        root = self.tmp / "cli"
        out = io.StringIO()
        argv = ["workspace_candidates.py", "--root", str(root), "--skill", "stock", "--recovery", "tables"]
        with mock.patch.object(sys, "argv", argv), contextlib.redirect_stdout(out):
            with mock.patch.object(pathlib.Path, "resolve", autospec=True, side_effect=_redirect(self.tmp, pathlib.Path.resolve)):
                runpy.run_path(wc.__file__, run_name="__main__")
        receipt = json.loads(out.getvalue())
        self.assertEqual((receipt["skill"], receipt["recovery"]), ("stock", "tables"))
        self.assertEqual(list(receipt["changes"]), [STEPS.as_posix()])
        self.assertEqual((root / "config" / STEPS).read_text(), "steps: tables\n")


def _redirect(tmp, resolve):
    """Point the script's own module root at the private tree when run as a program."""
    module_file = pathlib.Path(wc.__file__).resolve()

    def side_effect(path, *args, **kwargs):
        resolved = resolve(path, *args, **kwargs)
        if resolved == module_file:
            return tmp / "scripts" / "coordinator-benchmark" / module_file.name
        return resolved

    return side_effect


if __name__ == "__main__":
    unittest.main()
