"""Worker bounds and launch order for Go packages."""

import heapq
import json
import random
import unittest

from verification_execute import package_order, shard_packages
from verification_history import package_work, record_package_durations
from verification_lifecycle.package_workers import allocate, package_workers
from verification_plan import execution_environment, expand, request, stage_key
from verification_resources import bounded_environment, go_stage_environment
from verification_results import package_results
from verification_tests import support


def measured(work, share, tests, spread, width):
    """What the recorders make of a package with `work` seconds, `share` of them processor time, in equal
    tests beside each other up to `width`. A spread package's tests use all of its processors themselves."""
    each = work * (1 - share + (share / width if spread else share)) / tests
    names = [f"TestAll/case{i}" for i in range(tests)] if tests > 1 else ["TestOnly"]
    rows = [{"Action": "pause", "Test": name} for name in names] * (tests > 1)
    rows += [{"Action": "pass", "Test": name, "Elapsed": each} for name in names]
    rows += [{"Action": "pass", "Test": "TestAll", "Elapsed": 0}] * (tests > 1) + [{"Action": "pass"}]
    report = package_results("\n".join(json.dumps({"Package": "p", **row}) for row in rows), 0, 0)
    event = {"elapsed": each * tests / (1 if spread else min(width, tests)),
             "cpu": {"user_seconds": work * share * .75, "system_seconds": work * share * .25}}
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
        for share, tests, spread in kinds:
            for work in (10, 300, 4000):
                for width in range(1, 25):
                    with self.subTest(share=share, tests=tests, spread=spread, work=work, width=width):
                        self.assertAlmostEqual(measured(work, share, tests, spread, width), work)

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
    def check_command(self, hosted, local, order, *, packages=("./shared", "./good", "./bad"), extra_env=None):
        self.calls.unlink(missing_ok=True)
        self.queue.pause("fixture")
        timings = self.root / "timings.json"
        timings.write_text(json.dumps(hosted))
        if local:
            record_package_durations(self.queue, stage_key(expand(["test:digest"])[0]),
                                     {name: {"elapsed": seconds, "exit_code": 0} for name, seconds in local.items()}, {})
        process = self.start("test:digest", "--", *packages,
                             env={**self.env, "PW_GO_TIMINGS": str(timings), **(extra_env or {})})
        self.queued(1)
        self.queue.resume()
        expected_code = 1 if order and "bad" in order else 0
        self.collect(process, expected_code)
        expected = [{"packages": ["fixture/" + name for name in order]}] if order is not None else []
        self.assertEqual(self.records(), expected)

    def test_local_measurement_supersedes_hosted_and_unknown_precedes_short(self):
        self.check_command({"fixture/good": 60, "fixture/shared": 1, "unselected": 10000},
                           {"fixture/shared": 300}, ["shared", "bad", "good"])

    def test_equal_measurements_keep_name_order_ahead_of_unknown(self):
        self.check_command({"fixture/shared": 90}, {"fixture/good": 90}, ["good", "shared", "bad"])

    def test_sharded_local_measurement_supersedes_hosted_and_unknown_launches_first(self):
        self.check_command({"fixture/good": 60, "fixture/shared": 1, "unselected": 10000},
                           {"fixture/shared": 300}, ["bad", "shared", "good"],
                           extra_env={"PW_GO_SHARD": "1/1"})

    def test_sharded_equal_measurements_follow_unknowns_in_name_order(self):
        self.check_command({"fixture/shared": 90}, {"fixture/good": 90}, ["bad", "good", "shared"],
                           extra_env={"PW_GO_SHARD": "1/1"})

    def test_all_known_measurements_retain_measured_ordering(self):
        hosted = {"fixture/bad": 10, "fixture/good": 60, "fixture/shared": 30}
        self.check_command(hosted, {}, ["good", "shared", "bad"])
        self.check_command(hosted, {}, ["good", "shared", "bad"], extra_env={"PW_GO_SHARD": "1/1"})

    def test_zero_measurement_is_measured_and_follows_unmeasured_when_sharded(self):
        hosted = {"fixture/good": 0, "fixture/shared": 5}
        # Unsharded control: mean is 2.5, so unmeasured bad lands between shared (5) and good (0).
        self.check_command(hosted, {}, ["shared", "bad", "good"])
        # Sharded: unmeasured bad launches first, ahead of measured shared (5) and good (0).
        self.check_command(hosted, {}, ["bad", "shared", "good"], extra_env={"PW_GO_SHARD": "1/1"})

    def test_invalid_hosted_timings_use_shared_validity_rule_for_unsharded_and_sharded(self):
        hosted = {"fixture/bad": True, "fixture/good": -5, "fixture/shared": 10, "unrelated": "bad"}
        # Unsharded control: only shared (10) is valid, so mean is 10 and measured shared precedes unknowns on tie.
        self.check_command(hosted, {}, ["shared", "bad", "good"])
        # Sharded: invalid entries classify as unmeasured and launch first by name ahead of measured shared.
        self.check_command(hosted, {}, ["bad", "good", "shared"], extra_env={"PW_GO_SHARD": "1/1"})

    def test_without_measurements_the_command_keeps_name_order(self):
        self.check_command({}, {}, ["bad", "good", "shared"])

    def test_supervised_shard_membership_uses_frozen_plan_while_launch_uses_local_history(self):
        hosted = {"fixture/shared": 100, "fixture/good": 10}
        local = {"fixture/good": 500, "fixture/bad": 1}
        all_packages = ["fixture/bad", "fixture/good", "fixture/shared"]
        launched = []
        for shard in ("1/2", "2/2"):
            expected_share = shard_packages(all_packages, shard, hosted)
            expected_order = [name.removeprefix("fixture/")
                              for name in package_order(expected_share, {**hosted, **local}, sharded=True)]
            self.check_command(hosted, local, expected_order, extra_env={"PW_GO_SHARD": shard})
            launched.append(expected_share)
        self.assertEqual(sorted(p for part in launched for p in part), all_packages)
        self.assertFalse(set(launched[0]) & set(launched[1]))

    def test_supervised_empty_shard_settles_without_launching_go(self):
        self.check_command({"fixture/good": 10}, {}, None, packages=("./good",), extra_env={"PW_GO_SHARD": "2/2"})
