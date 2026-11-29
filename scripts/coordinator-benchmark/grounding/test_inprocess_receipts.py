import hashlib
import json
from pathlib import Path
import subprocess
from tempfile import TemporaryDirectory
import unittest
from unittest.mock import patch

from grounding import inprocess_driver as driver


class InProcessReceiptTests(unittest.TestCase):
    def setUp(self):
        scratch = TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.scratch = Path(scratch.name).resolve()
        self.product = self.scratch / "product"
        self.package = self.product / "lycaon/internal/evidence"
        self.package.mkdir(parents=True)
        self.gitdir = self.scratch / "worktree-metadata"
        self.gitdir.mkdir()
        (self.product / ".git").write_text(f"gitdir: {self.gitdir}\n")
        self.target = self.package / "grounding_fixture_test.go"
        self.input = self.package / "grounding_cases.jsonl"
        self.existing = self.package / "existing_test.go"
        self.existing.write_text("package evidence\n")
        self.source = self.scratch / self.target.name
        self.source.write_text("package evidence\n// fixture\n")
        self.cases = self.scratch / "cases.jsonl"
        self.cases.write_text('{"case":"fixture"}\n')
        self.plan = driver.InProcessPlan(
            product_root=self.product, packages=("./internal/evidence",), run_pattern="TestGrounding",
            overlay_path=driver.write_test_overlay(
                self.scratch / "overlay.json",
                {str(self.target.relative_to(self.product)): str(self.source)},
                product_root=self.product,
            ),
            input_files={self.input.relative_to(self.product): self.cases},
        )
        self.targets = [str(p.relative_to(self.product)) for p in (self.target, self.input)]
        self.changed = self.targets
        self.receipt = self.scratch / "task-receipt.json"
        self.raw = self.scratch / "fixture-stage-go.json"
        self.raw.write_text('{"Action":"pass","Test":"TestGrounding/group/fixture"}\n')
        self.receipt.write_text(json.dumps({
            "status": "passed", "source_commit": "captured-source",
            "evidence": [{"results": {"go": {"stage_id": "fixture-stage", "raw": str(self.raw)}}}],
        }))
        git = patch.object(driver, "_git", side_effect=self.git)
        git.start()
        self.addCleanup(git.stop)

    def git(self, root, *args):
        self.assertEqual(root, self.product)
        replies = {
            ("rev-parse", "HEAD"): self.plan.expected_commit,
            ("rev-parse", "HEAD^{tree}"): self.plan.expected_tree,
            ("branch", "--show-current"): "gnd-verify/fixture",
            ("rev-parse", "--absolute-git-dir"): str(self.gitdir),
            ("status", "--porcelain", "--untracked-files=all"): "",
            ("diff", "--name-only", "-z", self.plan.expected_commit, "captured-source"):
                "\0".join(self.changed) + "\0",
        }
        return replies[args]

    def managed_child(self, command, *, cwd, capture_output, text, check):
        self.assertEqual(command, ["./task", "test:digest", "--", "-run", "TestGrounding", "./internal/evidence"])
        self.assertEqual(cwd, self.product)
        self.assertEqual(self.target.read_bytes(), self.source.read_bytes())
        self.assertEqual(self.input.read_bytes(), self.cases.read_bytes())
        return subprocess.CompletedProcess(command, 0, f"task output (receipt {self.receipt})\n", "")

    def git_show(self, command):
        self.assertEqual(command[:4], ["git", "-C", str(self.product), "show"])
        source, path = command[4].split(":", 1)
        self.assertEqual(source, "captured-source")
        self.assertIn(path, self.targets)
        return (self.product / path).read_bytes()

    def assert_fixtures_released(self):
        self.assertFalse(self.target.exists())
        self.assertFalse(self.input.exists())
        self.assertEqual(self.existing.read_text(), "package evidence\n")

    def test_managed_success_preserves_exact_source_receipt_and_execution_count(self):
        out = self.scratch / "evidence"
        with (
            patch.object(driver.subprocess, "run", side_effect=self.managed_child),
            patch.object(driver.subprocess, "check_output", side_effect=self.git_show),
        ):
            result = driver.run_inprocess_plan(self.plan, out_dir=out, expected_count=1)
        self.assertEqual(result["returncode"], 0)
        self.assertEqual(result["stdout"], self.raw.read_text())
        self.assertEqual((out / "verification-receipt.json").read_bytes(), self.receipt.read_bytes())
        expected_hashes = {
            target: hashlib.sha256(source.read_bytes()).hexdigest()
            for target, source in zip(self.targets, (self.source, self.cases))
        }
        self.assertEqual(json.loads((out / "staged-fixtures.json").read_text()), expected_hashes)
        self.assertEqual(json.loads((out / "instance-count.json").read_text()),
                         {"expected": 1, "executed": 1, "skipped_tests": [], "valid": True})
        self.assert_fixtures_released()

    def test_bad_captured_source_releases_only_owned_staged_files(self):
        self.changed = self.targets + [str(self.existing.relative_to(self.product))]
        out = self.scratch / "invalid-capture"
        with patch.object(driver.subprocess, "run", side_effect=self.managed_child):
            with self.assertRaises(RuntimeError):
                driver.run_inprocess_plan(self.plan, out_dir=out, expected_count=1)
        self.assertTrue((out / "verification-receipt.json").is_file())
        self.assertFalse((out / "instance-count.json").exists())
        self.assert_fixtures_released()

    def test_child_launch_failure_releases_owned_staged_files(self):
        failure = FileNotFoundError("./task")

        def child_start_failure(*args, **kwargs):
            self.managed_child(*args, **kwargs)
            raise failure

        with patch.object(driver.subprocess, "run", side_effect=child_start_failure):
            with self.assertRaises(FileNotFoundError) as raised:
                driver.run_inprocess_plan(self.plan, out_dir=self.scratch / "failed-launch")
        self.assertIs(raised.exception, failure)
        self.assert_fixtures_released()
