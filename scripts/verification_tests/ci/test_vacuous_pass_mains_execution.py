"""Tests through real main() entry points verifying vacuous-pass sites exit non-zero."""

from __future__ import annotations

from contextlib import ExitStack
import io
from pathlib import Path
import sys
import tempfile
import unittest
from unittest import mock

BENCHMARK_DIR = Path(__file__).resolve().parents[2] / "coordinator-benchmark"
if str(BENCHMARK_DIR) not in sys.path:
    sys.path.insert(0, str(BENCHMARK_DIR))

from catalog_feed_search.families import cf04_k06, cf05_change_feed
from wea import tb06_sidecar_runner, tb08_sidecar_runner


class VacuousPassMainTests(unittest.TestCase):
    def test_cf04_k06_main_exits_nonzero_when_nothing_ran(self):
        empty_report = {
            "family": "K06",
            "base_seed": "seed",
            "generated_planned": 0,
            "edges_planned": 0,
            "generated_passed": 0,
            "generated_failed": 0,
            "edges_passed": 0,
            "edges_failed": 0,
            "generated_results": [],
            "edge_results": [],
            "defect_counts": {},
        }
        with tempfile.TemporaryDirectory() as tmp:
            with ExitStack() as stack:
                stack.enter_context(mock.patch.object(cf04_k06, "run_k06_suite", return_value=empty_report))
                stack.enter_context(mock.patch.object(sys, "stdout", io.StringIO()))
                rc = cf04_k06.main([
                    "--engine-bin", "/bin/true",
                    "--d1-worktree", tmp,
                    "--out-dir", tmp,
                    "--instances", "0",
                ])
        self.assertEqual(rc, 1)

    def test_cf05_change_feed_main_exits_nonzero_when_family_executes_zero_cases(self):
        fake_sidecar = mock.MagicMock()
        fake_sidecar.url = "http://127.0.0.1:1"
        fake_sidecar.token = "tok"
        fake_sidecar.launch_receipt.return_value = {"status": "ok"}
        fake_prov = mock.MagicMock()
        fake_prov.harness_commit = "c" * 40
        fake_prov.harness_tree = "d" * 40
        fake_prov.to_dict.return_value = {"source": "test"}

        with tempfile.TemporaryDirectory() as tmp:
            with ExitStack() as stack:
                stack.enter_context(mock.patch.object(cf05_change_feed, "collect_run_provenance", return_value=fake_prov))
                stack.enter_context(mock.patch.object(cf05_change_feed, "load_repo_boundary_config", return_value=mock.MagicMock()))
                stack.enter_context(mock.patch.object(cf05_change_feed, "start_isolated_sidecar", return_value=fake_sidecar))
                stack.enter_context(mock.patch.object(cf05_change_feed, "CF05SidecarClient", return_value=mock.MagicMock()))
                stack.enter_context(mock.patch.object(cf05_change_feed, "run_family_suite", return_value=[]))
                stack.enter_context(mock.patch.object(cf05_change_feed, "write_evidence_manifest"))
                stack.enter_context(mock.patch.object(sys, "stdout", io.StringIO()))
                rc = cf05_change_feed.main([
                    "--families", "F01",
                    "--binary", "/bin/true",
                    "--d1-worktree", tmp,
                    "--d1-commit", "a" * 40,
                    "--d1-tree", "b" * 40,
                    "--out-dir", tmp,
                ])
        self.assertEqual(rc, 1)

    def test_tb06_main_exits_nonzero_when_zero_slots_ran_or_all_unavailable(self):
        for summary in (
            {"total_slots": 0, "passed": 0, "failed": 0, "unknown": 0},
            {"total_slots": 2, "passed": 0, "failed": 0, "unknown": 0, "unavailable": 2},
        ):
            with tempfile.TemporaryDirectory() as tmp:
                with ExitStack() as stack:
                    stack.enter_context(mock.patch.object(tb06_sidecar_runner, "run_tb06_sidecar_batch", return_value=summary))
                    stack.enter_context(mock.patch.object(sys, "stdout", io.StringIO()))
                    rc = tb06_sidecar_runner.main(["--out-dir", tmp])
            self.assertEqual(rc, 1)

    def test_tb08_main_exits_nonzero_when_zero_slots_ran_or_all_blocked(self):
        for manifest in (
            {
                "run_id": "r1",
                "total_slots": 0,
                "counts_by_family": {},
                "counts_by_verdict": {},
                "all_passed": False,
                "elapsed_seconds": 0.0,
                "receipts": [],
            },
            {
                "run_id": "r2",
                "total_slots": 1,
                "counts_by_family": {"A09": 1},
                "counts_by_verdict": {"blocked": 1},
                "all_passed": False,
                "elapsed_seconds": 0.0,
                "receipts": [{"slot_id": "A09-01", "verdict": "blocked"}],
            },
        ):
            with tempfile.TemporaryDirectory() as tmp:
                with ExitStack() as stack:
                    stack.enter_context(mock.patch.object(tb08_sidecar_runner, "run_tb08_sidecar_slots", return_value=manifest))
                    stack.enter_context(mock.patch.object(sys, "stdout", io.StringIO()))
                    rc = tb08_sidecar_runner.main(["--out", tmp])
            self.assertEqual(rc, 1)


if __name__ == "__main__":
    unittest.main()
