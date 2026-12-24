"""Worker bounds and launch order for Go packages."""

from datetime import datetime, timedelta, timezone
import heapq
import json
import random
import unittest

from verification_history import package_work, record_package_durations
from verification_lifecycle.package_workers import allocate, package_workers
from verification_plan import execution_environment, expand, request, stage_key
from verification_resources import bounded_environment, go_stage_environment
from verification_results import package_results
from verification_tests import support


def measured(work, share, tests, spread, width, nested=False):
    """What the recorders make of a package with `work` seconds, `share` of them processor time, in equal
    tests beside each other up to `width`. A spread package's tests use all of its processors themselves.
    Nested tests run below a serial subtest."""
    each = work * (1 - share + (share / width if spread else share)) / tests
    wall = each * tests / (1 if spread else min(width, tests))
    parent = "TestAll/serial" if nested else "TestAll"
    names = [f"{parent}/case{i}" for i in range(tests)] if tests > 1 else ["TestOnly"]

    def at(seconds):
        return (datetime(2026, 1, 1, tzinfo=timezone.utc) + timedelta(seconds=seconds)).isoformat()
    rows = [{"Action": "run", "Test": "TestAll/serial", "Time": at(0)}] * nested
    rows += [{"Action": "pause", "Test": name} for name in names] * (tests > 1)
    rows += [{"Action": "pass", "Test": name, "Elapsed": each} for name in names]
    rows += [{"Action": "pass", "Test": "TestAll/serial", "Elapsed": 0, "Time": at(wall)}] * nested
    rows += [{"Action": "pass", "Test": "TestAll", "Elapsed": wall if nested else 0}] * (tests > 1) + [{"Action": "pass"}]
    report = package_results("\n".join(json.dumps({"Package": "p", **row}) for row in rows), 0, 0)
    event = {"elapsed": wall, "cpu": {"user_seconds": work * share * .75, "system_seconds": work * share * .25}}
    return package_work(event, report["test_seconds"]["p"])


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

    def test_a_package_weighs_the_same_whatever_width_it_was_given(self):
        # One test that both waits and computes on several processors is the mixture no measurement separates.
        kinds = [(share, tests, False) for share in (0, .1, .5, .9, 1) for tests in (1, 7, 60)]
        kinds += [(share, tests, True) for share in (0, 1) for tests in (1, 7)]
        kinds = [(*kind, nested) for kind in kinds for nested in (False, True) if kind[1] > 1 or not nested]
        for share, tests, spread, nested in kinds:
            for work in (10, 300, 4000):
                for width in range(1, 25):
                    with self.subTest(share=share, tests=tests, spread=spread, nested=nested, work=work, width=width):
                        self.assertAlmostEqual(measured(work, share, tests, spread, width, nested), work, places=4)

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
                                 {name: {"elapsed": seconds, "exit_code": 0} for name, seconds in local.items()}, {})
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
