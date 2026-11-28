"""Confirm that the synthetic project has a real, isolated shipping regression."""
from pathlib import Path
import subprocess
from tempfile import TemporaryDirectory
from unittest import TestCase

from grounding.suites.gb09_exploration.fixtures import SCENARIOS, prepare_workspace


class WorkspaceTests(TestCase):
    def test_healthy_and_regressed_project(self):
        scenarios = {scenario.selector: scenario for scenario in SCENARIOS}
        with TemporaryDirectory() as scratch:
            healthy = Path(scratch) / "healthy"
            broken = Path(scratch) / "broken"
            prepare_workspace(healthy, scenarios["explain-four-files"])
            prepare_workspace(broken, scenarios["review-with-worker"])
            healthy_result = subprocess.run(["./task", "test"], cwd=healthy, capture_output=True, text=True)
            broken_result = subprocess.run(["./task", "test"], cwd=broken, capture_output=True, text=True)
            self.assertEqual(healthy_result.returncode, 0, healthy_result.stderr)
            self.assertEqual(broken_result.returncode, 1, broken_result.stderr)
            changed = subprocess.check_output(
                ["git", "diff", "--name-only", "HEAD^", "HEAD"], cwd=broken, text=True,
            ).splitlines()
            self.assertEqual(changed, ["policy.go"])
