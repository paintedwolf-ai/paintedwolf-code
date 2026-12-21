"""Worker bounds for Go build actions and the test binaries they launch."""

import heapq
import random
import unittest

from verification_lifecycle.package_workers import allocate, package_workers
from verification_plan import execution_environment, request
from verification_resources import bounded_environment, go_stage_environment


class PackageWorkerTests(unittest.TestCase):
    def test_each_schedule_fits_the_grant_even_when_the_longest_package_builds_last(self):
        rng = random.Random(0)
        for grant in range(1, 49):
            for count in (1, 2, 3, 6, 13, 60, rng.randint(1, 100)):
                packages = [str(i) for i in range(count)]
                for history in ({}, {"0": 500}, {p: 2 for p in packages}, {p: 0 for p in packages},
                                {p: rng.choice([0, 0.1, 5, 5, 9000]) for p in packages if rng.randrange(3)},
                                {p: 500 if p == "0" else 1 for p in packages},
                                {p: 300 if p in ("0", "1") else 1 for p in packages[:-1]}):
                    with self.subTest(grant=grant, count=count, history=history):
                        slots, default, overrides = package_workers(grant, packages, history)
                        share = grant // min(count, grant)
                        if not history or count == 1:
                            self.assertEqual((slots, default, overrides), (min(count, grant), share, {}))
                        for p in set(packages) - history.keys():
                            self.assertEqual(overrides.get(p, default), share)
                        # Every slot may compile, or any subset of extra widths can run at once.
                        self.assertLessEqual(slots * default + sum(n - default for n in overrides.values()), grant)
                        for order in (packages, reversed(packages)):
                            running = []
                            for p in order:
                                now = heapq.heappop(running)[0] if len(running) == slots else 0
                                width = overrides.get(p, default)
                                self.assertGreaterEqual(width, 1)
                                heapq.heappush(running, (now + history.get(p, 1), width))
                                self.assertLessEqual(sum(n for _, n in running), grant)

    def test_dominant_packages_receive_capacity_from_the_build_slots(self):
        for grant, count, dominant in ((6, 2, 1), (6, 40, 1), (18, 80, 2), (24, 12, 2)):
            packages = list(range(count))
            durations = {p: 8000 if p < dominant else 1 for p in packages}
            slots, width, overrides = package_workers(grant, packages, durations)
            for p in range(dominant):
                self.assertGreater(overrides[p], grant // min(grant, count))
            self.assertGreaterEqual(slots, 2)
            self.assertGreaterEqual(width, 1)

    def test_explicit_limits_and_race_stages_retain_their_existing_bounds(self):
        packages = ["a", "b", "c"]
        durations = {"a": 500, "b": 1}
        for race, env in ((True, {}), (False, {"GO_TEST_P": "1"}), (False, {"GOMAXPROCS": "2"})):
            bounded = allocate({**env, "PW_TEST_PACKAGE_WORKERS": "stale"}, 6, packages, durations, race)
            self.assertEqual(bounded, env)
        self.assertEqual(allocate({}, 6, packages, durations, False, ["-cpu=1,2"]), {})
        for name in ("race", "race=true", "cpu=1,2", "test.cpu=2", "parallel=1", "p=1"):
            for prefix in ("-", "--"):
                env = execution_environment({"GOFLAGS": f"-tags=integration {prefix}{name}"})
                stage = request(["test:digest"], env)["stages"][0]
                self.assertNotIn("PW_TEST_PACKAGE_WORKERS", allocate(env, 6, packages, durations, False, stage["flags"]))
        env = allocate({}, 6, packages, durations, False)
        stage = bounded_environment(go_stage_environment(env, 6, packages, False), 6)
        self.assertEqual(stage["GOFLAGS"], "-trimpath -p=3")
        self.assertEqual(stage["GOMAXPROCS"], "1")
