import copy
import json
import math
from pathlib import Path
import random
import statistics
import tempfile
import unittest
from unittest.mock import patch

import verification_plan
from ci_policy import hosted_execution as ci
from ci_policy import hosted_plan
from ci_policy import hosted_schedule
from verification_execute import measured_packages, package_order, shard_packages
import verification_execute as execution
from verification_tests.ci.fixture_plan import live

BEHAVIOR = live(phase="affected-packages")
ADMISSION, ADMISSION_TESTS = live(phase="admission"), live(phase="admission-tests")
DEN, RACE, CONFINE = live(runs="den:typecheck"), live(runs="test:race", profiles=["nightly"]), live(runs="test:confine:linux")
NIX, BUILD = live(runs="nix:check"), live(runs="check:drift")
SCRIPTS = live(runs="scripts:coverage:changes")
BEHAVIOR_FIRST = f"1/{hosted_plan.lanes()[BEHAVIOR]['shards']}"
STRESS = next(name for name, lane in hosted_plan.lanes().items()
              if lane["targets"] == ["test:stress"] and lane["profiles"] == ["nightly"])


class HostedExecutionTests(unittest.TestCase):
    def setUp(self):
        scope = patch('ci_policy.impact.go_scope', return_value=None)
        scope.start()
        self.addCleanup(scope.stop)

    def test_setup_timing_requires_an_observed_job_start(self):
        for marker, basis in [('1', 'setup-and-execution'), ('', 'execution'), ('invalid', 'execution')]:
            with tempfile.TemporaryDirectory() as directory, \
                    patch.dict(ci.os.environ, {'PW_CI_JOB_STARTED_AT': marker}), \
                    patch.object(ci, 'artifact_root', return_value=Path(directory)), \
                    patch.object(ci.subprocess, 'call', return_value=0):
                ci.run_lane(DEN)
                timing = json.loads((Path(directory) / 'ci/timings.json').read_text())
                self.assertEqual(timing['basis'], basis)

    def test_behavior_shards_preserve_the_full_recipe_and_memory_cap(self):
        lane = hosted_plan.lanes()[BEHAVIOR]
        shards = [f"{k}/{lane['shards']}" for k in range(1, lane["shards"] + 1)]
        for profile in ["check", "nightly", "release"]:
            rows = [row for row in hosted_plan.matrix(profile)["include"] if row["lane"] == BEHAVIOR]
            self.assertEqual([row["shard"] for row in rows], shards)
        with tempfile.TemporaryDirectory() as directory, \
                patch.object(ci, "artifact_root", return_value=Path(directory)), \
                patch.object(ci.subprocess, "call", return_value=0) as run:
            for shard in shards:
                ci.run_lane(BEHAVIOR, shard)
                self.assertEqual(run.call_args.args[0], ["./task", "test:full"])
                environment = run.call_args.kwargs["env"]
                self.assertEqual(environment["PW_GO_SHARD"], shard)
                self.assertEqual(environment["PW_TEST_WORKERS"], str(lane["workers"]))
            with self.assertRaises(ValueError):
                ci.run_lane(BEHAVIOR)

    def test_captured_direct_execution_partitions_the_actual_go_packages(self):
        cache = self.enterContext(tempfile.TemporaryDirectory())
        records = "".join(json.dumps({"ImportPath": name}) for name in ["module/a", "module/b", "module/c", "module/d"])
        partitions = []
        for shard in ["1/2", "2/2"]:
            with patch.dict(execution.os.environ, {"PW_GO_SHARD": shard, "PW_SOURCE_SNAPSHOT_COMMIT": "a" * 40,
                                                     "GOCACHE": cache}), \
                    patch.object(execution.subprocess, "run", return_value=type("Result", (), {"stdout": records})()), \
                    patch.object(execution, "digest_command", return_value=["digest"]) as digest, \
                    patch.object(execution, "run_direct", return_value=0):
                self.assertEqual(execution.direct(["test:full"], [], ()), 0)
                partitions.append(set(digest.call_args.args[1]))
        self.assertFalse(partitions[0] & partitions[1])
        self.assertEqual(partitions[0] | partitions[1], {"module/a", "module/b", "module/c", "module/d"})

    def test_direct_sharded_execution_orders_unmeasured_first_and_keeps_unsharded_order(self):
        cache = self.enterContext(tempfile.TemporaryDirectory())
        timings = Path(cache) / "timings.json"
        weights = {"module/long": 180, "module/mid": 45, "module/zero": 0,
                   "module/bad_bool": True, "module/bad_neg": -2, "module/bad_str": "10", "unrelated/pkg": 999}
        timings.write_text(json.dumps(weights))
        names = ["module/long", "module/mid", "module/zero", "module/bad_bool",
                 "module/bad_neg", "module/bad_str", "module/new_a", "module/new_b"]
        records = "".join(json.dumps({"ImportPath": name}) for name in names)
        launched = []
        for shard in ["1/2", "2/2"]:
            with patch.dict(execution.os.environ, {"PW_GO_SHARD": shard, "PW_GO_TIMINGS": str(timings),
                                                     "PW_SOURCE_SNAPSHOT_COMMIT": "a" * 40, "GOCACHE": cache}), \
                    patch.object(execution.subprocess, "run", return_value=type("Result", (), {"stdout": records})()), \
                    patch.object(execution, "digest_command", return_value=["digest"]) as digest, \
                    patch.object(execution, "run_direct", return_value=0):
                self.assertEqual(execution.direct(["test:full"], [], ()), 0)
                order = digest.call_args.args[1]
                expected_share = shard_packages(names, shard, weights)
                self.assertEqual(order, package_order(expected_share, weights, sharded=True))
                launched.append(order)
        self.assertEqual(sorted(p for part in launched for p in part), sorted(names))
        self.assertFalse(set(launched[0]) & set(launched[1]))
        # Unsharded direct execution keeps stage package selection without consulting PW_GO_TIMINGS or package_order.
        unsharded_timings = Path(cache) / "unsharded-timings.json"
        unsharded_timings.write_text(json.dumps({"./z": 1000, "./a": 1}))
        with patch.dict(execution.os.environ, {"PW_GO_SHARD": "", "PW_GO_TIMINGS": str(unsharded_timings),
                                               "GOCACHE": cache}), \
                patch.object(execution, "digest_command", return_value=["digest"]) as digest, \
                patch.object(execution, "run_direct", return_value=0):
            self.assertEqual(execution.direct(["test:digest"], ["./z", "./a"], ()), 0)
            self.assertEqual(digest.call_args.args[1], ["./a", "./z"])

    def test_direct_empty_share_never_expands_into_default_go_selection(self):
        cache = self.enterContext(tempfile.TemporaryDirectory())
        with patch.dict(execution.os.environ, {"PW_GO_SHARD": "2/2", "GOCACHE": cache}), \
                patch.object(execution.subprocess, "run", return_value=type("Result", (), {"stdout": '{"ImportPath":"module/a"}'})()), \
                patch.object(execution, "run_direct") as run:
            self.assertEqual(execution.direct(["test:full"], [], ()), 0)
            run.assert_not_called()

    def test_direct_shard_refuses_incomplete_metadata_before_starting_tests(self):
        stage, = verification_plan.expand(["test:full"])
        for records in ["", '{"ImportPath":"module/a","DepsErrors":[{}]}']:
            with patch.dict(execution.os.environ, {"PW_GO_SHARD": "1/2"}), \
                    patch.object(execution.subprocess, "run", return_value=type("Result", (), {"stdout": records})()), \
                    self.assertRaises(ValueError):
                execution.direct_packages(stage)
        with patch.dict(execution.os.environ, {"PW_GO_SHARD": ""}):
            self.assertEqual(execution.direct_packages(stage), ["./..."])

    def test_lane_uses_task_admission_and_preserves_the_verdict(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            for code, status in [(0, "passed"), (1, "failed"), (2, "unverified"), (-15, "unverified")]:
                with patch.object(ci, "artifact_root", return_value=root), \
                        patch.object(ci.subprocess, "call", return_value=code) as run:
                    self.assertEqual(ci.run_lane(DEN), code)
                    run.assert_called_once()
                    self.assertEqual(run.call_args.args[0], ["./task", "den:typecheck", "den:lint", "den:knip:changes", "den:coverage:changes"])
                    self.assertEqual(run.call_args.kwargs["cwd"], ci.ROOT)
                record = json.loads((root / "ci/run.json").read_text())
                self.assertEqual(record["status"], status)
                self.assertGreaterEqual(record["finished_at"], record["started_at"])

    def test_lane_arguments_reach_its_single_target(self):
        data = copy.deepcopy(hosted_plan.catalog())
        data["ci"][CONFINE]["arguments"] = ["nix"]
        with tempfile.TemporaryDirectory() as directory, \
                patch.object(hosted_plan, "catalog", return_value=data), \
                patch.object(ci, "artifact_root", return_value=Path(directory)), \
                patch.object(ci.subprocess, "call", return_value=0) as run:
            ci.run_lane(CONFINE)
            self.assertEqual(run.call_args.args[0], ["./task", "test:confine:linux", "--", "nix"])
            ci.run_lane(NIX)
            self.assertEqual(run.call_args.args[0], ["./task", "nix:check"])

    def test_a_lane_with_arguments_runs_each_target_as_its_own_valid_selection(self):
        lane = next(name for name, spec in hosted_plan.lanes().items()
                    if "arguments" in spec and len(hosted_plan.invocation(spec["targets"])) > 1)
        spec = hosted_plan.lanes()[lane]
        with tempfile.TemporaryDirectory() as directory, \
                patch.object(ci, "artifact_root", return_value=Path(directory)), \
                patch.object(ci.subprocess, "call", return_value=0) as run:
            self.assertEqual(ci.run_lane(lane), 0)
        commands = [call.args[0] for call in run.call_args_list]
        self.assertEqual(commands, [["./task", target, "--", *spec["arguments"]]
                                    for target in hosted_plan.invocation(spec["targets"])])
        for command in commands:
            split = command.index("--")
            verification_plan.validate_selection(command[1:split], command[split + 1:])

    def test_the_changed_package_lane_runs_only_the_edited_packages(self):
        lane = live(phase="changed-packages")
        scope = {"base": "b" * 40, "head": "h" * 40, "full": False, "reasons": [],
                 "paths": ["lycaon/internal/confine/seatbelt_darwin.go", "lycaon/internal/db/store.go"]}
        target = hosted_plan.lanes()[lane]["targets"]
        with tempfile.TemporaryDirectory() as directory, \
                patch.dict(ci.os.environ, {"PW_CI_AFFECTED": "1"}), \
                patch("ci_policy.impact.change", return_value=scope), \
                patch.object(ci, "artifact_root", return_value=Path(directory)), \
                patch.object(ci.subprocess, "call", return_value=0) as run:
            self.assertEqual(ci.run_lane(lane), 0)
            self.assertEqual([call.args[0] for call in run.call_args_list],
                             [["./task", *target, "--", "./internal/confine"]])
        # A change with no Go source left to run leaves the lane unverified, never an empty pass.
        with tempfile.TemporaryDirectory() as directory, \
                patch.dict(ci.os.environ, {"PW_CI_AFFECTED": "1"}), \
                patch("ci_policy.impact.change", return_value={**scope, "paths": ["lycaon/internal/db/store.go"]}), \
                patch.object(ci, "artifact_root", return_value=Path(directory)), \
                patch.object(ci.subprocess, "call", return_value=0) as run:
            self.assertEqual(ci.run_lane(lane), 2)
            run.assert_not_called()

    def test_a_planned_share_replaces_local_selection_and_is_not_resharded(self):
        lane = live(phase="changed-packages")
        target = hosted_plan.lanes()[lane]["targets"]
        share = '["./internal/confine", "./internal/egressclass"]'
        with tempfile.TemporaryDirectory() as directory, \
                patch.dict(ci.os.environ, {"PW_CI_SHARD_PACKAGES": share}), \
                patch.object(ci, "artifact_root", return_value=Path(directory)), \
                patch.object(ci.subprocess, "call", return_value=0) as run:
            self.assertEqual(ci.run_lane(lane, "2/5"), 0)
            self.assertEqual(run.call_args.args[0], ["./task", *target, "--", "./internal/confine", "./internal/egressclass"])
            self.assertNotIn("PW_GO_SHARD", run.call_args.kwargs["env"])
        with self.assertRaises(ValueError):
            ci.run_lane(lane, "two")

    def test_lane_worker_cap_reaches_admission(self):
        with tempfile.TemporaryDirectory() as directory, \
                patch.object(ci, "artifact_root", return_value=Path(directory)), \
                patch.object(ci.subprocess, "call", return_value=0) as run:
            ci.run_lane(BEHAVIOR, BEHAVIOR_FIRST)
            self.assertEqual(run.call_args.kwargs["env"]["PW_TEST_WORKERS"], str(hosted_plan.lanes()[BEHAVIOR]["workers"]))
            ci.run_lane(DEN)
            self.assertEqual(run.call_args.kwargs["env"].get("PW_TEST_WORKERS"), ci.os.environ.get("PW_TEST_WORKERS"))

    @unittest.skipUnless(Path("/proc/meminfo").exists(), "reads Linux /proc")
    def test_resource_line_reports_memory_disk_and_largest_processes(self):
        line = ci.resource_line()
        self.assertRegex(line, r"available \d+ MiB, swap free \d+ MiB; disk free / \d+ GiB")
        self.assertRegex(line, r"largest .+\[\d+\] \d+ MiB")

    def test_resource_line_preserves_process_names_with_spaces(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            proc = root / "proc"
            process = proc / "123"
            process.mkdir(parents=True)
            (proc / "meminfo").write_text("MemAvailable: 2048 kB\nSwapFree: 1024 kB\n")
            (process / "status").write_text("Name:\tIsolated Web Co\nVmRSS:\t3072 kB\n")
            with patch.object(ci, "Path", side_effect=lambda path: root / path.lstrip("/")):
                line = ci.resource_line()
            self.assertIn("available 2 MiB, swap free 1 MiB", line)
            self.assertIn("largest Isolated Web Co[123] 3 MiB", line)

    def test_sharded_lane_expands_into_jobs_that_each_select_their_slice(self):
        count = hosted_plan.lanes()[RACE]["shards"]
        rows = [row for row in hosted_plan.matrix("nightly", "race")["include"] if row["lane"] == RACE]
        self.assertEqual([row["shard"] for row in rows], [f"{k}/{count}" for k in range(1, count + 1)])
        with tempfile.TemporaryDirectory() as directory, \
                patch.object(ci, "artifact_root", return_value=Path(directory)), \
                patch.object(ci.subprocess, "call", return_value=0) as run:
            ci.run_lane(RACE, f"2/{count}")
            self.assertEqual(run.call_args.kwargs["env"]["PW_GO_SHARD"], f"2/{count}")
            for lane, shard in [(RACE, ""), (RACE, f"{count + 1}/{count}"), (DEN, "1/2")]:
                with self.subTest(lane=lane, shard=shard), self.assertRaises(ValueError):
                    ci.run_lane(lane, shard)

    def test_shards_partition_the_package_selection(self):
        packages = [f"p{n:02d}" for n in range(10)]
        slices = [shard_packages(packages, f"{k}/3") for k in range(1, 4)]
        self.assertEqual(sorted(p for part in slices for p in part), packages)
        self.assertEqual(slices[0], ["p00", "p03", "p06", "p09"])
        self.assertEqual(shard_packages(packages, ""), packages)
        for shard in ["0/3", "4/3", "x/3", "3", "2/1"]:
            with self.subTest(shard=shard), self.assertRaises(ValueError):
                shard_packages(packages, shard)
        # Sparse selections retain disjoint shares; a validated empty share starts no digest.
        self.assertEqual([shard_packages(["a", "b"], f"{k}/3") for k in range(1, 4)], [["a"], ["b"], []])

    def test_placement_and_launch_order_properties_across_weight_regimes(self):
        rng = random.Random(17)
        invalid_values = [True, False, None, "12", -1, -0.01, float("nan"), float("inf"), float("-inf"), [1], {}]
        cases = [
            ("empty", [f"p{i:02d}" for i in range(9)], 4, {}),
            ("sparse", [f"p{i:02d}" for i in range(12)], 4, {"p00": 80, "p05": 20, "unrelated": 5000}),
            ("mixed", [f"p{i:02d}" for i in range(14)], 3,
             {"p00": 100, "p01": 60, "p02": 40, "p03": 0, "p04": 0.0, "p05": 15.5, "other": 900}),
            ("equal", [f"p{i:02d}" for i in range(11)], 4, {f"p{i:02d}": 30 for i in range(6)}),
            ("invalid", [f"p{i:02d}" for i in range(len(invalid_values) + 3)], 3,
             {**{f"p{i:02d}": val for i, val in enumerate(invalid_values)},
              f"p{len(invalid_values):02d}": 50, f"p{len(invalid_values) + 1:02d}": 0, "unrelated": 999}),
            ("dense", [f"p{i:02d}" for i in range(15)], 4,
             {f"p{i:02d}": round(rng.uniform(0, 200), 2) for i in range(15)}),
            ("more_shares_than_packages", ["a", "b", "c"], 6, {"a": 120, "c": 0}),
            ("long_measured_outlier", [f"m{i:02d}" for i in range(8)] + [f"u{i:02d}" for i in range(9)], 4,
             {"m00": 1000, **{f"m{i:02d}": 10 * i for i in range(1, 8)}}),
        ]
        for label, packages, shard_count, durations in cases:
            with self.subTest(case=label):
                known = measured_packages(packages, durations)
                for p, value in known.items():
                    self.assertIn(p, packages)
                    self.assertIn(type(value), (int, float))
                    self.assertTrue(math.isfinite(value) and value >= 0)
                slices = [shard_packages(packages, f"{k}/{shard_count}", durations) for k in range(1, shard_count + 1)]
                # Disjoint complete union and canonical sorted membership.
                flat = [p for part in slices for p in part]
                self.assertEqual(len(flat), len(set(flat)))
                self.assertEqual(sorted(flat), sorted(packages))
                for part in slices:
                    self.assertEqual(part, sorted(part))
                # Spread bound: counts of unmeasured packages differ by at most 1.
                unknown_counts = [sum(1 for p in part if p not in known) for part in slices]
                self.assertLessEqual(max(unknown_counts) - min(unknown_counts), 1)
                # Empty shares remain legitimate when packages < shards.
                if len(packages) < shard_count:
                    self.assertEqual(sum(1 for part in slices if not part), shard_count - len(packages))
                # Removing invalid and unrelated entries yields identical membership and launch order.
                self.assertEqual(slices, [shard_packages(packages, f"{k}/{shard_count}", known)
                                          for k in range(1, shard_count + 1)])
                # Stable membership across independent shuffles (separate shard processes).
                shuffled = list(packages)
                rng.shuffle(shuffled)
                shuffled_durations = dict(reversed(list(durations.items())))
                self.assertEqual(slices, [shard_packages(shuffled, f"{k}/{shard_count}", shuffled_durations)
                                          for k in range(1, shard_count + 1)])
                # Launch order: sharded puts unmeasured first by name, then measured longest-first with name ties;
                # unsharded preserves mean ordering with measured work ahead on ties using the same validity rule.
                for part in slices:
                    ordered = package_order(part, durations, sharded=True)
                    self.assertEqual(ordered, package_order(part, known, sharded=True))
                    self.assertEqual(sorted(ordered), part)
                    unknown_part = [p for p in ordered if p not in known]
                    measured_part = [p for p in ordered if p in known]
                    self.assertEqual(ordered, unknown_part + measured_part)
                    self.assertEqual(unknown_part, sorted(unknown_part))
                    self.assertEqual(measured_part, sorted(measured_part, key=lambda p: (-known[p], p)))
                    unsharded = package_order(part, durations, sharded=False)
                    self.assertEqual(unsharded, package_order(part, known, sharded=False))
                    part_known = {p: known[p] for p in part if p in known}
                    mean = statistics.mean(part_known.values()) if part_known else 0
                    self.assertEqual(unsharded, sorted(part, key=lambda p: (-part_known.get(p, mean), p not in part_known, p)))
                # All-known ordering is unchanged (descending duration then name) for both sharded and unsharded.
                if len(known) == len(packages):
                    expected_all_known = sorted(packages, key=lambda p: (-known[p], p))
                    self.assertEqual(package_order(packages, durations, sharded=True), expected_all_known)
                    self.assertEqual(package_order(packages, durations, sharded=False), expected_all_known)

    def test_long_outlier_and_direct_assignment_tie_breaks(self):
        # Measured pass places 600 on shard 0, 200 on shard 1, 100 on shard 1, 0 on shard 1 (fewest load ties).
        # Unmeasured pass deals lexical names by (unmeasured_count, measured_load, total_count, index).
        durations = {"m_big": 600, "m_mid": 200, "m_small": 100, "m_zero": 0}
        packages = [*durations, "u0", "u1", "u2"]
        slices = [shard_packages(packages, f"{k}/2", durations) for k in range(1, 3)]
        # Measured: shard 0 = [m_big] (600), shard 1 = [m_mid, m_small, m_zero] (300).
        # Unmeasured: u0 -> shard 1 (0 unk, 300 load); u1 -> shard 0 (0 unk, 600 load); u2 -> shard 1 (1 unk, 300 load).
        self.assertEqual(slices, [["m_big", "u1"], ["m_mid", "m_small", "m_zero", "u0", "u2"]])
        # Sharded launch puts unknowns first; unsharded control preserves mean ordering (mean=100 on shard 1).
        self.assertEqual(package_order(slices[0], durations, sharded=True), ["u1", "m_big"])
        self.assertEqual(package_order(slices[1], durations, sharded=True), ["u0", "u2", "m_mid", "m_small", "m_zero"])
        self.assertEqual(package_order(slices[1], durations, sharded=False), ["m_mid", "m_small", "u0", "u2", "m_zero"])

    def test_race_selection_sizing_policy_retains_its_separate_contract(self):
        lane = {"shard_seconds": 1000, "package_seconds": 100}
        module = verification_plan.module_path()
        timings = {"race_packages": {f"{module}/internal/slow": 900, f"{module}/internal/a": 300,
                                     f"{module}/internal/b": 300, f"{module}/internal/c": 300}}
        packages = ["./internal/new", "./internal/a", "./internal/b", "./internal/c", "./internal/slow"]
        shards = hosted_schedule.selection_shards(lane, packages, timings, 12)
        self.assertEqual(len(shards), 3)
        self.assertEqual(sorted(p for share in shards for p in share), sorted(packages))
        self.assertIn(["./internal/slow"], shards)

    def test_unmeasured_shards_deal_the_sorted_selection_in_turn(self):
        packages = [f"p{n:02d}" for n in range(7)]
        for durations in (None, {}, {"other": 5}):
            with self.subTest(durations=durations):
                self.assertEqual([shard_packages(packages, f"{k}/3", durations) for k in range(1, 4)],
                                 [packages[k::3] for k in range(3)])

    def test_shards_receive_the_plans_measurements_and_tasks_do_not(self):
        measured = '{"github.com/lycaon/lycaon/test/security": 640}'
        with tempfile.TemporaryDirectory() as directory, \
                patch.object(ci, "artifact_root", return_value=Path(directory)), \
                patch.dict(ci.os.environ, {"PW_CI_PACKAGE_TIMINGS": measured}), \
                patch.object(ci.subprocess, "call", return_value=0) as run:
            ci.run_lane(BEHAVIOR, BEHAVIOR_FIRST)
            environment = run.call_args.kwargs["env"]
            self.assertNotIn("PW_CI_PACKAGE_TIMINGS", environment)
            self.assertEqual(Path(environment["PW_GO_TIMINGS"]).read_text(), measured)
            ci.run_lane(DEN)
            environment = run.call_args.kwargs["env"]
            self.assertNotIn("PW_CI_PACKAGE_TIMINGS", environment)
            self.assertNotIn("PW_GO_TIMINGS", environment)

    def test_affected_behavior_shards_deal_the_closure_in_admission(self):
        scope = {"base": "b" * 40, "head": "a" * 40, "paths": ["lycaon/internal/a/a.go"], "full": False, "reasons": []}
        with tempfile.TemporaryDirectory() as directory, \
                patch.dict(ci.os.environ, {"PW_CI_AFFECTED": "1"}), \
                patch("ci_policy.impact.change", return_value=scope), \
                patch("ci_policy.impact.go_scope", return_value=["./internal/a", "./test/contract"]), \
                patch.object(ci, "artifact_root", return_value=Path(directory)), \
                patch.object(ci.subprocess, "call", return_value=0) as run:
            ci.run_lane(BEHAVIOR, BEHAVIOR_FIRST)
        self.assertEqual(run.call_args.args[0], ["./task", "test:full", "--", "./internal/a", "./test/contract"])
        self.assertEqual(run.call_args.kwargs["env"]["PW_GO_SHARD"], BEHAVIOR_FIRST)

    def test_lane_budget_bounds_the_go_watchdog_unless_the_caller_sets_one(self):
        minutes = hosted_plan.lanes()[BEHAVIOR]["minutes"]
        with tempfile.TemporaryDirectory() as directory:
            for inherited, expected in [({}, str(minutes * 60)), ({"PW_GO_TEST_TIMEOUT_SECONDS": "60"}, "60")]:
                with patch.object(ci, "artifact_root", return_value=Path(directory)), \
                        patch.dict(ci.os.environ, inherited), \
                        patch.object(ci.subprocess, "call", return_value=0) as run:
                    if not inherited:
                        ci.os.environ.pop("PW_GO_TEST_TIMEOUT_SECONDS", None)
                    ci.run_lane(BEHAVIOR, BEHAVIOR_FIRST, clock=lambda: 0)
                    self.assertEqual(run.call_args.kwargs["env"]["PW_GO_TEST_TIMEOUT_SECONDS"], expected)

    def test_each_phase_watchdog_gets_what_is_left_of_the_lane_budget(self):
        seconds = hosted_plan.lanes()[ADMISSION_TESTS]["minutes"] * 60
        # The lane starts at 0; its phases start 100 seconds in and 40 seconds past the budget.
        readings = iter([0, 100, seconds + 40])
        phases = [["./task", "test:contract"], ["./task", "test:short"]]
        with tempfile.TemporaryDirectory() as directory, \
                patch.object(ci, "artifact_root", return_value=Path(directory)), \
                patch.object(ci.ready_scope, "test_phases", return_value=(phases, [])), \
                patch.object(ci.subprocess, "call", return_value=0) as run:
            ci.os.environ.pop("PW_GO_TEST_TIMEOUT_SECONDS", None)
            ci.run_lane(ADMISSION_TESTS, "1/4", clock=lambda: next(readings))
        budgets = [call.kwargs["env"]["PW_GO_TEST_TIMEOUT_SECONDS"] for call in run.call_args_list]
        self.assertEqual(budgets, [str(seconds - 100), "1"])
        self.assertEqual([call.kwargs["env"]["PW_TEST_WATCHDOG_DEADLINE"] for call in run.call_args_list],
                         [str(seconds), str(seconds)])

    def test_phases_of_one_lane_share_their_load_and_run_every_package_once(self):
        contracts = {f"module/test/contract/{name}": seconds
                     for name, seconds in [("render", 2000), ("a", 300), ("b", 300), ("c", 200)]}
        edited = {f"module/internal/{name}": seconds
                  for name, seconds in [("host", 1000), ("worker", 600), ("session", 500), ("git", 400), ("db", 300)]}
        # The second phase finds nothing to run; the third holds a package nightly has not measured.
        selections = {"test:contract": [*contracts], "test:short": [], "test:integration": [*edited, "module/internal/new"]}
        weights = {**contracts, **edited}
        count = hosted_plan.lanes()[ADMISSION_TESTS]["shards"]
        ran = {target: [] for target in selections}
        loads = []

        def phase(command, cwd, env):
            target = command[1]
            if selections[target]:
                records = "".join(json.dumps({"ImportPath": name}) for name in selections[target])
                listing = type("Result", (), {"stdout": records})()
                stage, = verification_plan.expand([target])
                with patch.dict(execution.os.environ, env), \
                        patch.object(execution.subprocess, "run", return_value=listing):
                    share = execution.direct_packages(stage)
                    # A phase that selects again, as a second batch would, gets the same share.
                    self.assertEqual(execution.direct_packages(stage), share)
                ran[target] += share
                loads[-1] += sum(weights.get(package, 0) for package in share)
            return 0

        for index in range(1, count + 1):
            loads.append(0)
            with tempfile.TemporaryDirectory() as directory, \
                    patch.object(ci, "artifact_root", return_value=Path(directory)), \
                    patch.object(ci.ready_scope, "test_phases",
                                 return_value=([["./task", target] for target in selections], [])), \
                    patch.dict(ci.os.environ, {"PW_CI_PACKAGE_TIMINGS": json.dumps(weights)}), \
                    patch.object(ci.subprocess, "call", side_effect=phase):
                self.assertEqual(ci.run_lane(ADMISSION_TESTS, f"{index}/{count}"), 0)
        for target, packages in selections.items():
            self.assertEqual(sorted(ran[target]), sorted(packages))
        # The shard that ran the longest contract package takes no measured package of the later phase.
        self.assertEqual(max(loads), contracts["module/test/contract/render"])

    def test_interrupted_invocation_leaves_an_unfinished_record(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            with patch.object(ci, "artifact_root", return_value=root), \
                    patch.object(ci.subprocess, "call", side_effect=KeyboardInterrupt), \
                    self.assertRaises(KeyboardInterrupt):
                ci.run_lane(STRESS)
            record = json.loads((root / "ci/run.json").read_text())
            self.assertEqual(record["status"], "running")
            self.assertNotIn("exit_code", record)

    def test_release_withdraws_every_leftover_request_through_task_cancel(self):
        status = {"runs": [
            {"kind": "request", "name": "e2e:den", "ticket": "1-a", "state": "sharing"},
            {"kind": "batch", "name": "verification batch", "ticket": "1-a-batch", "members": ["1-a"]},
            {"kind": "request", "name": "e2e:cleanup", "ticket": "2-b", "state": "queued"},
        ]}
        calls = []

        def task_json(arguments):
            calls.append(arguments)
            if arguments == ["test:status"]:
                return 0, status
            return (0, {"released": True}) if arguments[2] == "1-a" else (2, {"released": False})

        with patch.object(ci, "task_json", task_json), patch.dict(ci.os.environ, {"GITHUB_ACTIONS": "true"}), \
                patch("builtins.print"):
            self.assertEqual(ci.release_leftover_requests("Playwright web E2E"), ["2-b"])
        # Batches release once their members are withdrawn; only requests are cancelled.
        self.assertEqual(calls[1:], [
            ["test:cancel", "--", "1-a", "--force", "--reason", "e2e:den outlived the Playwright web E2E step"],
            ["test:cancel", "--", "2-b", "--force", "--reason", "e2e:cleanup outlived the Playwright web E2E step"],
        ])

    def test_release_refuses_outside_a_hosted_runner(self):
        with patch.dict(ci.os.environ, {"GITHUB_ACTIONS": ""}), patch.object(ci, "task_json") as task, \
                self.assertRaises(ValueError):
            ci.release_leftover_requests("cleanup")
        task.assert_not_called()

    def test_task_json_reads_past_the_command_echo(self):
        result = ci.subprocess.CompletedProcess([], 2, stdout='task: [test:cancel] python3 x\n{"released": false}\n')
        with patch.object(ci.subprocess, "run", return_value=result) as run:
            self.assertEqual(ci.task_json(["test:cancel"]), (2, {"released": False}))
        self.assertEqual(run.call_args.args[0], ["./task", "test:cancel"])
        refused = ci.subprocess.CompletedProcess([], 1, stdout="")
        with patch.object(ci.subprocess, "run", return_value=refused):
            self.assertEqual(ci.task_json(["test:cancel"]), (1, None))

    def test_full_build_lane_receives_structured_change_base(self):
        scope = dict(base='b' * 40, head='a' * 40, paths=['lycaon/internal/a/a.go'], full=True, reasons=[])
        with tempfile.TemporaryDirectory() as directory, \
                patch.dict('os.environ', PW_CI_AFFECTED='0'), \
                patch('ci_policy.impact.change', return_value=scope), \
                patch.object(ci, 'artifact_root', return_value=Path(directory)), \
                patch.object(ci.subprocess, 'call', return_value=0) as command:
            ci.run_lane(BUILD)
        self.assertEqual(command.call_args.kwargs['env']['PW_CHANGE_BASE'], 'b' * 40)

    def test_fast_lanes_run_every_phase_and_keep_the_worst_verdict(self):
        scope = dict(base='b' * 40, head='a' * 40, paths=[], full=False)
        phases = [['./task', 'one'], ['./task', 'two'], ['./task', 'three']]
        for name, target in ((ADMISSION, 'check_phases'), (ADMISSION_TESTS, 'test_phases')):
            value = phases if target == 'check_phases' else (phases, None)
            for verdicts, expected in (([1, 2, 0], 1), ([2, 1, 0], 1), ([0, 2, 0], 2), ([0, 0, 0], 0)):
                with self.subTest(name=name, verdicts=verdicts), tempfile.TemporaryDirectory() as directory, \
                        patch('ci_policy.impact.change', return_value=scope), \
                        patch(f'ci_policy.ready_scope.{target}', return_value=value), \
                        patch.object(ci, 'artifact_root', return_value=Path(directory)), \
                        patch.object(ci.subprocess, 'call', side_effect=verdicts) as run:
                    self.assertEqual(ci.run_lane(name, '1/4' if name == ADMISSION_TESTS else ''), expected)
                    self.assertEqual(run.call_count, 3)
                    self.assertEqual(run.call_args.kwargs['env']['PW_TEST_KEEP_GOING'], '1')
                    record = json.loads((Path(directory) / 'ci/run.json').read_text())
                    self.assertEqual([phase['exit_code'] for phase in record['phases']], verdicts)
                    self.assertEqual(record['status'], {0: 'passed', 1: 'failed', 2: 'unverified'}[expected])

    def test_the_den_lane_reports_every_failing_stage(self):
        scope = dict(base='b' * 40, head='a' * 40, paths=['lycaon-den/src/app.ts'], full=False)
        with tempfile.TemporaryDirectory() as directory, \
                patch.dict('os.environ', PW_CI_AFFECTED='1'), \
                patch('ci_policy.impact.change', return_value=scope), \
                patch.object(ci, 'artifact_root', return_value=Path(directory)), \
                patch.object(ci.subprocess, 'call', return_value=1) as run:
            self.assertEqual(ci.run_lane(DEN), 1)
        self.assertEqual(run.call_args.args[0][1:], ['den:typecheck', 'den:lint', 'den:knip:changes', 'den:coverage:changes'])
        self.assertEqual(run.call_args.kwargs['env']['PW_TEST_KEEP_GOING'], '1')

    def test_outside_a_change_base_lanes_run_the_suites_their_gates_measure(self):
        with tempfile.TemporaryDirectory() as directory, \
                patch.object(ci, 'artifact_root', return_value=Path(directory)), \
                patch.object(ci.subprocess, 'call', return_value=0) as run:
            ci.run_lane(DEN, profile='integration')
            self.assertEqual(run.call_args.args[0], ['./task', 'den:typecheck', 'den:lint', 'den:test'])
            ci.run_lane(SCRIPTS, profile='nightly')
            self.assertEqual(run.call_args.args[0], ['./task', 'test:runner', '--', '--every-suite'])
            ci.run_lane(SCRIPTS)
            self.assertEqual(run.call_args.args[0], ['./task', 'scripts:coverage:changes'])

    def test_fast_lane_stops_when_a_phase_is_interrupted(self):
        scope = dict(base='b' * 40, head='a' * 40, paths=[], full=False)
        with tempfile.TemporaryDirectory() as directory, \
                patch('ci_policy.impact.change', return_value=scope), \
                patch('ci_policy.ready_scope.check_phases', return_value=[['./task', 'one'], ['./task', 'two'], ['./task', 'three']]), \
                patch.object(ci, 'artifact_root', return_value=Path(directory)), \
                patch.object(ci.subprocess, 'call', side_effect=[0, -15, 0]) as run:
            self.assertEqual(ci.run_lane(ADMISSION), -15)
        self.assertEqual(run.call_count, 2)

    def test_interrupted_lane_keeps_an_unfinished_record(self):
        scope = dict(base="b" * 40, head="a" * 40, paths=[], full=False)
        with tempfile.TemporaryDirectory() as directory, \
                patch("ci_policy.impact.change", return_value=scope), \
                patch.object(ci, "artifact_root", return_value=Path(directory)), \
                patch.object(ci.subprocess, "call", side_effect=KeyboardInterrupt) as run:
            with self.assertRaises(KeyboardInterrupt):
                ci.run_lane(ADMISSION)
            self.assertEqual(run.call_count, 1)
            record = json.loads((Path(directory) / "ci/run.json").read_text())
            self.assertEqual(record["status"], "running")
            self.assertNotIn("exit_code", record)

    def test_every_lane_reports_every_failure(self):
        scope = dict(base='b' * 40, head='a' * 40, paths=[], full=False)
        with tempfile.TemporaryDirectory() as directory, \
                patch('ci_policy.impact.change', return_value=scope), \
                patch.object(ci, 'artifact_root', return_value=Path(directory)), \
                patch.object(ci.subprocess, 'call', return_value=1) as run:
            self.assertEqual(ci.run_lane(BUILD), 1)
        self.assertEqual(run.call_count, 1)
        self.assertEqual(run.call_args.kwargs['env']['PW_TEST_KEEP_GOING'], '1')
