"""The tier check finds every Go test no tier runs, and only those."""
import copy
import json
from pathlib import Path
import tempfile
import textwrap
import unittest
from unittest.mock import patch

from ci_policy import hosted_plan, tier_reach
from ci_policy.tier_reach import runs as tier_runs
from ci_policy.tier_reach.conditions import Index
from ci_policy.tier_reach.expression import Expression, evaluate
from ci_policy.tier_reach.source import name_matches, parse_file, satisfied, tokens
from ci_policy.tier_reach.workflow_values import Values
import verification_plan as planning

MODULE = "example.test/module"

SOURCES = {
    "go.mod": f"module {MODULE}\n",
    "gate/gate.go": """
        package gate

        import (
        	"os"
        	"strings"
        	"testing"
        )

        const EnvRequired = "EXAMPLE_REQUIRED"

        func required() bool {
        	v := strings.TrimSpace(strings.ToLower(os.Getenv(EnvRequired)))
        	return v == "1"
        }

        // Require skips without the tool unless the lane promised it.
        func Require(t testing.TB, present bool) {
        	t.Helper()
        	if present {
        		return
        	}
        	if required() {
        		t.Fatal("promised")
        	}
        	t.Skip("absent")
        }
        """,
    "pkg/pkg_test.go": """
        package pkg

        import (
        	"os"
        	"os/exec"
        	"runtime"
        	"testing"

        	"example.test/module/gate"
        )

        const envFixture = "EXAMPLE_FIXTURE"

        func TestPlain(t *testing.T) {}

        func TestEnvGated(t *testing.T) {
        	if v, ok := os.LookupEnv("EXAMPLE_GATE"); !ok || v == "" {
        		t.Skip("set EXAMPLE_GATE")
        	}
        }

        func TestShortGated(t *testing.T) {
        	if testing.Short() {
        		t.Skip("slow")
        	}
        }

        func TestLinuxOnlyBySwitch(t *testing.T) {
        	switch runtime.GOOS {
        	case "linux":
        	default:
        		t.Skip("linux only")
        	}
        }

        func TestRequiredTool(t *testing.T) {
        	_, err := exec.LookPath("tool")
        	gate.Require(t, err == nil)
        }

        func TestReturnsEarly(t *testing.T) {
        	if os.Getenv("EXAMPLE_RETURN") != "1" {
        		return
        	}
        }

        func TestHelperChild(t *testing.T) {
        	if os.Getenv(envFixture) != "1" {
        		t.Skip("helper process")
        	}
        }

        func TestStartsHelper(t *testing.T) {
        	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperChild$")
        	cmd.Env = append(os.Environ(), envFixture+"=1")
        	_ = cmd.Run()
        }

        func TestRaw(t *testing.T) {
        	_ = `
        }
        func TestNotATest(t *testing.T) {
        `
        }
        """,
    "sub/sub_test.go": """
        package sub

        import (
        	"os"
        	"testing"

        	"example.test/module/gate"
        )

        func TestSubtestSkipsOnly(t *testing.T) {
        	t.Run("inner", func(t *testing.T) { t.Skip("inner only") })
        }

        func TestSubtests(t *testing.T) {
        	pair := os.Getenv("EXAMPLE_PAIR")
        	t.Run("always runs", func(t *testing.T) {})
        	t.Run("needs a pair", func(t *testing.T) {
        		if pair == "" {
        			t.Skip("no pair")
        		}
        	})
        	for _, name := range []string{"a", "b"} {
        		t.Run(name, func(t *testing.T) {
        			t.Run("deep", func(t *testing.T) { gate.Require(t, name == "a") })
        			t.Run("deep pair", func(t *testing.T) {
        				if pair == "" {
        					t.SkipNow()
        				}
        			})
        		})
        	}
        	wait := func(t *testing.T) { t.Skip("not a subtest") }
        	_ = wait
        }

        func TestAlwaysSkips(t *testing.T) { t.Skip("never") }
        """,
    "pkg/darwin_only_test.go": """
        //go:build darwin

        package pkg

        import "testing"

        func TestDarwinOnly(t *testing.T) {}
        """,
    "pkg/tagged_test.go": """
        //go:build integration && !race

        package pkg

        import "testing"

        func TestIntegrationOnly(t *testing.T) {}
        """,
    "pkg/manual_windows_test.go": """
        package pkg

        import "testing"

        func TestWindowsOnly(t *testing.T) {}
        """,
}


def run(label, goos="linux", tags=(), short=False, environment=None, packages=("./...",), name=None):
    return tier_runs.Run(label, goos, "amd64", frozenset(tags), short, dict(environment or {}), list(packages),
                         "", name, None, MODULE)


class TierReachTests(unittest.TestCase):
    def test_named_digest_selection_is_visible_to_tier_coverage(self):
        with tempfile.TemporaryDirectory() as tmp:
            catalog = Path(tmp) / "plan.json"
            selection = {"packages": ["./internal/portablepython", "./internal/toolhost"],
                         "tests": ["TestFirst", "TestSecond"]}
            configuration = json.loads(planning.CATALOG.read_text())
            configuration["go"]["test:wiring"]["named_selectors"] = {"pair": selection}

            def write():
                catalog.write_text(json.dumps(configuration))

            write()
            with patch.object(planning, "CATALOG", catalog):
                selected = planning.go_selection(["--named-tests", "test:wiring/pair"], "test:digest")
                self.assertEqual(selected["flags"], ["-run=^(TestFirst|TestSecond)$"])
                self.assertEqual(selected["packages"], selection["packages"])
                with self.assertRaises(ValueError):
                    planning.go_selection(["./internal/pythonhttp", "--named-tests", "test:wiring/pair"], "test:digest")
                runs = tier_runs.go_runs(["test:digest"], ["--named-tests", "test:wiring/pair"],
                                         "staged", "linux", "amd64", {}, MODULE, {})
                self.assertEqual(len(runs), 1)
                for package in ("internal/portablepython", "internal/toolhost"):
                    self.assertTrue(runs[0].selects_package(package))
                self.assertTrue(runs[0].selects_name("TestSecond"))
                self.assertFalse(runs[0].selects_name("TestSecondExtra"))
                with self.assertRaises(ValueError):
                    planning.named_tests("test:wiring/unknown")
                valid = dict(selection)
                for field, invalid in (*(("tests", value) for value in
                                         (["TestFirst", "TestFirst"], ["Test.*"], [], "TestFirst")),
                                       *(("packages", value) for value in
                                         (["./a", "./a"], ["./a/..."], ["a"], [], None))):
                    selection.update(valid, **{field: invalid})
                    write()
                    with self.subTest(field=field, invalid=invalid), self.assertRaises(ValueError):
                        planning.named_tests("test:wiring/pair")

    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.root = Path(self.directory.name)
        for name, text in SOURCES.items():
            path = self.root / name
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text(textwrap.dedent(text).lstrip())
        self.index = Index(self.root, MODULE)

    def verdicts(self, runs, tags=(), named=()):
        findings = tier_reach.unreached(self.index, runs, set(tags), set(named))
        return {finding.split(":", 2)[1]: finding.split(":", 2)[2] for finding in findings
                if finding.startswith("pkg/")}

    def test_each_gate_holds_a_test_back_until_some_run_satisfies_it(self):
        short = run("short", short=True)
        found = self.verdicts([short])
        self.assertEqual(set(found), {"TestEnvGated", "TestShortGated", "TestReturnsEarly", "TestDarwinOnly",
                                      "TestIntegrationOnly", "TestWindowsOnly"})
        self.assertIn("skips it", found["TestShortGated"])
        self.assertIn("darwin", found["TestDarwinOnly"])
        everything = [short,
                      run("full", tags=("integration",), environment={"EXAMPLE_GATE": "x", "EXAMPLE_RETURN": "1"}),
                      run("mac", goos="darwin")]
        self.assertEqual(set(self.verdicts(everything)), {"TestWindowsOnly"})

    def test_a_subtest_that_skips_in_every_run_is_found_under_its_name(self):
        def found(*runs, named=()):
            findings = tier_reach.unreached(self.index, list(runs), set(), set(named))
            return {f.split(":", 2)[1] for f in findings if f.startswith("sub/")}

        computed = 1 + next(i for i, line in enumerate(textwrap.dedent(SOURCES["sub/sub_test.go"]).lstrip().splitlines())
                            if "t.Run(name" in line)
        never = {"TestAlwaysSkips", "TestSubtestSkipsOnly/inner"}
        self.assertEqual(found(run("plain")), {*never, "TestSubtests/needs a pair",
                                               f"TestSubtests/line {computed}/deep pair"})
        paired = run("paired", environment={"EXAMPLE_PAIR": "x"})
        self.assertEqual(found(run("plain"), paired), never)
        self.assertEqual(found(paired, named={f"sub/sub_test.go:{name}" for name in never}), set())
        self.assertEqual(found(run("other test", name="^TestSubtests$"), named=()),
                         {"TestAlwaysSkips", "TestSubtestSkipsOnly", *(found(run("plain")) - never)},
                         "a test no run selects is one finding, not one for each subtest")

    def test_a_named_list_declares_exactly_the_packages_of_its_tests(self):
        def found(packages, tests):
            selection = {"packages": packages, "tests": tests}
            return tier_reach.misplaced_names(self.index, {"recipe": {"named_selectors": {"list": selection}}, "other": {}})

        self.assertEqual(found(["./pkg", "./sub"], ["TestPlain", "TestSubtests"]), [])
        self.assertEqual(found(["./pkg"], ["TestPlain", "TestSubtests"]),
                         ["recipe/list: no package of the list defines TestSubtests"])
        self.assertEqual(found(["./pkg", "./sub"], ["TestPlain"]), ["recipe/list: ./sub defines none of its tests"])

    def test_platform_switch_and_raced_tags_are_judged_per_run(self):
        self.assertIn("TestLinuxOnlyBySwitch", self.verdicts([run("mac", goos="darwin")]))
        self.assertNotIn("TestLinuxOnlyBySwitch", self.verdicts([run("linux")]))
        self.assertIn("TestIntegrationOnly", self.verdicts([run("race", tags=("integration", "race"))]))

    def test_a_promised_requirement_counts_as_reached_and_name_filters_apply(self):
        selective = run("selected", name="^TestRequiredTool$", environment={"EXAMPLE_REQUIRED": "1"})
        found = self.verdicts([selective])
        self.assertNotIn("TestRequiredTool", found)
        self.assertIn("-run", found["TestPlain"])
        self.assertNotIn("TestHelperChild", found, "a helper process is reached with the test that starts it")

    def test_declared_exemptions_cover_tags_and_names_and_go_stale(self):
        everything = [run("full", tags=("integration",), environment={"EXAMPLE_GATE": "x", "EXAMPLE_RETURN": "1"}),
                      run("mac", goos="darwin")]
        windows = "pkg/manual_windows_test.go:TestWindowsOnly"
        self.assertEqual(self.verdicts(everything, named={windows}), {})
        stale = self.verdicts(everything, named={windows, "pkg/pkg_test.go:TestPlain", "pkg/gone_test.go:TestGone"})
        self.assertIn("declared not run, yet", stale["TestPlain"])
        self.assertIn("no such test", stale["TestGone"])
        self.assertNotIn("TestIntegrationOnly", self.verdicts([run("plain")], tags={"integration"}, named={windows}))

    def test_source_reading_follows_gofmt_layout_and_build_rules(self):
        parsed = parse_file(self.root / "pkg/pkg_test.go", "pkg")
        names = [f.name for f in parsed.functions]
        self.assertIn("TestRaw", names)
        self.assertNotIn("TestNotATest", names, "a raw string never opens a declaration")
        self.assertEqual(parsed.constants["envFixture"], "EXAMPLE_FIXTURE")
        self.assertEqual(parsed.imports["gate"], f"{MODULE}/gate")
        self.assertTrue(satisfied("(linux || darwin) && !race && go1.26", {"linux"}))
        self.assertFalse(satisfied("linux && cgo", {"linux"}))
        self.assertTrue(name_matches("x_linux_arm64_test.go", "linux", "arm64"))
        self.assertFalse(name_matches("x_windows.go", "linux", "amd64"))
        self.assertTrue(name_matches("linux.go", "darwin", "arm64"), "the first element never constrains")
        braces = [t.text for t in tokens('x := "{"\ny := 1\n')]
        self.assertEqual(braces.count("{"), 0)
        self.assertEqual(braces.count(";"), 2)

    def test_conditions_decide_only_what_a_run_fixes(self):
        files = {f.path.name: f for f in self.index.files}
        lane = run("linux", environment={"EXAMPLE_GATE": "YES", "EXAMPLE_REQUIRED": "1", "UNSET_VALUE": None})
        cases = [
            ("pkg_test.go", 'runtime.GOARCH == "arm64"', {}, False),
            ("pkg_test.go", 'runtime.GOOS != "darwin" && !testing.Short()', {}, True),
            ("pkg_test.go", 'gate.EnvRequired == "EXAMPLE_REQUIRED"', {}, True),
            ("pkg_test.go", 'os.Getenv(envFixture) == ""', {}, None),
            ("pkg_test.go", 'os.Getenv("UNSET_VALUE") == "1"', {}, None),
            ("gate.go", 'strings.ToLower(os.Getenv("EXAMPLE_GATE")) == "yes"', {}, True),
            ("gate.go", 'required() || false', {}, True),
            ("gate.go", '!(true && false) || os.Getenv("MISSING") != ""', {}, True),
            ("gate.go", 'Require(t, true)', {}, None),
            ("gate.go", 'count > 3', {}, None),
            ("gate.go", 'a + b == ""', {}, None),
            ("gate.go", '-limit == 0', {}, None),
            ("gate.go", 'items[0] == "a"', {}, None),
            ("gate.go", 'value.Field.Method() == "a"', {}, None),
            ("gate.go", '(os.Getenv("X") == "1"', {}, None),
            ("gate.go", 'os.Getenv(1) == ""', {}, None),
            ("gate.go", '42 == 42', {}, None),
            ("gate.go", 'loop == ""', {"loop": (None, tokens("loop"))}, None),
            ("gate.go", 'present', {"present": (1, tokens('os.LookupEnv("EXAMPLE_GATE")'))}, True),
            ("gate.go", 'value == "YES"', {"value": (0, tokens('os.LookupEnv("EXAMPLE_GATE")'))}, True),
            ("gate.go", 'strings.TrimSpace(other) == ""', {"other": (0, tokens("pair()"))}, None),
        ]
        for name, text, bindings, want in cases:
            with self.subTest(text=text):
                tree = Expression(self.index, files[name], bindings).parse(tokens(text))
                self.assertEqual(evaluate(tree, lane), want)

    def test_runs_select_packages_names_and_scripted_digests(self):
        selected = tier_runs.Run("r", "linux", "amd64", frozenset(), False, {}, ["./..."],
                                 r"/test/(contract)(/|$)", "^(TestA|TestB)$/sub", None, MODULE)
        self.assertTrue(selected.selects_package("internal/x"))
        self.assertFalse(selected.selects_package("test/contract"))
        self.assertTrue(selected.selects_name("TestB"))
        self.assertFalse(selected.selects_name("TestC"))
        shell = tier_runs.digest_calls(
            'A=1 bash "${ROOT}/scripts/go-test-digest.sh" --full --tags x --name n -- ./a ./b -run \'^T$\' -count=1\n'
            'bash s/with-bundled-scanners.sh -- bash s/go-test-digest.sh --name m -- ./c -tags=y\n')
        self.assertEqual(shell[0], (frozenset({"x"}), False, {"A": "1"}, ["./a", "./b"], "^T$"))
        self.assertEqual(shell[1][0], frozenset({"y"}))
        self.assertEqual(shell[1][2]["LYCAON_SCANNER_SUITE_REQUIRED"], "1")
        literal = tier_runs.digest_calls('[ "go-test-digest.sh", "--tags", "z", "--", "-run", pattern, "./d"]',
                                         literal=True)
        self.assertEqual(literal, [(frozenset({"z"}), True, {}, ["./d"], None)])
        taskfile = {"outer": {"cmds": [{"task": "inner"}]},
                    "inner": {"cmds": ["bash {{.SCRIPTS_DIR}}/go-test-digest.sh --full --name i -- ./e"]}}
        self.assertEqual(tier_runs.scripted_runs("outer", taskfile)[0][3], ["./e"])

    def test_workflow_steps_and_lanes_become_runs_with_declared_environment(self):
        step = 'X=1 ./task test:digest -- ./internal/browser -run \'^TestB$\' -count=1 | tee log'
        self.assertEqual(list(tier_runs.task_invocations(step)),
                         [({"X": "1"}, ["test:digest"], ["./internal/browser", "-run", "^TestB$", "-count=1"])])
        workflows = {
            "ci.yml": {True: {"pull_request": None}, "jobs": {"p": {"uses": "./.github/workflows/platform.yml"}}},
            "platform.yml": {True: {"workflow_call": None}, "jobs": {"mac": {
                "runs-on": "macos-15", "env": {"UNDECLARED": "1", "PW_CONFINE_REQUIRED": "1"},
                "steps": [{"name": "go", "run": step}]}}},
            "manual.yml": {True: {"workflow_dispatch": None}, "jobs": {}},
            "verification.yml": {True: {"workflow_call": None},
                                 "jobs": {"verify": {"env": {"PW_X": "${{ inputs.x }}"}, "steps": [
                                     {"name": "prepare", "env": {"PW_OTHER": "1"}},
                                     {"name": "stage", "id": "stage", "run": 'echo "root=x" >> "$GITHUB_OUTPUT"', "if": "${{ runner.os == 'Linux' && matrix.portable_python }}"},
                                     {"name": "lane", "env": {"LANE": "${{ matrix.lane }}",
                                                              "PW_STAGED": "${{ steps.stage.outputs.root }}"}}]}}},
        }
        self.assertEqual(tier_runs.tier_workflows(workflows), ["ci.yml", "platform.yml"])
        mac = tier_runs.workflow_runs(workflows, MODULE, {})
        self.assertEqual({(r.goos, r.run) for r in mac}, {("darwin", "^TestB$")})
        self.assertEqual(mac[0].environment, {"GITHUB_ACTIONS": "true", "PW_CONFINE_REQUIRED": "1"},
                         "GitHub's own variable is known and the scheduler drops undeclared names")
        lanes = tier_runs.lane_runs(workflows, MODULE, {})
        self.assertTrue(lanes)
        self.assertTrue(all(r.environment["PW_X"] is None for r in lanes), "an expression's value is unknown")
        self.assertEqual({r.environment["GITHUB_ACTIONS"] for r in lanes}, {"true"})
        all_lanes = {r.label.split(":")[0] for r in lanes}
        matrix_rows = [row for profile in sorted(hosted_plan.PROFILES) for row in hosted_plan.matrix(profile)["include"]]
        expected_staged = {
            f"lane {row['lane']}"
            for row in matrix_rows
            if row["runner"].startswith("ubuntu") and row["portable_python"] and f"lane {row['lane']}" in all_lanes
        }
        expected_unstaged = all_lanes - expected_staged
        staged = {r.label.split(":")[0] for r in lanes if r.environment["PW_STAGED"] is None}
        unstaged = {r.label.split(":")[0] for r in lanes if r.environment["PW_STAGED"] == ""}
        self.assertTrue(expected_staged, "matrix must provide a positive control lane")
        self.assertTrue(expected_unstaged, "matrix must provide a negative control lane")
        self.assertEqual(staged, expected_staged, "only Linux lanes whose matrix row declares the provision may see staged files")
        self.assertEqual(unstaged, expected_unstaged, "lanes without the provision must receive an empty staged output")
        self.assertTrue(staged.isdisjoint(unstaged))
        self.assertTrue(all(r.environment["PW_STAGED"] in {None, ""} and "PW_OTHER" not in r.environment for r in lanes))
        self.assert_switched_off(workflows)
        workflows["verification.yml"]["jobs"]["verify"]["steps"].pop()
        with self.assertRaises(ValueError):
            tier_runs.lane_runs(workflows, MODULE, {})

    def assert_switched_off(self, workflows):
        """A job, step or call whose condition is certainly false runs nothing; one a run decides may run."""
        lane = ("verification.yml", "verify")
        for (name, job), read in {lane: tier_runs.lane_runs, ("platform.yml", "mac"): tier_runs.workflow_runs}.items():
            for place in ("job", "step"):
                for condition, runs in ((False, False), ("runner.os == 'Windows'", False), ("github.actor == 'x'", True)):
                    changed = copy.deepcopy(workflows)
                    target = changed[name]["jobs"][job]
                    (target if place == "job" else target["steps"][-1])["if"] = condition
                    with self.subTest(job=job, place=place, condition=condition):
                        self.assertEqual(bool(read(changed, MODULE, {})), runs)
        workflows = copy.deepcopy(workflows)
        workflows["ci.yml"]["jobs"]["p"]["if"] = False
        self.assertEqual(tier_runs.tier_workflows(workflows), ["ci.yml"])

    def test_step_expressions_come_to_a_value_only_when_the_row_decides_them(self):
        path = 'printf "path=%s\\n" "$x" >> "$GITHUB_OUTPUT"'
        steps = [{"id": "off", "run": path, "if": "matrix.nix"}, {"id": "on", "run": path},
                 {"id": "never", "run": path, "if": False}, {"id": "program", "run": 'python3 plan.py >> "$GITHUB_OUTPUT"'},
                 {"id": "outside", "uses": "owner/action@v1"}, {"id": "unseen", "run": "python3 plan.py"},
                 {"id": "local", "uses": "./.github/actions/setup-opengrep"}, {"id": "maybe", "run": path, "if": "inputs.other == 'x' && matrix.shell"}]
        values = Values({"lane": "race", "nix": False, "shell": True, "minutes": 5}, {"profile": "fast"}, "Linux", steps)
        for expression, expected in {
            "matrix.nix && 'a' || 'b'": "b", "matrix.shell && 'a' || 'b'": "a", "matrix.absent": "",
            "matrix.minutes == 5": True, "inputs.profile != 'FAST'": False, "!(runner.os == 'Linux')": False,
            "inputs.other": None, "inputs.other && matrix.nix": None, "inputs.other || matrix.shell": None,
            "inputs.other == 'x'": None, "format('{0}/x', runner.temp)": None, "matrix.nix && format('it''s') || ''": "",
            "steps.off.outputs.path": "", "steps.on.outputs.path": None, "steps.maybe.outputs.path": None,
            "steps.on.outcome": None, "steps.never.outputs.path": "", "steps.program.outputs.any": None,
            "steps.outside.outputs.any": None, "steps.unseen.outputs.any": None, "steps.local.outputs.artifact-directory": None,
        }.items():
            with self.subTest(expression):
                self.assertEqual(values.evaluate(expression), expected)
        self.assertEqual(values.text("${{ matrix.lane }}-${{ matrix.shell }}"), "race-true")
        self.assertIsNone(values.text("${{ matrix.lane }}-${{ github.sha }}"))
        self.assertEqual(values.environment({"env": {"ON": True, "OFF": False, "EMPTY": None, "COUNT": 3}}),
                         {"ON": "true", "OFF": "false", "EMPTY": "", "COUNT": "3"})
        for broken in ("steps.onn.outputs.path", "steps.on.outputs.paht", "steps.local.outputs.absent", "matrix.nix &&", "(matrix.nix", "matrix.nix matrix.shell", "matrix['nix']"):
            with self.subTest(broken), self.assertRaises(ValueError):
                values.evaluate(broken)

    def test_catalog_requires_a_reason_for_every_exemption(self):
        good = copy.deepcopy(planning.catalog())
        for mutate in (lambda c: c["not_run"]["tags"].update({"x": ""}),
                       lambda c: c["not_run"]["tests"].append({"go": ["a:TestA"]}),
                       lambda c: c["not_run"].pop("tags")):
            bad = copy.deepcopy(good)
            mutate(bad)
            with tempfile.TemporaryDirectory() as directory:
                path = Path(directory) / "verification-plan.json"
                path.write_text(json.dumps(bad))
                with patch.object(planning, "CATALOG", path), self.assertRaises(ValueError):
                    planning.catalog()

    def test_declared_rust_tests_must_exist(self):
        present = "lycaon-den/src-tauri/src/protected_launch/none.rs:non_unix_targets_are_never_protected"
        self.assertEqual(tier_reach.missing_rust({present}), [])
        self.assertEqual(len(tier_reach.missing_rust({present + "_gone"})), 1)

    def test_multi_target_lane_retains_its_arguments(self):
        fake_catalog = copy.deepcopy(planning.catalog())
        fake_catalog["ci"] = {
            "multi": {
                "runner": "ubuntu-24.04",
                "targets": ["test:short", "test:digest"],
                "arguments": ["-run=^TestOnly$"],
                "profiles": ["integration"],
                "changes": ["always"],
            }
        }
        with patch.object(tier_runs, "lane_environments", return_value={"multi": [{}]}), \
                patch.object(tier_runs, "catalog", return_value=fake_catalog):
            runs = tier_runs.lane_runs({}, MODULE, {})
        self.assertEqual(len(runs), 2)
        self.assertTrue(all(r.run == "^TestOnly$" for r in runs), [(r.label, r.run) for r in runs])

    def test_sibling_subtest_run_filter_does_not_count_as_reaching_skipped_subtest(self):
        plain = run("plain")
        sibling = run("sibling", name="^TestSubtests$/^always runs$", environment={"EXAMPLE_PAIR": "x"})
        findings = tier_reach.unreached(self.index, [plain, sibling], set(), set())
        found = {f.split(":", 2)[1] for f in findings if f.startswith("sub/")}
        self.assertIn("TestSubtests/needs a pair", found)
        # A non-literal subtest name ("line N") is unknown, so a -run filter
        # with a subtest pattern still counts as selecting it.
        computed = 1 + next(i for i, line in enumerate(textwrap.dedent(SOURCES["sub/sub_test.go"]).lstrip().splitlines())
                            if "t.Run(name" in line)
        dynamic = run("dynamic", name="^TestSubtests$/^a$", environment={"EXAMPLE_PAIR": "x"})
        dynamic_found = {f.split(":", 2)[1] for f in tier_reach.unreached(self.index, [plain, dynamic], set(), set())
                         if f.startswith("sub/")}
        self.assertNotIn(f"TestSubtests/line {computed}/deep pair", dynamic_found)

    def test_nested_subtest_inherits_enclosing_subtest_skip_conditions(self):
        nested_file = self.root / "sub" / "nested_test.go"
        nested_file.write_text(textwrap.dedent("""
            package sub

            import (
            	"os"
            	"testing"
            )

            func TestNestedGate(t *testing.T) {
            	t.Run("outer", func(t *testing.T) {
            		if os.Getenv("OUTER_GATE") == "" {
            			t.Skip("outer")
            		}
            		t.Run("inner", func(t *testing.T) {})
            	})
            }
        """).lstrip())
        index = Index(self.root, MODULE)
        findings = tier_reach.unreached(index, [run("plain")], set(), set())
        found = {f.split(":", 2)[1] for f in findings if f.startswith("sub/nested_test.go:")}
        self.assertIn("TestNestedGate/outer", found)
        self.assertIn("TestNestedGate/outer/inner", found)
        reached = tier_reach.unreached(index, [run("open", environment={"OUTER_GATE": "1"})], set(), set())
        self.assertEqual([f for f in reached if f.startswith("sub/nested_test.go:")], [])

    def test_a_variable_given_to_a_started_test_process_decides_nothing(self):
        (self.root / "sub" / "restart_test.go").write_text(textwrap.dedent("""
            package sub

            import (
            	"os"
            	"os/exec"
            	"testing"
            )

            const reportEnv = "EXAMPLE_REPORT"

            func startCell(t *testing.T, only string) {
            	cmd := exec.Command(os.Args[0], "-test.run="+only)
            	cmd.Env = append(os.Environ(), reportEnv+"="+t.TempDir(), "EXAMPLE_CELL=1")
            	_ = cmd.Run()
            }

            func startOther() {
            	cmd := exec.Command("other-program")
            	cmd.Env = append(os.Environ(), "EXAMPLE_OTHER=1")
            	_ = cmd.Run()
            }

            func TestRestartsItself(t *testing.T) {
            	if report := os.Getenv(reportEnv); report != "" {
            		t.Run("report", func(t *testing.T) {})
            		return
            	}
            	if _, cell := os.LookupEnv("EXAMPLE_CELL"); cell {
            		t.Run("cell", func(t *testing.T) {})
            	}
            	if os.Getenv("EXAMPLE_OTHER") != "" {
            		t.Run("other program", func(t *testing.T) {})
            	}
            	if os.Getenv("EXAMPLE_NOBODY") != "" {
            		t.Run("nobody", func(t *testing.T) {})
            	}
            	startCell(t, "^"+t.Name()+"$")
            }

            func TestNeitherSkipsNorReturns(t *testing.T) {
            	if os.Getenv("EXAMPLE_NOBODY") != "" {
            		t.Run("nobody", func(t *testing.T) {})
            	}
            }
            """).lstrip())
        found = tier_reach.unreached(Index(self.root, MODULE), [run("plain")], set(), set())
        self.assertEqual({f.split(":", 2)[1] for f in found if f.startswith("sub/restart_test.go")},
                         {"TestRestartsItself/other program", "TestRestartsItself/nobody",
                          "TestNeitherSkipsNorReturns/nobody"})

    def test_unnamed_testing_parameter_is_recognized_as_a_go_test(self):
        from ci_policy.tier_reach.source import test_kind
        unnamed = self.root / "pkg" / "unnamed_test.go"
        unnamed.write_text("package pkg\n\nimport \"testing\"\n\nfunc TestUnnamed(*testing.T) {}\nfunc FuzzUnnamed(*testing.F) {}\n")
        parsed = parse_file(unnamed, "pkg")
        kinds = {f.name: test_kind(f) for f in parsed.functions}
        self.assertEqual(kinds["TestUnnamed"], "test")
        self.assertEqual(kinds["FuzzUnnamed"], "fuzz")

    def test_unknown_conjunction_and_printf_format_output_stay_unknown(self):
        steps = [
            {"id": "fmt", "run": "printf '%s=%s\\n' path \"$x\" >> \"$GITHUB_OUTPUT\""},
            {"id": "never", "run": "echo \"path=x\" >> \"$GITHUB_OUTPUT\"", "if": "inputs.other && matrix.nix"},
        ]
        values = Values({"nix": False}, {}, "Linux", steps)
        self.assertIsNone(values.evaluate("inputs.other && matrix.nix"))
        self.assertIsNone(values.text("${{ inputs.other && matrix.nix }}"))
        self.assertFalse(values.runs(steps[1]))
        self.assertEqual(values.evaluate("steps.never.outputs.path"), "")
        self.assertIsNone(values.evaluate("steps.fmt.outputs.path"))


if __name__ == "__main__":
    unittest.main()
