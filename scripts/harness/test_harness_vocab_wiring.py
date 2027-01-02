"""Tests that manual harness reads declared settled session statuses."""

from __future__ import annotations

import pathlib
import sys
import unittest

THIS_DIR = pathlib.Path(__file__).resolve().parent
BENCH_DIR = THIS_DIR.parent / "coordinator-benchmark"
for directory in (THIS_DIR, BENCH_DIR):
    if str(directory) not in sys.path:
        sys.path.insert(0, str(directory))

import manual
import vocab_catalog


class HarnessVocabWiringTests(unittest.TestCase):
    def test_settled_session_statuses_declared(self) -> None:
        expected = vocab_catalog.session_settled_statuses()
        self.assertTrue(expected)
        self.assertEqual(manual.SETTLED_SESSION_STATUSES, expected)


if __name__ == "__main__":
    unittest.main()
