"""Worker bounds and launch order for Go packages."""

import heapq
import json
import random
import unittest

from verification_history import package_seconds, record_package_durations
from verification_lifecycle.package_workers import allocate, package_workers
from verification_plan import execution_environment, expand, request, stage_key
from verification_resources import bounded_environment, go_stage_environment
from verification_tests import support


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

    def test_a_width_does_not_undo_itself_when_the_package_is_measured_with_it(self):
        for grant in range(2, 25):
            for count in (2, 6, 40, 140):
                for longest in (10, 60, 300, 4000):
                    with self.subTest(grant=grant, count=count, longest=longest):
                        work = {str(i): longest if i == 0 else 20 for i in range(count)}
                        slots, default, overrides = package_workers(grant, list(work), work)
                        measured = {p: package_seconds({"elapsed": seconds / overrides.get(p, default),
                                                        "cpu": {"user_seconds": seconds * .75, "system_seconds": seconds * .25}})
                                    for p, seconds in work.items()}
                        self.assertEqual(package_workers(grant, list(work), measured), (slots, default, overrides))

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


class PackageWorkerOrderTests(support.BatchFixture):
    def check_command(self, hosted, local, order):
        timings = self.root / "timings.json"
        timings.write_text(json.dumps(hosted))
        record_package_durations(self.queue, stage_key(expand(["test:digest"])[0]),
                                 {name: {"elapsed": seconds, "exit_code": 0} for name, seconds in local.items()})
        process = self.start("test:digest", "--", "./shared", "./good", "./bad",
                             env={**self.env, "PW_GO_TIMINGS": str(timings)})
        self.queued(1)
        self.queue.resume()
        self.collect(process, 1)
        self.assertEqual(self.records(), [{"packages": ["fixture/" + name for name in order]}])

    def test_local_measurement_supersedes_hosted_and_unknown_precedes_short(self):
        self.check_command({"fixture/good": 60, "fixture/shared": 1, "unselected": 10000},
                           {"fixture/shared": 300}, ["shared", "bad", "good"])

    def test_equal_measurements_keep_name_order_ahead_of_unknown(self):
        self.check_command({"fixture/shared": 90}, {"fixture/good": 90}, ["good", "shared", "bad"])

    def test_without_measurements_the_command_keeps_name_order(self):
        self.check_command({}, {}, ["bad", "good", "shared"])
