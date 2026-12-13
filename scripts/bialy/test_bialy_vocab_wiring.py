"""Tests that Bialy scripts read declared head names and decision kinds."""

from __future__ import annotations

import importlib.util
import pathlib
import sys
import unittest

THIS_DIR = pathlib.Path(__file__).resolve().parent
SCRIPTS_DIR = THIS_DIR.parent
for d in (str(THIS_DIR), str(SCRIPTS_DIR)):
    if d not in sys.path:
        sys.path.insert(0, d)

import adopt_heads
import corpus
import replay_eval


class BialyVocabWiringTests(unittest.TestCase):
    def test_declared_heads_and_kinds(self) -> None:
        self.assertIn("turn-load", adopt_heads.HEADS)
        self.assertEqual(adopt_heads.PRELOAD_HEAD, adopt_heads.HEADS[0])
        self.assertIn("answer_only", corpus.KINDS)
        self.assertEqual(replay_eval.TURN_LOAD_HEAD, adopt_heads.HEADS[0])
        self.assertEqual(replay_eval.VETO_KIND, corpus.KINDS[0])

        spec = importlib.util.spec_from_file_location("stage_decide_heads", SCRIPTS_DIR / "stage-decide-heads.py")
        mod = importlib.util.module_from_spec(spec)
        assert spec and spec.loader
        spec.loader.exec_module(mod)
        self.assertEqual(mod.REQUIRED, set(adopt_heads.HEADS))


if __name__ == "__main__":
    unittest.main()
