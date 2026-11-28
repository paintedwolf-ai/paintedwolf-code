"""Managed entry point selected by the workstation for a staged GB09 case."""
import os
from pathlib import Path
import unittest

from grounding.suites.gb09_exploration.fixtures import SCENARIOS
from grounding.suites.gb09_exploration.orchestration import run_forwarded_case


class ManagedCase(unittest.TestCase):
    def test_forwarded_case(self):
        root = Path.home() / ".local/share/paintedwolf-grounding-bug-bash"
        run = os.environ["GND_D171_RUN_ID"]
        evidence = root / "evidence" / run
        admission = os.environ["GND_D171_ADMISSION"]
        disposable = os.environ.pop("GND_D171_LOOPBACK_KEY")
        scenario = next(row for row in SCENARIOS if row.selector == os.environ["GND_D171_SCENARIO"])
        fixture_limit = os.environ.get("GND_D171_FIXTURE_CONTEXT_LENGTH")
        report = run_forwarded_case(
            scenario=scenario, engine_bin=evidence / "bin/lycaon-dev",
            product_root=root / "worktrees" / f"verify-{run}-main",
            expected_sha256=os.environ["GND_D171_ENGINE_SHA256"],
            expected_commit=os.environ["GND_D171_PRODUCT_COMMIT"],
            output=evidence / admission, provider_base=os.environ["GND_D171_PROVIDER_BASE"],
            disposable_key=disposable, admission_id=admission,
            fixture_context_length=int(fixture_limit) if fixture_limit else None,
        )
        self.assertIs(report["provider_boundary_verified"], True)
        self.assertEqual(set(report["effective_pools"]), {"coordinator", "lite", "agent_pool"})
        self.assertTrue(all(turn["execution"]["submission_status"] == "complete" for turn in report["turns"]))
        self.assertTrue(report["sessions"])
        self.assertTrue(all(row["friction"]["complete"] for row in report["sessions"].values()))
        if scenario.selector == "answer-after-compaction":
            self.assertTrue(report["compaction"]["passed"])
