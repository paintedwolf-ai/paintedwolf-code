"""Flexible profiles borrow no capacity from active work or an earlier waiter."""

import unittest

from verification_lifecycle.grants import grant, limited_git


class GrantTests(unittest.TestCase):
    def test_only_running_workers_count_and_only_declared_floors_allow_shrinking(self):
        for capacity in (1, 2, 6, 12, 36, 48):
            nominal = max(1, capacity // 2)
            fixed = {"workers": nominal}
            for free in range(capacity + 1):
                records = [{"state": "running", "workers": capacity - free},
                           {"state": "queued", "workers": capacity}]
                self.assertEqual(grant(fixed, records, capacity), nominal)
                for floor in range(1, nominal + 2):
                    demand = grant({**fixed, "floor": floor}, records, capacity)
                    with self.subTest(capacity=capacity, free=free, floor=floor):
                        if free < min(nominal, floor):
                            self.assertGreater(demand, free)
                        else:
                            self.assertEqual(demand, min(free, nominal))

    def test_git_children_keep_existing_configuration_but_do_not_fan_out(self):
        inherited = {"GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": "core.fsmonitor", "GIT_CONFIG_VALUE_0": "false"}
        env = limited_git(inherited)
        effective = {env[f"GIT_CONFIG_KEY_{i}"]: env[f"GIT_CONFIG_VALUE_{i}"] for i in range(int(env["GIT_CONFIG_COUNT"]))}
        self.assertEqual(effective.pop("core.fsmonitor"), "false")
        self.assertEqual(effective, dict.fromkeys(["checkout.workers", "pack.threads", "index.threads", "grep.threads"], "1"))
        self.assertEqual(inherited["GIT_CONFIG_COUNT"], "1")

    def test_shrinking_cannot_borrow_an_estimate_for_more_workers(self):
        from verification_lifecycle.grants import allocated
        from verification_resources import blocked_reason, shadow_start
        from unittest.mock import patch

        active = {"ticket": "a", "name": "build", "locks": ["build"], "state": "running", "order": 1,
                  "workers": 7, "started_at": 100, "estimate": 30}
        older = {"ticket": "b", "name": "full", "locks": [], "state": "queued", "order": 2,
                 "workers": 6, "floor": 2}
        later = {"ticket": "c", "name": "later", "locks": [], "state": "queued", "order": 3,
                 "workers": 6, "floor": 2, "estimate": 1}
        with patch("verification_resources.capacity", return_value=12):
            self.assertEqual(shadow_start(older, [active], 100), 100)
            self.assertIsNotNone(blocked_reason(later, [active, older], 100))
            self.assertIsNone(blocked_reason(older, [active, later], 100))
            self.assertIsNotNone(blocked_reason({**older, "locks": ["build"]}, [active], 100))
            grant_now = allocated(older, [active], 12)
            self.assertEqual(grant_now["workers"], 5)
            self.assertEqual(older["workers"], 6)
            protected = {**older, "workers": 12, "locks": ["*"], "floor": 12}
            self.assertIsNotNone(blocked_reason(later, [active, protected], 100))
            self.assertIsNone(blocked_reason({**later, "workers": 5}, [active, protected], 100))

    def test_package_bounds_preserve_single_package_and_weighted_work(self):
        from verification_lifecycle.grants import useful_width
        from verification_resources import bounded_environment, go_stage_environment

        for workers in (2, 6, 18, 24):
            for count in range(1, workers * 2):
                packages = list(range(count))
                env = bounded_environment(go_stage_environment({}, workers, packages, False), workers)
                bounds = min(count, workers) * max(1, workers // count)
                self.assertEqual(useful_width(workers, packages, env, {}), bounds)
                self.assertEqual(useful_width(workers, packages, env, dict.fromkeys(packages, 1)), bounds)
                if count >= 2:
                    self.assertEqual(useful_width(workers, packages, env, {0: 1000, 1: 3}), workers)

    def test_catalog_limits_propagate_from_queued_request_to_the_admitted_stage(self):
        from pathlib import Path
        import tempfile
        from unittest.mock import patch

        import verification_batch as batch
        import verification_plan as plan
        import verification_resources as resources
        from verification_tests.support import execution

        with tempfile.TemporaryDirectory() as root, patch.object(resources, "capacity", return_value=12), \
                patch.object(resources, "dedicated_host", return_value=False):
            queue = execution.Queue(Path(root) / "queue", Path(root) / "history")
            catalog = plan.catalog()
            digest, = plan.expand(["test:digest"], ["./internal/api"])
            narrow = resources.stage_profile(queue, digest, catalog, 12, {"GOMAXPROCS": "1"}, ["pkg"])
            self.assertEqual(narrow["workers"], narrow["floor"])
            for option in ["-race", "--cpu=4", "-p=2", "--parallel=4"]:
                for inherited in (True, False):
                    env = {"GOFLAGS": option} if inherited else {}
                    stage = digest if inherited else {**digest, "flags": [option]}
                    self.assertNotIn("floor", resources.stage_profile(queue, stage, catalog, 12, env, ["pkg"]))
            with patch.object(resources, "dedicated_host", return_value=True):
                self.assertNotIn("floor", resources.stage_profile(queue, digest, catalog, 12, {}, ["pkg"]))

            for name, spec in catalog["resources"].items():
                if "floor" not in spec:
                    continue
                stage = digest if name == "go" else plan.expand([name])[0]
                admission, = batch.request_admissions(queue, {"stages": [stage]}, 12)
                self.assertEqual(admission["floor"], spec["floor"])
                self.assertEqual(admission["workers"], 6)
                with resources.Reservation(queue, queue.lock_file, "batch", "busy", {"locks": [], "workers": 7},
                                           12) as busy, \
                        resources.Reservation(queue, queue.lock_file, "batch", name, spec, 12, flexible=True) as held:
                    self.assertTrue(busy.try_acquire())
                    self.assertTrue(held.try_acquire())
                    self.assertEqual(held.entry["workers"], 5)
                    self.assertEqual(held.entry["admitted_workers"], 5)
                    self.assertEqual(held.entry["locks"], spec["locks"])
                    env = resources.bounded_environment({}, held.entry["workers"])
                    self.assertLessEqual(int(env["GO_TEST_P"]) * int(env["GOMAXPROCS"]), 5)
                with resources.Reservation(queue, queue.lock_file, "batch", name, spec, 12) as fixed:
                    self.assertNotIn("floor", fixed.entry)
