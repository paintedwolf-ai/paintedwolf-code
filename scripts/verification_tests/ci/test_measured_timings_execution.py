import copy
import importlib.util
import io
import itertools
import json
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch
import zipfile

from ci_policy import hosted_plan, hosted_schedule, timings, verification_report
import verification_execute
import verification_plan as planning
from verification_tests.ci.fixture_plan import live

BEHAVIOR = live(phase="affected-packages")
BENCHMARKS = live(runs="perf:bench", profiles=["nightly"])
BUILD = live(runs="check:drift")
DEN = live(runs="den:typecheck")
LINT = live(runs="test:fail-messages:check")
NATIVE = live(runs="den:test:rust", profiles=("check", "release", "integration", "nightly"))
RACE = live(runs="test:race", profiles=["nightly"])
RUNNER = live(area="scripts")
WEBKIT_GTK = live(runs="den:webkit:atspi")


def events(root, batch, rows):
    path = root / "verification" / batch / "stage-001-events.jsonl"
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text("".join(json.dumps(row) + "\n" for row in rows))


def starts(root, batch, rows):
    path = root / "verification" / batch / "stage-001-events.starts"
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text("".join(json.dumps(row) + "\n" for row in rows))


def load_go_test_exec():
    script = Path(__file__).resolve().parents[2] / "go-test-exec.py"
    spec = importlib.util.spec_from_file_location("go_test_exec_under_test", script)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


class MeasuredTimingsTests(unittest.TestCase):
    def test_sharded_lane_records_its_measured_packages(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "ci").mkdir()
            events(root, "a", [{"package": "p/one", "elapsed": 4.0},
                               {"package": "p/three", "exit_code": 1}])
            events(root, "b", [{"package": "p/one", "elapsed": 1.25}])
            run = {"lane": BEHAVIOR, "shard": "1/2", "status": "passed", "exit_code": 0,
                   "job_started_at": 80.0, "started_at": 100.0, "finished_at": 160.0}
            timings.record(root, run)
            measured = json.loads((root / "ci/timings.json").read_text())
            self.assertEqual(measured, {"basis": "setup-and-execution", "lane": BEHAVIOR, "shard": "1/2", "status": "passed",
                                        "finished": True, "seconds": 80.0, "packages": {"p/one": 5.25}, "tests": []})
            timings.record(root, {**run, "lane": LINT, "shard": ""})
            self.assertEqual(json.loads((root / "ci/timings.json").read_text())["packages"], {})

    def test_lane_costs_separate_repeated_binaries_and_count_shared_stages_once(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "ci").mkdir()
            costs = [{"user_seconds": 8.2, "system_seconds": 1.1}, {"user_seconds": .5, "system_seconds": 0}]
            mounts = {"tmpdir": "ext4", "shm": "tmpfs"}
            events(root, "a", [{"package": "p", "elapsed": 4, "cpu": c, "filesystems": mounts} for c in costs])
            batch = root / "verification/a"
            with (batch / "stage-001-events.jsonl").open("a") as stream:
                stream.write('null\n{"package":')
            stages = [{"names": ["a", "b"], "workers": 4, "started_at": 100, "finished_at": 112},
                      {"names": ["cancelled"], "queued_at": 100, "finished_at": 102}]
            (batch / "stages.json").write_text(json.dumps(stages))
            run = {"lane": BEHAVIOR, "shard": "1/2", "status": "failed", "exit_code": 1,
                   "started_at": 99, "finished_at": 115}
            events(root, "b", [{"package": "p", "elapsed": 4, "cpu": costs[1], "filesystems": mounts}])
            (root / "verification/b/stage-001.json").write_text(json.dumps({"test_seconds": {"p": 6}}))
            costs.append(costs[1])
            # In 4 s each: 9.3 processor seconds, a stage without a report, and 6 s of tests beside each other.
            for lane, shard, weights in ((BEHAVIOR, "1/2", {"p": 19.3}), (RACE, "1/3", {"p": 19.3}), (BEHAVIOR, "", {})):
                timings.record(root, {**run, "lane": lane, "shard": shard})
                measured = json.loads((root / "ci/timings.json").read_text())
                self.assertEqual(measured["packages"], weights)
                self.assertEqual(measured["package_cpu"], [{"package": "p", "seconds": 4, "filesystems": mounts, **c} for c in costs])
                self.assertEqual(measured["stages"], [{"names": ["a", "b"], "workers": 4, "seconds": 12}])

    def test_frontend_file_times_exclude_unfinished_files_and_unrelated_runs(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            for path in ("ci", "last-run", "verification/a"):
                (root / path).mkdir(parents=True)
            report = root / "last-run/den-test.json"
            file = {"name": "/tmp/snapshot/lycaon-den/src/example.test.ts", "startTime": 1000, "endTime": 1250}
            report.write_text(json.dumps({"testResults": [file, {}, {**file, "endTime": None},
                                                          {**file, "name": "/tmp/outside.ts"}]}))
            run = {"lane": DEN, "shard": "", "status": "passed", "exit_code": 0, "started_at": 1, "finished_at": 2}
            timings.record(root, run)
            output = root / "ci/timings.json"
            self.assertNotIn("vitest", json.loads(output.read_text()))
            stage = {"names": ["den:test"], "workers": 4, "started_at": 1, "finished_at": 2}
            (root / "verification/a/stages.json").write_text(json.dumps([stage]))
            timings.record(root, run)
            self.assertEqual(json.loads(output.read_text())["vitest"], {"lycaon-den/src/example.test.ts": .25})
            report.write_text("{")
            timings.record(root, run)
            self.assertEqual(json.loads(output.read_text())["vitest"], {})

    def test_execution_only_history_cannot_mix_with_setup_inclusive_estimates(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / 'ci').mkdir()
            run = {'lane': NATIVE, 'shard': '', 'status': 'passed', 'exit_code': 0, 'started_at': 100, 'finished_at': 150}
            timings.record(root, run)
            self.assertEqual(timings.merge([root / 'ci/timings.json']), {'lanes': {}, 'packages': {}, 'race_packages': {}, 'tests': []})
            timings.record(root, {**run, 'job_started_at': 200})
            self.assertEqual(timings.merge([root / 'ci/timings.json'])['lanes'], {})
            timings.record(root, {**run, 'job_started_at': 50})
            self.assertEqual(timings.merge([root / 'ci/timings.json'])['lanes'], {NATIVE: 100})

    def test_merge_keeps_finished_lane_rows_and_every_measured_package(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            rows = [{"lane": BEHAVIOR, "shard": "1/2", "status": "passed", "finished": True, "seconds": 900, "packages": {"a": 1}},
                    {"lane": BEHAVIOR, "shard": "2/2", "status": "failed", "finished": True, "seconds": 300, "packages": {"b": 2}},
                    {"lane": BENCHMARKS, "shard": "", "status": "unverified", "finished": True, "seconds": 1500, "packages": {}},
                    {"lane": RACE, "shard": "1/3", "status": "unverified", "finished": False, "seconds": 1800, "packages": {"a": 25}},
                    {"lane": LINT, "shard": "", "status": "passed", "seconds": 600, "packages": {}}]
            paths = []
            for index, row in enumerate(rows):
                path = root / f"{index}.json"
                path.write_text(json.dumps({"basis": "setup-and-execution", **row}))
                paths.append(path)
            self.assertEqual(timings.merge(paths), {"lanes": {f"{BEHAVIOR} 1/2": 900, f"{BEHAVIOR} 2/2": 300, BENCHMARKS: 1500},
                                                    "packages": {"a": 1, "b": 2}, "race_packages": {"a": 25}, "tests": []})

    def test_a_nightly_lane_is_cut_by_what_it_measured_itself(self):
        measuring = {row["lane"]: row["package_timings"] for row in hosted_plan.matrix("nightly")["include"]
                     if "shards" in hosted_plan.lanes()[row["lane"]]}
        self.assertGreater(len(measuring), 1)
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            for lane in measuring:
                events = root / lane / "verification/a/stage-001-events.jsonl"
                events.parent.mkdir(parents=True)
                (root / lane / "ci").mkdir()
                events.write_text(json.dumps({"package": lane, "elapsed": 5}) + "\n")
                timings.record(root / lane, {"lane": lane, "shard": "1/6", "status": "passed", "exit_code": 0,
                                             "started_at": 1, "finished_at": 9})
            merged = timings.merge(sorted(root.glob("*/ci/timings.json")))
        for lane, measure in measuring.items():
            self.assertIn(lane, merged[measure])
        self.assertEqual(sum(len(merged[measure]) for measure in set(measuring.values())), len(measuring))

    def test_a_lane_ended_by_a_signal_is_not_a_finished_measurement(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "ci").mkdir()
            run = {"lane": RACE, "shard": "1/3", "job_started_at": 0.0, "started_at": 10.0, "finished_at": 70.0}
            for exit_code, finished in ((0, True), (1, True), (201, True), (-15, False), (None, False)):
                with self.subTest(exit_code=exit_code):
                    timings.record(root, {**run, "status": "failed", "exit_code": exit_code})
                    self.assertIs(json.loads((root / "ci/timings.json").read_text())["finished"], finished)

    def test_invalid_durations_cannot_poison_history(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "timings.json"
            for seconds in [True, 0, -1, float("nan"), float("inf"), "60", None]:
                with self.subTest(seconds=seconds):
                    path.write_text(json.dumps({"basis": "setup-and-execution", "lane": BEHAVIOR, "shard": "1/2", "status": "passed",
                                                "finished": True, "seconds": seconds,
                                                "packages": {"valid": 2, "zero": 0, "negative": -1,
                                                             "infinite": float("inf"), "boolean": True},
                                                "tests": [{"package": "p", "test": "TestSlow", "seconds": seconds}]}))
                    self.assertEqual(timings.merge([path]),
                                     {"lanes": {}, "packages": {"valid": 2, "zero": 0}, "race_packages": {}, "tests": []})

    def test_lane_records_its_slowest_top_level_tests(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "ci").mkdir()
            stream = root / "verification" / "a" / "stage-001-go.json"
            stream.parent.mkdir(parents=True)
            finished = [{"Action": "pass", "Package": "p/one", "Test": f"Test{index:03}", "Elapsed": index}
                        for index in range(1, timings.SLOWEST_TESTS + 3)]
            ignored = [{"Action": "run", "Package": "p/one", "Test": "TestStarted"},
                       {"Action": "pass", "Package": "p/one", "Test": "TestParent/child", "Elapsed": 900},
                       {"Action": "pass", "Package": "p/one", "Elapsed": 950},
                       {"Action": "fail", "Package": "p/two", "Test": "TestBroken", "Elapsed": 0.0}]
            stream.write_text("not json\n[1]\n" + "".join(json.dumps(row) + "\n" for row in finished + ignored))
            run = {"lane": LINT, "shard": "", "status": "failed", "exit_code": 1,
                   "job_started_at": 80.0, "started_at": 100.0, "finished_at": 160.0}
            timings.record(root, run)
            tests = json.loads((root / "ci/timings.json").read_text())["tests"]
        self.assertEqual(len(tests), timings.SLOWEST_TESTS)
        self.assertEqual(tests[0], {"package": "p/one", "test": f"Test{timings.SLOWEST_TESTS + 2:03}", "seconds": timings.SLOWEST_TESTS + 2})
        self.assertEqual(tests[-1]["seconds"], 3)

    def test_run_publishes_one_file_bound_to_its_source(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            rows = {"receipt-verification-nightly-lint-1": {"lane": LINT, "shard": "", "status": "failed", "seconds": 700, "packages": {},
                                                             "tests": [{"package": "p", "test": "TestSlow", "seconds": 4}]},
                    "receipt-verification-nightly-lint-2": {"lane": LINT, "shard": "", "status": "passed", "seconds": 600, "packages": {},
                                                             "tests": [{"package": "p", "test": "TestSlow", "seconds": 9},
                                                                       {"package": "q", "test": "TestSlower", "seconds": 12}]},
                    "receipt-verification-nightly-behavior-0-1": {"lane": BEHAVIOR, "shard": "1/2", "status": "passed", "seconds": 900,
                                                                   "packages": {"a": 3}}}
            for index, (name, row) in enumerate(rows.items()):
                # The artifact service may root a receipt at its common directory, `ci/`.
                path = root / "receipts" / name / ("ci" if index else "") / "timings.json"
                path.parent.mkdir(parents=True)
                path.write_text(json.dumps({"basis": "setup-and-execution", "finished": True, **row}))
            browser = {"receipt-playwright-web-1-1": {"boot.spec.ts": 30, "prompt.spec.ts": 7},
                       "receipt-playwright-web-1-2": {"boot.spec.ts": 12.5, "broken.spec.ts": "9"},
                       "receipt-playwright-web-2-1": {"files.spec.ts": 40}}
            for name, measured in browser.items():
                path = root / "receipts" / name / "e2e-specs-1.json"
                path.parent.mkdir(parents=True)
                path.write_text(json.dumps(measured))
            environment = {"GITHUB_RUN_ID": "77", "SOURCE_SHA": "a" * 40, "SOURCE_TREE": "b" * 40}
            with patch.dict(timings.os.environ, environment), patch("builtins.print") as said:
                self.assertEqual(timings.main([str(root / "receipts"), str(root / "timings.json")]), 0)
            published = json.loads((root / "timings.json").read_text())
        self.assertEqual(published, {"run": 77, "source_sha": "a" * 40, "source_tree": "b" * 40,
                                     "lanes": {LINT: 600, f"{BEHAVIOR} 1/2": 900}, "packages": {"a": 3}, "race_packages": {},
                                     "specs": {"boot.spec.ts": 12.5, "files.spec.ts": 40, "prompt.spec.ts": 7},
                                     "tests": [{"package": "q", "test": "TestSlower", "seconds": 12},
                                               {"package": "p", "test": "TestSlow", "seconds": 9}]})
        self.assertIn("2 lane, 1 package, 2 test and 3 browser spec durations", said.call_args.args[0])

    def test_browser_shard_records_each_spec_file_with_its_retries(self):
        report = {"suites": [
            {"file": "boot.spec.ts", "specs": [{"tests": [{"results": [{"duration": 1500}, {"duration": 2500}]}]}],
             "suites": [{"specs": [{"tests": [{"results": [{"duration": 1000}]}]}]}]},
            {"file": "journey.spec.ts", "suites": [{"suites": [{"specs": [{"tests": [{"results": [{"duration": 250}]}]}]}]}]},
            {"file": "skipped.spec.ts", "specs": [{"tests": [{"results": []}]}]},
            {"file": "odd.spec.ts", "specs": [{"tests": [{"results": [{"duration": True}, {"duration": -5}]}]}]}]}
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "report.json").write_text(json.dumps(report))
            self.assertEqual(timings.main(["specs", str(root / "report.json"), str(root / "ci/e2e-specs-2.json")]), 0)
            self.assertEqual(json.loads((root / "ci/e2e-specs-2.json").read_text()),
                             {"boot.spec.ts": 5.0, "journey.spec.ts": 0.25})

    def archive(self, members):
        raw = io.BytesIO()
        with zipfile.ZipFile(raw, "w") as bundle:
            for name, value in members.items():
                bundle.writestr(name, value if isinstance(value, str) else json.dumps(value))
        return raw.getvalue()

    def test_plan_reads_the_newest_main_file_with_one_download(self):
        measured = {"run": 9, "lanes": {LINT: 60}, "packages": {"a": 1}, "tests": []}
        listing = {"artifacts": [
            {"id": 1, "expired": False, "created_at": "2026-11-14T02:00:00Z", "workflow_run": {"id": 7, "head_branch": "main"}},
            {"id": 2, "expired": False, "created_at": "2026-11-15T02:00:00Z", "workflow_run": {"id": 9, "head_branch": "main"}},
            {"id": 3, "expired": True, "created_at": "2026-11-16T02:00:00Z", "workflow_run": {"id": 11, "head_branch": "main"}},
            {"id": 4, "expired": False, "created_at": "2026-11-16T03:00:00Z", "workflow_run": {"id": 12, "head_branch": "topic"}}]}
        with patch.object(timings.github, "api", return_value=listing) as api, patch("builtins.print"), \
                patch.object(timings.subprocess, "check_output", return_value=self.archive({"timings.json": measured})) as download:
            self.assertEqual(timings.latest("owner/repo"), measured)
        api.assert_called_once_with("repos/owner/repo/actions/artifacts?name=nightly-timings&per_page=100")
        download.assert_called_once_with(["gh", "api", "repos/owner/repo/actions/artifacts/2/zip"])

    def test_plan_without_a_published_file_downloads_nothing(self):
        listing = {"artifacts": [{"id": 4, "expired": False, "created_at": "2026-11-16T03:00:00Z",
                                  "workflow_run": {"id": 12, "head_branch": "topic"}}]}
        with patch.object(timings.github, "api", return_value=listing), patch("builtins.print"), \
                patch.object(timings.subprocess, "check_output") as download:
            self.assertEqual(timings.resolve("owner/repo"), {})
        download.assert_not_called()

    def test_unreadable_published_files_plan_without_measurements(self):
        listing = {"artifacts": [{"id": 2, "expired": False, "created_at": "2026-11-15T02:00:00Z",
                                  "workflow_run": {"id": 9, "head_branch": "main"}}]}
        archives = [self.archive({"timings.json": {"lanes": {}, "packages": {}}, "extra.json": {}}),
                    self.archive({"other.json": {}}), self.archive({"timings.json": {"lanes": []}}),
                    self.archive({"timings.json": "x" * (timings.MAX_BYTES + 1)}), b"not a zip"]
        for raw in archives:
            with self.subTest(size=len(raw)), patch.object(timings.github, "api", return_value=listing), \
                    patch.object(timings.subprocess, "check_output", return_value=raw), patch("builtins.print") as warn:
                self.assertEqual(timings.resolve("owner/repo"), {})
                self.assertIn("Measured timings unavailable", warn.call_args.args[0])

    def test_unavailable_measurements_plan_without_them(self):
        refused = subprocess.CalledProcessError(1, ["gh"], stderr="HTTP 403: Resource not accessible")
        with patch.object(timings, "latest", side_effect=refused), patch("builtins.print") as warn:
            self.assertEqual(timings.resolve("owner/repo"), {})
        self.assertIn("HTTP 403", warn.call_args.args[0])

    def test_measured_lanes_order_the_capped_matrix(self):
        lanes = hosted_plan.lanes()
        unmeasured = hosted_plan.matrix("integration")["include"]
        measured = {row["timing_row"]: 60 for row in unmeasured}
        measured.update({BUILD: 300, DEN: 800, NATIVE: 600, RUNNER: 320, WEBKIT_GTK: 900})
        rows = hosted_plan.matrix("integration", timings={"lanes": measured, "packages": {}})["include"]
        selection = lambda rows: sorted((row["lane"], row["shard"], row["minutes"]) for row in rows)
        self.assertEqual(selection(rows), selection(unmeasured))
        self.assertEqual({row["lane"] for row in rows[:2]}, {BUILD, RUNNER})
        rest = [row["lane"] for row in rows if lanes[row["lane"]].get("priority", "normal") == "normal"]
        self.assertEqual(rest[:3], [WEBKIT_GTK, DEN, NATIVE])
        self.assertLess([row["lane"] for row in rows].index(RUNNER),
                        [row["lane"] for row in rows].index(BEHAVIOR))

    def test_plan_without_measurements_orders_by_budget(self):
        data = copy.deepcopy(planning.catalog())
        with patch.object(hosted_plan, "catalog", return_value=data):
            rows = hosted_plan.matrix("check", timings={})["include"]
        lanes = hosted_plan.lanes()
        order = [(hosted_schedule.PRIORITIES[row["priority"]], -row["minutes"])
                 for row in rows if row["priority"] != "compile"]
        self.assertEqual(order, sorted(order))

    def test_launch_attribution_distinguishes_planned_observed_and_shuffled_completions(self):
        # pkg/unmeasured is planned first, compiles slowly so it launches third, and runs longest.
        planned = ["pkg/unmeasured", "pkg/slow", "pkg/fast"]
        selected = sorted(planned)
        weights = {"pkg/slow": 12.0, "pkg/fast": 1.5, "pkg/unused": 99.0}
        completions = [
            {"package": "pkg/unmeasured", "elapsed": 42.5},
            {"package": "pkg/slow", "elapsed": 12.0},
            {"package": "pkg/fast", "elapsed": 1.5},
        ]
        stage = {
            "stage_id": "stage-001", "names": ["test:full"], "workers": 4,
            "started_at": 1000.0, "finished_at": 1050.0, "started_monotonic": 500.0,
            "packages": selected, "planned_packages": planned,
        }
        start_rows = [
            {"packages": selected},
            {"package": "pkg/fast", "workers": 1, "start_offset": 0.4},
            {"package": "pkg/slow", "workers": 2, "start_offset": 1.1},
            {"package": "pkg/unmeasured", "workers": 1, "start_offset": 6.25},
        ]
        run = {"lane": BEHAVIOR, "shard": "1/2", "status": "passed", "exit_code": 0,
               "job_started_at": 990.0, "started_at": 1000.0, "finished_at": 1050.0}
        for order in itertools.permutations(completions):
            with self.subTest(order=[row["package"] for row in order]), tempfile.TemporaryDirectory() as directory:
                root = Path(directory)
                (root / "ci").mkdir()
                (root / "ci/package-weights.json").write_text(json.dumps(weights))
                batch = root / "verification/a"
                batch.mkdir(parents=True)
                (batch / "stages.json").write_text(json.dumps([stage]))
                starts(root, "a", start_rows)
                events(root, "a", list(order))
                timings.record(root, run)
                measured = json.loads((root / "ci/timings.json").read_text())
                self.assertEqual(measured["launch"], {
                    "selected": 3, "measured": 2, "unmeasured": 1, "launched": 3,
                    "largest": {
                        "package": "pkg/unmeasured", "seconds": 42.5, "measured": False,
                        "planned_rank": 1, "observed_rank": 3, "start_offset": 6.25,
                    },
                })
                # Package timing artifact remains compatible with nightly merge.
                merged = timings.merge([root / "ci/timings.json"])
                self.assertEqual(merged["packages"], {"pkg/fast": 1.5, "pkg/slow": 12.0, "pkg/unmeasured": 42.5})

    def test_missing_starts_and_offsets_stay_unavailable_never_zero(self):
        planned = ["pkg/alpha", "pkg/beta"]
        stage = {"stage_id": "stage-001", "names": ["test:full"], "workers": 4,
                 "started_at": 100.0, "finished_at": 120.0, "started_monotonic": 200.0,
                 "packages": planned, "planned_packages": planned}
        run = {"lane": BEHAVIOR, "shard": "1/2", "status": "passed", "exit_code": 0,
               "job_started_at": 90.0, "started_at": 100.0, "finished_at": 120.0}
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "ci").mkdir()
            (root / "ci/package-weights.json").write_text(json.dumps({"pkg/alpha": 3.0}))
            batch = root / "verification/a"
            batch.mkdir(parents=True)
            (batch / "stages.json").write_text(json.dumps([stage]))
            events(root, "a", [{"package": "pkg/beta", "elapsed": 9.0}, {"package": "pkg/alpha", "elapsed": 2.0}])
            # Missing starts stream entirely: launched, observed_rank, and start_offset are None.
            timings.record(root, run)
            missing = json.loads((root / "ci/timings.json").read_text())["launch"]
            self.assertIsNone(missing["launched"])
            self.assertEqual(missing["largest"], {
                "package": "pkg/beta", "seconds": 9.0, "measured": False,
                "planned_rank": 2, "observed_rank": None, "start_offset": None,
            })
            # Present starts stream with missing/invalid offset vs legitimate exact 0.0 offset.
            starts(root, "a", [
                {"package": "pkg/alpha", "workers": 1, "start_offset": 0.0},
                {"package": "pkg/beta", "workers": 1},
            ])
            timings.record(root, run)
            no_offset = json.loads((root / "ci/timings.json").read_text())["launch"]
            self.assertEqual(no_offset["launched"], 2)
            self.assertEqual(no_offset["largest"]["observed_rank"], 2)
            self.assertIsNone(no_offset["largest"]["start_offset"])
            # Negative or boolean start_offset must also stay unavailable.
            starts(root, "a", [
                {"package": "pkg/beta", "workers": 1, "start_offset": -0.5},
                {"package": "pkg/alpha", "workers": 1, "start_offset": True},
            ])
            timings.record(root, run)
            bad_offset = json.loads((root / "ci/timings.json").read_text())["launch"]
            self.assertIsNone(bad_offset["largest"]["start_offset"])
            # Exact-origin launch (0.0) is recorded as 0.0, distinct from unavailable None.
            starts(root, "a", [{"package": "pkg/beta", "workers": 1, "start_offset": 0.0}])
            timings.record(root, run)
            zero_offset = json.loads((root / "ci/timings.json").read_text())["launch"]
            self.assertEqual(zero_offset["largest"]["start_offset"], 0.0)
            self.assertIsInstance(zero_offset["largest"]["start_offset"], float)

    def test_missing_plan_never_counts_observed_launches_as_selection_or_infers_command(self):
        run = {"lane": BEHAVIOR, "shard": "1/2", "status": "passed", "exit_code": 0,
               "job_started_at": 90.0, "started_at": 100.0, "finished_at": 120.0}
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "ci").mkdir()
            (root / "ci/package-weights.json").write_text(json.dumps({"pkg/alpha": 3.0}))
            starts(root, "a", [
                {"package": "pkg/alpha", "workers": 1, "start_offset": 0.5},
                {"package": "pkg/beta", "workers": 1, "start_offset": 1.25},
            ])
            events(root, "a", [{"package": "pkg/beta", "elapsed": 9.0}, {"package": "pkg/alpha", "elapsed": 2.0}])
            # No stages.json: plan counts stay None; launched and observed attribution remain intact.
            timings.record(root, run)
            no_plan = json.loads((root / "ci/timings.json").read_text())["launch"]
            self.assertEqual(no_plan, {
                "selected": None, "measured": None, "unmeasured": None, "launched": 2,
                "largest": {
                    "package": "pkg/beta", "seconds": 9.0, "measured": None,
                    "planned_rank": None, "observed_rank": 2, "start_offset": 1.25,
                },
            })
            rendered = "\n".join(verification_report.launch_summary_lines(no_plan))
            self.assertIn("plan unavailable, 2 launched.", rendered)
            self.assertIn("| `pkg/beta` | unavailable | 2 | 1.250s | 9.000s |", rendered)
            # stages.json with only command (no packages/planned_packages) must not infer planned order from command.
            (root / "verification/a/stages.json").write_text(json.dumps([{
                "stage_id": "stage-001", "names": ["test:full"], "workers": 4,
                "started_at": 100.0, "finished_at": 120.0,
                "command": ["bash", "scripts/go-test-digest.sh", "--", "pkg/beta", "pkg/alpha"],
            }]))
            timings.record(root, run)
            cmd_only = json.loads((root / "ci/timings.json").read_text())["launch"]
            self.assertIsNone(cmd_only["selected"])
            self.assertIsNone(cmd_only["measured"])
            self.assertIsNone(cmd_only["unmeasured"])
            self.assertIsNone(cmd_only["largest"]["planned_rank"])

    def test_conflicting_host_history_and_hosted_weights_follow_executor_ordering_input(self):
        selected = ["pkg/history_only", "pkg/hosted_only", "pkg/unmeasured"]
        hosted_weights = {"pkg/hosted_only": 4.0, "pkg/history_only": -1.0}
        host_history = {"pkg/history_only": 15.0}
        durations = verification_execute.measured_packages(selected, {**hosted_weights, **host_history})
        planned = verification_execute.package_order(selected, durations, sharded=True)
        self.assertEqual(planned, ["pkg/unmeasured", "pkg/history_only", "pkg/hosted_only"])
        run = {"lane": BEHAVIOR, "shard": "1/2", "status": "passed", "exit_code": 0,
               "job_started_at": 90.0, "started_at": 100.0, "finished_at": 130.0}
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "ci").mkdir()
            (root / "ci/package-weights.json").write_text(json.dumps(hosted_weights))
            batch = root / "verification/a"
            batch.mkdir(parents=True)
            (batch / "stages.json").write_text(json.dumps([{
                "stage_id": "stage-001", "names": ["test:full"], "workers": 4,
                "started_at": 100.0, "finished_at": 130.0,
                "packages": selected, "planned_packages": planned,
                "measured_packages": sorted(durations),
            }]))
            starts(root, "a", [
                {"package": "pkg/unmeasured", "workers": 1, "start_offset": 0.2},
                {"package": "pkg/history_only", "workers": 1, "start_offset": 0.8},
                {"package": "pkg/hosted_only", "workers": 1, "start_offset": 1.1},
            ])
            events(root, "a", [
                {"package": "pkg/history_only", "elapsed": 18.0},
                {"package": "pkg/hosted_only", "elapsed": 4.0},
                {"package": "pkg/unmeasured", "elapsed": 1.0},
            ])
            timings.record(root, run)
            launch = json.loads((root / "ci/timings.json").read_text())["launch"]
            self.assertEqual(launch, {
                "selected": 3, "measured": 2, "unmeasured": 1, "launched": 3,
                "largest": {
                    "package": "pkg/history_only", "seconds": 18.0, "measured": True,
                    "planned_rank": 2, "observed_rank": 2, "start_offset": 0.8,
                },
            })

    def test_equal_durations_and_no_launches_are_deterministic(self):
        planned = ["pkg/b", "pkg/a"]
        stage = {"stage_id": "stage-001", "names": ["test:full"], "workers": 4,
                 "started_at": 100.0, "finished_at": 120.0, "started_monotonic": 50.0,
                 "packages": ["pkg/a", "pkg/b"], "planned_packages": planned}
        run = {"lane": BEHAVIOR, "shard": "1/2", "status": "passed", "exit_code": 0,
               "job_started_at": 90.0, "started_at": 100.0, "finished_at": 120.0}
        for completion_order in ([{"package": "pkg/b", "elapsed": 10.0}, {"package": "pkg/a", "elapsed": 10.0}],
                                 [{"package": "pkg/a", "elapsed": 10.0}, {"package": "pkg/b", "elapsed": 10.0}]):
            with self.subTest(order=[r["package"] for r in completion_order]), tempfile.TemporaryDirectory() as directory:
                root = Path(directory)
                (root / "ci").mkdir()
                batch = root / "verification/a"
                batch.mkdir(parents=True)
                (batch / "stages.json").write_text(json.dumps([stage]))
                starts(root, "a", [
                    {"package": "pkg/b", "workers": 1, "start_offset": 0.25},
                    {"package": "pkg/a", "workers": 1, "start_offset": 1.75},
                ])
                events(root, "a", completion_order)
                timings.record(root, run)
                largest = json.loads((root / "ci/timings.json").read_text())["launch"]["largest"]
                self.assertEqual(largest, {
                    "package": "pkg/a", "seconds": 10.0, "measured": False,
                    "planned_rank": 2, "observed_rank": 2, "start_offset": 1.75,
                })
        # No launches: empty starts stream and no completion events.
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "ci").mkdir()
            (root / "ci/package-weights.json").write_text(json.dumps({"pkg/a": 4.0}))
            batch = root / "verification/a"
            batch.mkdir(parents=True)
            (batch / "stages.json").write_text(json.dumps([stage]))
            starts(root, "a", [])
            timings.record(root, run)
            launch = json.loads((root / "ci/timings.json").read_text())["launch"]
            self.assertEqual(launch, {"selected": 2, "measured": 1, "unmeasured": 1, "launched": 0, "largest": None})

    def test_go_test_exec_start_offset_uses_single_monotonic_origin(self):
        exec_mod = load_go_test_exec()
        self.assertEqual(exec_mod.start_offset({"PW_TEST_STAGE_STARTED_MONOTONIC": "100.25"}, 104.0), 3.75)
        self.assertEqual(exec_mod.start_offset({"PW_TEST_STAGE_STARTED_MONOTONIC": "100.25"}, 100.25), 0.0)
        for env, started in (
            ({}, 104.0),
            ({"PW_TEST_STAGE_STARTED_MONOTONIC": "not-a-float"}, 104.0),
            ({"PW_TEST_STAGE_STARTED_MONOTONIC": "nan"}, 104.0),
            ({"PW_TEST_STAGE_STARTED_MONOTONIC": "inf"}, 104.0),
            ({"PW_TEST_STAGE_STARTED_MONOTONIC": "105.0"}, 104.0),
        ):
            with self.subTest(env=env, started=started):
                self.assertIsNone(exec_mod.start_offset(env, started))

    def test_go_test_exec_emits_offset_at_launch_not_wrapper_entry_while_keeping_elapsed(self):
        exec_mod = load_go_test_exec()
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "go.mod").write_text("module fixture\n")
            pkg_dir = root / "pkg"
            pkg_dir.mkdir()
            scratch_dir = root / "scratch"
            scratch_dir.mkdir()
            events_path = root / "stage-001-events.jsonl"
            starts_path = root / "stage-001-events.starts"
            env = {
                "GOMAXPROCS": "2",
                "GO_TEST_PARALLEL": "2",
                "PW_TEST_STAGE_EVENTS": str(events_path),
                "PW_TEST_PACKAGE_STARTS": str(starts_path),
                "PW_TEST_STAGE_STARTED_MONOTONIC": "90.0",
                "PW_TEST_MODULE_ROOT": str(root),
                "PW_TEST_SCRATCH_ROOT": str(scratch_dir),
            }
            # Monotonic sequence: wrapper entry=100.0, start-record emission=105.0 (after scratch setup), exit=112.0.
            ticks = iter([100.0, 105.0, 112.0])
            with patch.object(exec_mod.sys, "argv", ["go-test-exec.py", "/bin/true"]), \
                    patch.dict(exec_mod.os.environ, env, clear=True), \
                    patch.object(exec_mod.os, "getcwd", return_value=str(pkg_dir)), \
                    patch.object(exec_mod.time, "monotonic", side_effect=lambda: next(ticks)), \
                    patch.object(exec_mod, "execute", return_value=(0, b"", False, None, {}, None)), \
                    patch.object(exec_mod.os, "waitstatus_to_exitcode", return_value=0):
                self.assertEqual(exec_mod.main(), 0)
            start_row = json.loads(starts_path.read_text())
            event_row = json.loads(events_path.read_text())
            self.assertEqual(start_row["start_offset"], 15.0)
            self.assertEqual(event_row["elapsed"], 12.0)

    def test_shard_planner_and_timing_reader_agree_on_membership_and_accounting(self):
        all_packages = [f"pkg/{index:02d}" for index in range(12)]
        weights = {
            "pkg/00": 50.0, "pkg/01": 10.0, "pkg/02": 0.0, "pkg/03": 0,
            "pkg/04": True, "pkg/05": False, "pkg/06": -1.0,
            "pkg/07": float("nan"), "pkg/08": float("inf"), "pkg/09": "4.0", "pkg/10": None,
            "pkg/unrelated": 25.0,
        }
        expected_known = verification_execute.measured_packages(all_packages, weights)
        self.assertEqual(set(expected_known), {"pkg/00", "pkg/01", "pkg/02", "pkg/03"})
        seen = []
        total_measured = 0
        total_unmeasured = 0
        for shard_index in range(1, 4):
            shard = f"{shard_index}/3"
            selected = verification_execute.shard_packages(all_packages, shard, weights)
            planned = verification_execute.package_order(selected, weights, sharded=True)
            seen.extend(selected)
            with tempfile.TemporaryDirectory() as directory:
                root = Path(directory)
                (root / "ci").mkdir()
                (root / "ci/package-weights.json").write_text(json.dumps(weights, allow_nan=True))
                batch = root / "verification/a"
                batch.mkdir(parents=True)
                stage = {"stage_id": "stage-001", "names": ["test:full"], "workers": 4,
                         "started_at": 10.0, "finished_at": 20.0, "started_monotonic": 10.0,
                         "packages": selected, "planned_packages": planned}
                (batch / "stages.json").write_text(json.dumps([stage]))
                starts(root, "a", [{"package": p, "workers": 1, "start_offset": float(i)} for i, p in enumerate(planned)])
                events(root, "a", [{"package": p, "elapsed": 1.0} for p in selected])
                run = {"lane": BEHAVIOR, "shard": shard, "status": "passed", "exit_code": 0,
                       "job_started_at": 0.0, "started_at": 10.0, "finished_at": 20.0}
                timings.record(root, run)
                launch = json.loads((root / "ci/timings.json").read_text())["launch"]
            shard_known = verification_execute.measured_packages(selected, weights)
            self.assertEqual(launch["selected"], len(selected))
            self.assertEqual(launch["measured"], len(shard_known))
            self.assertEqual(launch["unmeasured"], len(selected) - len(shard_known))
            self.assertEqual(launch["launched"], len(selected))
            total_measured += launch["measured"]
            total_unmeasured += launch["unmeasured"]
            rendered = "\n".join(verification_report.launch_summary_lines(launch))
            self.assertIn("#### Package launch", rendered)
            self.assertIn(f"{launch['measured']} measured", rendered)
            self.assertIn(f"{launch['unmeasured']} unmeasured", rendered)
        self.assertEqual(sorted(seen), all_packages)
        self.assertEqual(total_measured, len(expected_known))
        self.assertEqual(total_unmeasured, len(all_packages) - len(expected_known))


if __name__ == "__main__":
    unittest.main()
