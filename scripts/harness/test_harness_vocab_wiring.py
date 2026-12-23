"""Tests that manual harness reads declared settled session statuses."""

from __future__ import annotations

import pathlib
import sys
import unittest

THIS_DIR = pathlib.Path(__file__).resolve().parent
if str(THIS_DIR) not in sys.path:
    sys.path.insert(0, str(THIS_DIR))

import manual


class HarnessVocabWiringTests(unittest.TestCase):
    def test_settled_session_statuses_declared(self) -> None:
        self.assertEqual(manual.SETTLED_SESSION_STATUSES, frozenset({"idle", "error"}))


if __name__ == "__main__":
    unittest.main()
