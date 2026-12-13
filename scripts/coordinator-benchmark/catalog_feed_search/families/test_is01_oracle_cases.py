"""Executable verification and negative controls for IS01 CF06/CF07 cases."""

from __future__ import annotations

from pathlib import Path
import tempfile
import unittest

from .cf06_lookup_symbol_query import _seed_is01_s04_targets
from .cf07_g01 import G01_COMMANDS, G01_INDEXED_SEARCH_COMMANDS, _command_for_route, evaluate_g01_observation
from .cf07_harness import CapturedToolCall
from .is01_oracle_cases import build_scale_tree_spec, main as is01_main


class TestIS01OracleCases(unittest.TestCase):
    def test_scale_tree_exact_half_at_10k_and_100k(self) -> None:
        spec10k = build_scale_tree_spec(dirs=100, files_per_dir=100, target_count=10, shared_prefix_decl=250)
        self.assertEqual(spec10k.half_match_count, 5000)
        self.assertEqual(len(spec10k.target_paths), 10)
        self.assertEqual(len(spec10k.prefix_decl_paths), 250)

        spec100k = build_scale_tree_spec(dirs=1000, files_per_dir=100, target_count=10, shared_prefix_decl=250)
        self.assertEqual(spec100k.half_match_count, 50000)
        self.assertEqual(len(spec100k.target_paths), 10)
        self.assertEqual(len(spec100k.prefix_decl_paths), 250)

    def _make_call(self, stdout: str) -> CapturedToolCall:
        return CapturedToolCall(
            tool_name="command",
            args={"command": "rg --files"},
            call_id="c1",
            outcome="completed",
            rejection_code="",
            stdout=stdout,
            stderr="",
            status_code=0,
            stop_code="",
            generation_id=1,
            fresh=True,
            declared_gaps=(),
            tool_result_json="{}",
            model_facing_message="",
        )

    def test_cf07_g01_rg_files_positive_and_negative_controls(self) -> None:
        self.assertIn("rg_files", G01_COMMANDS)
        self.assertEqual(_command_for_route("rg_files", "a.go"), "rg --files")
        ref = {"a.go", "sub/b.go"}

        # Positive: exact match passes.
        ok_call = self._make_call("a.go\nsub/b.go\n")
        res_ok = evaluate_g01_observation("rg_files", ok_call, cold_no_complete_gen=False, tree_mutated_during_call=False, ref_files_before=ref, ref_files_after=ref)
        self.assertEqual(res_ok["verdict"], "PASS", res_ok)

        # Negative control 1: empty output on non-empty tree MUST fail.
        empty_call = self._make_call("")
        res_empty = evaluate_g01_observation("rg_files", empty_call, cold_no_complete_gen=False, tree_mutated_during_call=False, ref_files_before=ref, ref_files_after=ref)
        self.assertNotEqual(res_empty["verdict"], "PASS", res_empty)
        self.assertTrue(res_empty["issues"])

        # Negative control 2: invented path absent from reference MUST fail.
        invented_call = self._make_call("a.go\nsub/b.go\ninvented.go\n")
        res_inv = evaluate_g01_observation("rg_files", invented_call, cold_no_complete_gen=False, tree_mutated_during_call=False, ref_files_before=ref, ref_files_after=ref)
        self.assertNotEqual(res_inv["verdict"], "PASS", res_inv)
        self.assertTrue(res_inv["issues"])

        # Negative control 3: omitted stable file under moving tree MUST fail.
        omitted_call = self._make_call("a.go\n")
        res_omit = evaluate_g01_observation("rg_files", omitted_call, cold_no_complete_gen=False, tree_mutated_during_call=True, ref_files_before=ref, ref_files_after=ref | {"moving/c.go"})
        self.assertNotEqual(res_omit["verdict"], "PASS", res_omit)
        self.assertTrue(res_omit["issues"])

    def test_cf06_s04_is01_target_seeding(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            paths: list[str] = []
            added = _seed_is01_s04_targets(Path(td), paths)
            self.assertEqual(len(added), 2)
            for rel in added:
                self.assertTrue((Path(td) / rel).is_file())
        ids = {c["id"] for c in G01_INDEXED_SEARCH_COMMANDS}
        self.assertIn("is01-rg-files-selective", ids)
        self.assertIn("is01-pipe-rg-fzf", ids)
        self.assertIn("is01-readtags-project", ids)

        payload = is01_main(["4", "4", "2", "4"])
        self.assertEqual(payload["files"], 16)
        self.assertEqual(payload["half_match_count"], 8)


if __name__ == "__main__":
    unittest.main()
