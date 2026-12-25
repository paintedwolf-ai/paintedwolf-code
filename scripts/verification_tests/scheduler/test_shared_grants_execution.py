"""Flexible profiles borrow no capacity from active work or an earlier waiter."""

import os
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
        from verification_resources import allocated, blocked_reason, shadow_start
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

    def test_a_stream_of_flexible_work_uses_free_workers_without_delaying_an_earlier_waiter(self):
        import verification_resources as resources
        from unittest.mock import patch

        def simulate(cap, wide_locks, floor, stream):
            """Later requests arrive at every step. Returns when the waiter started and what had run beside it."""
            holder = {"ticket": "a", "name": "holder", "locks": ["rust"], "state": "running", "order": 1,
                      "workers": 1, "started_at": 0}
            wide = {"ticket": "b", "name": "wide", "locks": wide_locks, "state": "queued", "order": 2,
                    "workers": max(1, cap // 2)}
            running, queued, beside = [(20, holder)], [wide], 0
            for now in range(100):
                running = [(end, entry) for end, entry in running if end > now]
                if stream:
                    queued.append({"ticket": f"c{now:03}", "name": "later", "locks": ["go"], "shared_locks": ["go"],
                                   "state": "queued", "order": 3 + now, "workers": max(1, cap // 2), "floor": floor})
                for entry in list(queued):
                    records = [held for _, held in running] + queued
                    if resources.blocked_reason(entry, records, now) is not None:
                        continue
                    chosen = resources.allocated(entry, records, cap, now)
                    queued.remove(entry)
                    running.append((now + 7, {**chosen, "state": "running", "started_at": now}))
                    if entry is wide:
                        return now, chosen["workers"], beside
                    beside += 1
                self.assertLessEqual(sum(entry["workers"] for _, entry in running), cap)
            self.fail("later work kept the earlier waiter from starting")

        for cap in (4, 6, 12, 48):
            for locks in (["rust"], ["rust", "go"], ["*"]):
                with self.subTest(capacity=cap, locks=locks), patch.object(resources, "capacity", return_value=cap):
                    alone = simulate(cap, locks, 2, stream=False)
                    started, workers, beside = simulate(cap, locks, 2, stream=True)
                    self.assertEqual((started, workers), alone[:2])
                    self.assertEqual(beside > 0, locks == ["rust"])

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

            fixed = {**digest, "flags": ["-race"]}
            for stages in ([digest, fixed, digest], [fixed, digest, fixed]):
                admissions = batch.request_admissions(queue, {"stages": stages}, 12)
                self.assertCountEqual([entry.get("floor") for entry in admissions],
                                      [None, catalog["resources"]["go"]["floor"]])

            for name, spec in catalog["resources"].items():
                if "floor" not in spec:
                    continue
                stage = digest if name == "go" else plan.expand([name])[0]
                admission, = batch.request_admissions(queue, {"stages": [stage]}, 12)
                self.assertEqual(admission["floor"], spec["floor"])
                self.assertEqual(admission["workers"], 6)
                with resources.Reservation(queue, queue.lock_file, "other-batch", "busy", {"locks": [], "workers": 7},
                                           12) as busy, \
                        resources.Reservation(queue, queue.lock_file, "batch", name, spec, 12, flexible=True) as held:
                    self.assertTrue(busy.try_acquire())
                    self.assertTrue(held.try_acquire())
                    self.assertEqual(held.entry["workers"], 5)
                    self.assertEqual(held.entry["admitted_workers"], 5)
                    self.assertEqual(held.entry["locks"], spec["locks"])
                    parent = {"ticket": held.entry["batch"], "admission": admission}
                    with patch.dict(os.environ, PW_TEST_RESOURCE_FD=str(held.file.fileno())):
                        grant_by_fd = queue.inherited_admission(parent)
                    with patch.dict(os.environ, PW_TEST_RESOURCE_FD=""):
                        self.assertEqual(queue.inherited_admission(parent), grant_by_fd)
                    self.assertEqual(grant_by_fd["workers"], 5)
                    self.assertEqual(grant_by_fd["locks"], spec["locks"])
                    self.assertEqual(grant_by_fd["shared_locks"], spec.get("shared_locks", []))
                    self.assertNotIn("floor", grant_by_fd)
                    env = resources.bounded_environment({}, held.entry["workers"])
                    self.assertLessEqual(int(env["GO_TEST_P"]) * int(env["GOMAXPROCS"]), 5)
                with resources.Reservation(queue, queue.lock_file, "batch", name, spec, 12) as fixed:
                    self.assertNotIn("floor", fixed.entry)

    def test_worker_ceilings_cap_shared_demand_without_changing_smaller_hosts_or_uncapped_resources(self):
        from unittest.mock import patch

        import verification_plan as plan
        import verification_resources as resources

        catalog = plan.catalog()
        shared_spec = next(spec for spec in catalog["resources"].values() if spec["workers"] == "shared")
        uncapped_shared = {key: value for key, value in shared_spec.items() if key != "ceiling"}

        for cap in (1, 2, 4, 6, 12, 24, 36, 48):
            for dedicated in (False, True):
                with patch.object(resources, "capacity", return_value=cap), \
                        patch.object(resources, "dedicated_host", return_value=dedicated):
                    for name, spec in catalog["resources"].items():
                        uncapped = {key: value for key, value in spec.items() if key != "ceiling"}
                        baseline = resources.demand(uncapped, cap)
                        actual = resources.demand(spec, cap)
                        with self.subTest(resource=name, capacity=cap, dedicated=dedicated):
                            if "ceiling" in spec:
                                self.assertLessEqual(actual, spec["ceiling"])
                                self.assertEqual(actual, min(baseline, spec["ceiling"]))
                                if not dedicated and max(1, cap // 2) < spec["ceiling"]:
                                    self.assertEqual(actual, baseline)
                            else:
                                self.assertEqual(actual, baseline)

                    shared_baseline = resources.demand(uncapped_shared, cap)
                    for ceiling in (2, 4, 8):
                        capped = {**uncapped_shared, "ceiling": ceiling}
                        actual = resources.demand(capped, cap)
                        with self.subTest(ceiling=ceiling, capacity=cap, dedicated=dedicated):
                            self.assertLessEqual(actual, ceiling)
                            self.assertEqual(actual, min(shared_baseline, ceiling))
                            if not dedicated and max(1, cap // 2) < ceiling:
                                self.assertEqual(actual, shared_baseline)
                            self.assertEqual(resources.combine([capped])["workers"], actual)

    def test_catalog_accepts_valid_ceilings_and_refuses_invalid_ones(self):
        import copy
        import json
        from pathlib import Path
        import tempfile
        from unittest.mock import patch

        import verification_plan as plan

        base = json.loads(plan.CATALOG.read_text())
        shared_name = next(name for name, spec in base["resources"].items() if spec["workers"] == "shared")
        fixed_name = next(name for name, spec in base["resources"].items() if type(spec["workers"]) is int)

        with tempfile.TemporaryDirectory() as root:
            path = Path(root) / "verification-plan.json"

            def load(mutated):
                path.write_text(json.dumps(mutated))
                with patch.object(plan, "CATALOG", path):
                    return plan.catalog()

            for valid in (2, 6):
                mutated = copy.deepcopy(base)
                mutated["resources"][shared_name]["ceiling"] = valid
                with self.subTest(valid=valid):
                    self.assertEqual(load(mutated)["resources"][shared_name]["ceiling"], valid)

            for invalid in (1, 0, -2, True, False, 2.0, "4", None):
                mutated = copy.deepcopy(base)
                mutated["resources"][shared_name]["ceiling"] = invalid
                with self.subTest(invalid=invalid), self.assertRaises(ValueError):
                    load(mutated)

            for target, override in ((fixed_name, {"ceiling": 4}),
                                     (shared_name, {"locks": [], "workers": "all", "ceiling": 4})):
                mutated = copy.deepcopy(base)
                mutated["resources"][target].update(override)
                with self.subTest(target=target, workers=mutated["resources"][target]["workers"]), \
                        self.assertRaises(ValueError):
                    load(mutated)
