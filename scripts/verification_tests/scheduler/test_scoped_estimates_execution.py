"""Admission uses passing package timings without authorizing reuse of their results."""

from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import verification_batch as batch
import verification_history as history
import verification_plan as plan
from verification_lifecycle.forecast import CAPTURE, discovery_name, forecast, list_arguments, shared_stage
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
            running = {"ticket": "1", "name": "active", "state": "running", "workers": 2, "locks": ["build"],
                       "started_at": now, "estimate": history.scoped_estimate(record, packages, 2)}
            waiter = {"ticket": "2", "name": "exclusive", "state": "queued", "workers": 4, "locks": ["*"]}
            record["packages"]["d"] = [1, 1, 20]
            for selection, locks, admitted in [(packages, [], True), ([*packages, "missing"], [], False),
                                               (packages, ["build"], False), ([*packages, "d"], [], False)]:
                with self.subTest(selection=selection, locks=locks):
                    duration = history.scoped_estimate(record, selection, 2)
                    candidate = {"ticket": "3", "name": "later", "state": "queued", "workers": 2, "locks": locks, "estimate": duration}
                    self.assertEqual(resources.blocked_reason(candidate, [running, waiter], now) is None, admitted)
                    if admitted:
                        extra = {**candidate, "state": "running", "started_at": now}
                        self.assertEqual(resources.shadow_start(waiter, [running, extra], now),
                                         resources.shadow_start(waiter, [running], now))
                        self.assertIsNone(resources.blocked_reason(waiter, [], now + duration))

    def test_request_charges_each_phase_until_it_finishes(self):
        with tempfile.TemporaryDirectory() as root, patch.object(resources, "capacity", return_value=4):
            queue = execution.Queue(Path(root) / "queue", Path(root) / "history")
            names = ["./internal/api", "./internal/session"]
            stage, = plan.expand(["test:digest"], names)
            packages = [plan.module_path() + name[1:] for name in names]
            timings = {name: {"elapsed": seconds, "exit_code": 0} for name, seconds in zip(packages, [30, 20])}

            def request_seconds():
                admission, = batch.request_admissions(queue, {"stages": [stage]}, 4)
                return admission["estimate"]

            self.assertIsNone(request_seconds())
            for _ in range(history.MIN_SAMPLES):
                history.record_package_durations(queue, plan.stage_key(stage), timings, 37)
                history.record_duration(queue, [CAPTURE], 3)
            self.assertIsNone(request_seconds())
            key = discovery_name(list_arguments(stage))
            for _ in range(history.MIN_SAMPLES):
                history.record_duration(queue, [key], 2)
            self.assertEqual(request_seconds(), 42)
            self.assertEqual(batch.capture_admission(queue, {"order": 1})["estimate"], 3)
            with resources.Reservation(queue, queue.lock_file, "batch", "selection", {"locks": [], "workers": 1},
                                       4, history_name=key) as reservation:
                self.assertTrue(reservation.try_acquire())
                self.assertEqual(reservation.entry["estimate"], 2)
            self.assertEqual(forecast(queue, stage, 2, {}, packages), 37)
            self.assertIsNone(forecast(queue, stage, 2, {}, [*packages, "unknown"]))
            other, = plan.expand(["test:digest"], ["./internal/..."])
            self.assertIsNone(forecast(queue, other, 2, history.read_history(queue)))
            whole, = plan.expand(["test:digest"])
            self.assertEqual(shared_stage([({}, whole, [], 0), ({}, stage, packages, 0)]), stage)
            self.assertIsNone(forecast(queue, whole, 2, history.read_history(queue)))

    def test_discovery_identity_and_runtime_respect_build_and_package_limits(self):
        with tempfile.TemporaryDirectory() as root:
            queue = execution.Queue(Path(root) / "queue", Path(root) / "history")
            stage, = plan.expand(["test:digest"], ["./a", "./b", "-p=1"])
            reordered = {**stage, "packages": ["./b", "./a", "./a"]}
            command = list_arguments(reordered)
            self.assertEqual(discovery_name(list_arguments(stage)), discovery_name(command))
            self.assertEqual(command[-3:], reordered["packages"])
            tagged = {**stage, "options": ["--tags", "stress", "--race"]}
            self.assertNotEqual(discovery_name(list_arguments(stage)), discovery_name(list_arguments(tagged)))
            timings = {name: {"elapsed": 7, "exit_code": 0} for name in ["a", "b"]}
            for _ in range(history.MIN_SAMPLES):
                history.record_package_durations(queue, plan.stage_key(stage), timings, 9)
            self.assertEqual(forecast(queue, stage, 4, {}, ["a", "b"]), 16)
            self.assertIsNone(forecast(queue, tagged, 4, {}, ["a", "b"]))
