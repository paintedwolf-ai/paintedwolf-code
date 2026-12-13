"""Executable verification for IS01 CF06/CF07 scale corpus and G01 rg_files route."""

from __future__ import annotations

import unittest

from .cf07_g01 import G01_COMMANDS, G01_INDEXED_SEARCH_COMMANDS, _command_for_route
from .is01_oracle_cases import build_scale_tree_spec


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

    def test_cf07_g01_includes_rg_files_and_indexed_search_commands(self) -> None:
        self.assertIn("rg_files", G01_COMMANDS)
        self.assertEqual(_command_for_route("rg_files", "a.go"), "rg --files")
        ids = {c["id"] for c in G01_INDEXED_SEARCH_COMMANDS}
        self.assertIn("is01-rg-files-selective", ids)
        self.assertIn("is01-pipe-rg-fzf", ids)
        self.assertIn("is01-readtags-project", ids)


if __name__ == "__main__":
    unittest.main()
