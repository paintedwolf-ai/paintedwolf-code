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
