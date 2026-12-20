"""Admission uses passing package timings without authorizing reuse of their results."""

from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import verification_history as history
import verification_resources as resources
from verification_state import read_state
from verification_tests.support import execution


class ScopedEstimateTests(unittest.TestCase):
    def test_recorded_work_fits_only_inside_the_protected_window(self):
        with tempfile.TemporaryDirectory() as root, patch.object(resources, "capacity", return_value=4):
            queue = execution.Queue(Path(root) / "queue", Path(root) / "history")
            packages = ["a", "b", "c"]
            for setup in (2, 2, 5):
                outcomes = {name: {"elapsed": duration, "exit_code": 0}
                            for name, duration in zip(packages, [10, 8, 6])}
                history.record_package_durations(queue, "stage", outcomes, 10 + setup)
            record = read_state(history.durations_path(queue))["stage"]
            self.assertEqual(history.scoped_estimate(record, packages, 2), 19)
            self.assertEqual(history.scoped_estimate(record, packages, 1), 29)
            self.assertIsNone(history.scoped_estimate(record, [*packages, "missing"], 2))
            self.assertIsNone(history.scoped_estimate({**record, "setup": [2, 2]}, packages, 2))

            now = 100
            running = {"ticket": "1", "state": "running", "workers": 2, "locks": ["build"],
                       "started_at": now, "estimate": history.scoped_estimate(record, packages, 2)}
            waiter = {"ticket": "2", "state": "queued", "workers": 4, "locks": ["*"]}
            record["packages"]["d"] = [1, 1, 20]
            for selection, locks, admitted in [(packages, [], True), ([*packages, "missing"], [], False),
                                               (packages, ["build"], False), ([*packages, "d"], [], False)]:
                with self.subTest(selection=selection, locks=locks):
                    duration = history.scoped_estimate(record, selection, 2)
                    candidate = {"ticket": "3", "state": "queued", "workers": 2, "locks": locks, "estimate": duration}
                    self.assertEqual(resources.blocked_reason(candidate, [running, waiter], now) is None, admitted)
                    if admitted:
                        extra = {**candidate, "state": "running", "started_at": now}
                        self.assertEqual(resources.shadow_start(waiter, [running, extra], now),
                                         resources.shadow_start(waiter, [running], now))
                        self.assertIsNone(resources.blocked_reason(waiter, [], now + duration))
