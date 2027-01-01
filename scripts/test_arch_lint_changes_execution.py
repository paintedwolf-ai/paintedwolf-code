import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

sys.path.insert(0, str(Path(__file__).resolve().parent))

import analysis_tools  # noqa: E402
import arch_lint_changes  # noqa: E402
import change_report  # noqa: E402

# The fake reads findings for its subcommand from <tree>/findings.json.
FAKE_ARCH_LINT = """#!/usr/bin/env python3
import json, sys
args = sys.argv[1:]
tree = None
for flag in ("-dir", "-root"):
    if flag in args:
        tree = args[args.index(flag) + 1]
if tree.endswith("/lycaon"):
    tree = tree[: -len("/lycaon")]
data = json.load(open(tree + "/findings.json"))
json.dump(args, open(tree + "/args-" + args[0] + ".json", "w"))
print(json.dumps(data.get(args[0], [])))
"""

FAKE_LINTER = """#!/usr/bin/env python3
import json, sys
print(json.dumps({"Issues": [{"Text": "save - mode is unused", "Pos": {"Filename": "internal/store/save.go", "Line": 7}}]}))
print("1 issues.")
sys.exit(1)
"""

POLICY = {"reach": {"roots": ["./cmd/..."], "goos": {"darwin": ["linux"], "linux": ["linux"]}, "report": "^x/", "schema": "schema.sql"},
          "vet": {"packages": ["./..."]}, "test_support": ["test$"],
          "den": {"dir": "lycaon-den", "command": [sys.executable, "../fake_knip.py"]}}

# The fake reports what <tree>/knip.json holds, from inside the Den directory.
FAKE_KNIP = """import json, os
print(open(os.path.join(os.path.dirname(os.getcwd()), "knip.json")).read() if os.path.exists("../knip.json") else "{}")
"""


def finding(kind, key, pos="lycaon/internal/store/store.go:3:6"):
    return {"kind": kind, "key": key, "pos": pos, "message": f"{kind} {key}"}


class ArchLintChangesTest(unittest.TestCase):
    def setUp(self):
        self.tmp = Path(tempfile.mkdtemp())
        self.repo = self.tmp / "repo"
        (self.repo / "lycaon" / "internal" / "store").mkdir(parents=True)
        (self.repo / "lycaon-den" / "node_modules").mkdir(parents=True)
        (self.repo / "lycaon-den" / "package.json").write_text("{}")
        (self.repo / "lycaon-den" / "bun.lock").write_text("shared lock")
        (self.repo / "fake_knip.py").write_text(FAKE_KNIP)
        (self.repo / "lycaon" / "internal" / "store" / "store.go").write_text("package store\n")
        (self.repo / "lycaon" / "go.mod").write_text(f"module x\n\ngo {analysis_tools.toolchain().removeprefix('go')}\n")
        self.git("init", "-q", "-b", "main")
        self.write_findings({"reach": [finding("dead-func", "x/store.Old")]})
        self.git("add", "-A")
        self.git("-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "-m", "base")
        self.base = self.git("rev-parse", "HEAD").strip()
        self.binary = self.executable("arch-lint", FAKE_ARCH_LINT)
        self.linter = self.executable("golangci-lint", FAKE_LINTER)
        self.work = self.tmp / "work"
        self.work.mkdir()

    def git(self, *args):
        return subprocess.run(["git", "-C", str(self.repo), *args], check=True, capture_output=True, text=True).stdout

    def executable(self, name, body):
        path = self.tmp / name
        path.write_text(body)
        path.chmod(0o755)
        return path

    def write_findings(self, data):
        (self.repo / "findings.json").write_text(json.dumps(data))

    def test_fails_only_on_findings_the_base_lacks(self):
        self.write_findings({
            "reach": [finding("dead-func", "x/store.Old"), finding("dead-func", "x/store.New")],
            "refs": [finding("unreferenced-script", "scripts/old.sh", "scripts/old.sh")],
        })
        scope = change_report.Scope(self.base, "test base", ["findings.json", "lycaon/internal/store/store.go"])
        header, findings, failed = arch_lint_changes.changes(
            self.repo, scope, POLICY, self.work, self.binary, self.linter)
        self.assertTrue(failed)
        self.assertIn("3 finding(s) at the working tree, 1 at the base", header)
        self.assertEqual([(f.area, f.path, f.line) for f in findings], [
            ("dead-func", "lycaon/internal/store/store.go", 3),
            ("unreferenced-script", "scripts/old.sh", None),
            ("unparam", "lycaon/internal/store/save.go", 7),
        ])
        again = arch_lint_changes.base_checks(self.repo, self.base, self.binary, POLICY, self.work)
        self.assertEqual(list(again), [("dead-func", "x/store.Old")])

    def test_retained_compatibility_fact_is_notice_while_invalid_marker_fails(self):
        self.write_findings({
            "reach": [
                finding("dead-func", "x/store.Old"),
                finding("retained-compatibility-fact", "paintedwolf.hunk_count", "lycaon/config/packs/oar-profile.yaml"),
            ],
        })
        scope = change_report.Scope(self.base, "test base", ["lycaon/config/packs/oar-profile.yaml"])
        _, findings, failed = arch_lint_changes.changes(
            self.repo, scope, POLICY, self.work, self.binary, self.linter)
        self.assertFalse(failed)
        self.assertEqual([(f.level, f.area) for f in findings], [("notice", "retained-compatibility-fact")])

        self.write_findings({
            "reach": [
                finding("dead-func", "x/store.Old"),
                finding("invalid-compatibility-fact", "paintedwolf.fake", "lycaon/config/packs/oar-profile.yaml"),
            ],
        })
        _, findings, failed = arch_lint_changes.changes(
            self.repo, scope, POLICY, self.work, self.binary, self.linter)
        self.assertTrue(failed)
        self.assertEqual([(f.level, f.area) for f in findings], [("error", "invalid-compatibility-fact")])

    def test_check_subprocesses_use_the_module_toolchain_with_modules_off(self):
        toolchain = self.tmp / "module toolchain"
        (toolchain / "bin").mkdir(parents=True)
        self.executable("module toolchain/bin/go", '#!/bin/sh\necho module\n')
        self.executable("go", """#!/bin/sh
if [ "$GO111MODULE" = off ]; then
    echo system
elif [ "$PWD" = "$MODULE" ] && [ "$*" = "env GOROOT" ]; then
    echo resolve >> "$PROBES"
    echo "$TOOLCHAIN"
else
    exit 1
fi
""")
        probes = self.tmp / "probes"
        scope = change_report.Scope(self.base, "test base", ["lycaon/go.mod"])
        env = {"PATH": str(self.tmp) + os.pathsep + os.environ["PATH"], "MODULE": str((self.repo / "lycaon").resolve()),
               "TOOLCHAIN": str(toolchain), "PROBES": str(probes), "GOROOT": str(self.tmp / "old")}

        def check(*args, env=None):
            probe = 'GO111MODULE=off go version && echo "$GOROOT"'
            self.assertEqual(subprocess.check_output(["sh", "-c", probe], text=True).splitlines(),
                             ["module", str(toolchain)])
            self.assertEqual(subprocess.check_output(["sh", "-c", probe], env=env, text=True).splitlines(),
                             ["module", str(toolchain)])
            return "checked", [], False

        with mock.patch.dict(os.environ, env), mock.patch.object(arch_lint_changes, "ROOT", self.repo), \
                mock.patch.object(change_report, "resolve", return_value=scope), mock.patch.object(change_report, "emit"), \
                mock.patch.object(arch_lint_changes, "build"), mock.patch.object(arch_lint_changes, "golangci_lint"), \
                mock.patch.object(arch_lint_changes, "changes", side_effect=check) as run_check:
            self.assertEqual(arch_lint_changes.main([]), 0)
            run_check.assert_called_once()
            self.assertEqual(os.environ["PATH"], env["PATH"])
            self.assertEqual(os.environ["GOROOT"], env["GOROOT"])
        self.assertEqual(probes.read_text().splitlines(), ["resolve"])

    def test_a_change_without_go_runs_only_cross_language_checks(self):
        self.write_findings({
            "reach": [finding("dead-func", "x/store.New")],
            "refs": [finding("unreferenced-script", "scripts/old.sh", "scripts/old.sh")],
        })
        scope = change_report.Scope(self.base, "test base", ["findings.json", "scripts/old.sh"])
        _, findings, failed = arch_lint_changes.changes(self.repo, scope, POLICY, self.work, self.binary, self.linter)
        self.assertTrue(failed)
        self.assertEqual([f.area for f in findings], ["unreferenced-script"])

    def test_changed_go_packages_skip_tests_testdata_and_removed_packages(self):
        self.assertEqual(arch_lint_changes.changed_go_packages(self.repo, [
            "lycaon/internal/store/store.go", "lycaon/internal/store/store_test.go",
            "lycaon/internal/store/testdata/x.go", "lycaon/internal/gone/gone.go", "docs/x.go",
        ]), ["./internal/store"])

    def test_host_packages_skip_packages_the_host_does_not_build(self):
        darwin = self.repo / "lycaon" / "internal" / "mac"
        darwin.mkdir()
        (darwin / "mac.go").write_text("//go:build darwin\n\npackage mac\n")
        dirs = ["./internal/mac", "./internal/store"]
        self.assertEqual(arch_lint_changes.host_packages(self.repo, dirs, "linux"), ["./internal/store"])
        self.assertEqual(arch_lint_changes.host_packages(self.repo, dirs, "darwin"), dirs)
        self.assertEqual(arch_lint_changes.host_packages(self.repo, []), [])

    def test_den_changes_compare_knip_findings_with_the_base(self):
        old_issue = {"file": "src/old.ts", "files": [{"name": "src/old.ts"}]}
        (self.repo / "knip.json").write_text(json.dumps({"issues": [old_issue]}))
        self.git("add", "-A")
        self.git("-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "-m", "knip base")
        base = self.git("rev-parse", "HEAD").strip()
        (self.repo / "knip.json").write_text(json.dumps({
            "issues": [
                old_issue,
                {"file": "src/new.ts", "files": [{"name": "src/new.ts"}], "exports": [], "types": []},
                {"file": "src/a.ts", "files": [], "exports": [{"name": "helper", "line": 3}], "types": [{"name": "Shape"}]},
            ],
        }))
        (self.repo / "lycaon-den" / "knip.json").write_text("{}")
        scope = change_report.Scope(base, "test base", ["knip.json", "lycaon-den/src/a.ts"])
        with mock.patch.object(arch_lint_changes, "ROOT", self.repo):
            _, findings, failed = arch_lint_changes.den_changes(self.repo, scope, POLICY, self.work)
            _, go_findings, _ = arch_lint_changes.changes(self.repo, scope, POLICY, self.work, self.binary, self.linter)
        self.assertTrue(failed)
        self.assertFalse(any(f.area.startswith("unused-") for f in go_findings))
        self.assertEqual(sorted((f.area, f.path, f.line) for f in findings), [
            ("unused-export", "lycaon-den/src/a.ts", 3),
            ("unused-file", "lycaon-den/src/new.ts", None),
            ("unused-type", "lycaon-den/src/a.ts", 0),
        ])

    def test_den_comparison_installs_the_base_lock_and_uses_the_head_analyzer(self):
        lock = self.repo / "lycaon-den" / "bun.lock"
        lock.write_text("base lock")
        analyzer = self.repo / "fake_knip.py"
        analyzer.write_text('raise SystemExit("the base must use the head analyzer")')
        self.git("add", "-A")
        self.git("-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "-m", "base Den toolchain")
        base = self.git("rev-parse", "HEAD").strip()
        lock.write_text("head lock")
        analyzer.write_text(FAKE_KNIP)
        install = self.tmp / "install.json"
        self.executable("bun", """#!/usr/bin/env python3
import json, os, sys
from pathlib import Path

Path(os.environ["TEST_BUN_INSTALL"]).write_text(json.dumps([sys.argv[1:], Path("bun.lock").read_text()]))
""")
        with mock.patch.object(arch_lint_changes, "ROOT", self.repo), mock.patch.dict(os.environ, {
            "PATH": os.pathsep.join((str(self.tmp), os.environ["PATH"])),
            "TEST_BUN_INSTALL": str(install),
        }):
            findings = arch_lint_changes.base_checks(self.repo, base, None, POLICY, self.work, go=False, den=True, refs=False)
        self.assertEqual(findings, {})
        self.assertEqual(json.loads(install.read_text()), [["install", "--frozen-lockfile"], "base lock"])
        self.assertEqual(lock.read_text(), "head lock")

    def test_each_base_is_judged_in_a_private_tree_that_is_removed(self):
        arch_lint_changes.base_checks(self.repo, self.base, self.binary, POLICY, self.work)
        self.write_findings({})
        self.git("add", "-A")
        self.git("-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "-m", "next")
        later = self.git("rev-parse", "HEAD").strip()
        self.assertEqual(arch_lint_changes.base_checks(self.repo, later, self.binary, POLICY, self.work), {})
        self.assertNotIn(str((self.work / "base").resolve()), self.git("worktree", "list"))
        self.assertFalse((self.work / "base").exists())

    def test_reach_receives_the_product_checks_the_policy_names(self):
        product = {**POLICY["reach"], "product": ["./cmd/app"]}
        arch_lint_changes.checks(self.binary, self.repo, {**POLICY, "reach": {**product, "config_fields": True},
                                                          "emitters": {"registry": "r.json"}})
        args = json.loads((self.repo / "args-reach.json").read_text())
        self.assertEqual(json.loads(args[args.index("-emitters") + 1]), {"registry": "r.json"})
        self.assertEqual(args[args.index("-repo") + 1], str(self.repo))
        self.assertEqual(args[args.index("-product") + 1], "./cmd/app")
        self.assertIn("-config-fields", args)
        arch_lint_changes.checks(self.binary, self.repo, {**POLICY, "reach": product})
        args = json.loads((self.repo / "args-reach.json").read_text())
        self.assertNotIn("-emitters", args)
        self.assertNotIn("-config-fields", args)
        arch_lint_changes.checks(self.binary, self.repo, POLICY)
        self.assertNotIn("-product", json.loads((self.repo / "args-reach.json").read_text()))

    def test_reach_receives_the_queried_schemas_the_policy_names(self):
        reach = {**POLICY["reach"], "queried_schemas": ["x/query.ddl", "x/report.ddl"]}
        arch_lint_changes.checks(self.binary, self.repo, {**POLICY, "reach": reach})
        args = json.loads((self.repo / "args-reach.json").read_text())
        self.assertEqual(args[args.index("-queried") + 1], "x/query.ddl,x/report.ddl")

    def test_vet_receives_the_identity_fields_the_policy_names(self):
        vet = {"packages": ["./..."], "identity": {"fields": ["x/p.Ref.ID", "x/q.Path.RootID"], "owner": "x/p"}}
        self.assertEqual(arch_lint_changes.identity_flags(vet),
                         ["-identity-fields", "x/p.Ref.ID,x/q.Path.RootID", "-identity-owner", "x/p"])
        self.assertEqual(arch_lint_changes.identity_flags({"packages": ["./..."]}), [])

    def test_target_platforms_follow_the_host(self):
        reach = {"goos": {"darwin": ["darwin", "linux"], "linux": ["linux"]}}
        self.assertEqual(arch_lint_changes.target_goos(reach, "darwin"), ["darwin", "linux"])
        self.assertEqual(arch_lint_changes.target_goos(reach, "linux"), ["linux"])
        self.assertEqual(arch_lint_changes.unloaded_goos(reach, "darwin"), [])
        self.assertEqual(arch_lint_changes.unloaded_goos(reach, "linux"), ["darwin"])
        with self.assertRaises(RuntimeError):
            arch_lint_changes.target_goos(reach, "win32")

    def test_all_lists_every_finding_without_failing(self):
        with mock.patch.object(arch_lint_changes, "ROOT", self.repo):
            header, findings, failed = arch_lint_changes.everything(self.repo, POLICY, self.binary)
        self.assertFalse(failed)
        self.assertEqual(header, "every finding at the working tree: dead-func 1")
        self.assertEqual([f.level for f in findings], ["notice"])

    def test_a_failing_tool_stops_the_check(self):
        broken = self.executable("broken", "#!/bin/sh\necho boom >&2\nexit 2\n")
        with self.assertRaisesRegex(RuntimeError, "boom"):
            arch_lint_changes.checks(broken, self.repo, POLICY)
        with self.assertRaisesRegex(RuntimeError, "golangci-lint"):
            arch_lint_changes.unparam(self.repo, self.base, broken, ["./internal/store"])
        self.assertEqual(arch_lint_changes.unparam(self.repo, self.base, broken, []), [])

    def test_a_tool_that_ends_without_a_message_reports_its_status_or_signal(self):
        for ending, reported in (("exit 3", "exit status 3"), ("kill -KILL $$", "killed by signal 9")):
            body = f"#!/bin/sh\n{ending}\n"
            silent = self.executable("silent", body)
            den = {**POLICY, "den": {"dir": "lycaon-den", "command": ["/bin/sh", "../silent-knip"]}}
            (self.repo / "silent-knip").write_text(body)
            path = self.tmp / "path"
            path.mkdir(exist_ok=True)
            (path / "go").unlink(missing_ok=True)
            (path / "go").symlink_to(silent)
            tools = {
                "arch-lint": lambda: arch_lint_changes.checks(silent, self.repo, POLICY, go=False),
                "golangci-lint": lambda: arch_lint_changes.unparam(self.repo, self.base, silent, ["./internal/store"]),
                "knip": lambda: arch_lint_changes.knip(self.repo, den),
                "go list": lambda: arch_lint_changes.host_packages(self.repo, ["./internal/store"], env=dict(os.environ)),
            }
            for tool, check in tools.items():
                with self.subTest(tool=tool, ending=ending), \
                        mock.patch.object(arch_lint_changes, "ROOT", self.repo), \
                        mock.patch.dict(os.environ, {"PATH": f"{path}{os.pathsep}{os.environ['PATH']}"} if tool == "go list" else {}):
                    with self.assertRaisesRegex(RuntimeError, reported):
                        check()

    def test_den_check_passes_a_change_outside_den(self):
        scope = change_report.Scope(self.base, "test base", ["lycaon/internal/store/store.go"])
        header, findings, failed = arch_lint_changes.den_changes(self.repo, scope, POLICY, self.work)
        self.assertEqual((findings, failed), ([], False))
        self.assertIn("no Den change", header)

    def test_main_measures_against_the_change_base(self):
        self.write_findings({"reach": [finding("dead-func", "x/store.Old"), finding("dead-func", "x/store.New")]})
        (self.repo / "lycaon" / "internal" / "store" / "store.go").write_text("package store\n\nfunc New() {}\n")
        with mock.patch.object(arch_lint_changes, "ROOT", self.repo), \
                mock.patch.object(arch_lint_changes, "build", return_value=self.binary), \
                mock.patch.object(arch_lint_changes, "golangci_lint", return_value=self.linter), \
                mock.patch.dict(os.environ, {"PW_CHANGE_BASE": self.base}), \
                mock.patch("sys.stdout"):
            policy = self.tmp / "policy.json"
            policy.write_text(json.dumps(POLICY))
            with mock.patch.object(arch_lint_changes, "POLICY", policy):
                self.assertEqual(arch_lint_changes.main([]), 1)
                self.assertEqual(arch_lint_changes.main(["--den"]), 0)
                self.assertEqual(arch_lint_changes.main(["--all"]), 0)

    def test_go_checks_and_unparam_scope_cgo_cflags_per_tree(self):
        probe_arch = self.executable("probe-arch-lint", """#!/usr/bin/env python3
import json, os, sys
args = sys.argv[1:]
if args[0] in ("reach", "vet"):
    go_dir = args[args.index("-dir") + 1]
    with open(os.path.join(go_dir, f"cgo-{args[0]}.txt"), "w") as out:
        out.write(os.environ.get("CGO_CFLAGS", ""))
print("[]")
""")
        probe_linter = self.executable("probe-linter", """#!/usr/bin/env python3
import os
with open("cgo-unparam.txt", "w") as out:
    out.write(os.environ.get("CGO_CFLAGS", ""))
print("{}")
""")
        arch_lint_changes.checks(probe_arch, self.repo, POLICY, go=True, den=False, refs=False)
        arch_lint_changes.unparam(self.repo, self.base, probe_linter, ["./internal/store"])
        reach_cflags = (self.repo / "lycaon" / "cgo-reach.txt").read_text()
        vet_cflags = (self.repo / "lycaon" / "cgo-vet.txt").read_text()
        unparam_cflags = (self.repo / "lycaon" / "cgo-unparam.txt").read_text()
        self.assertIn("-DPW_GO_ANALYSIS_DIR=", reach_cflags)
        self.assertEqual(reach_cflags, vet_cflags)
        self.assertEqual(reach_cflags, unparam_cflags)

        seen_base = []
        real_run = arch_lint_changes.run

        def capture_base(args, cwd=None, env=None):
            if args and str(args[0]) == str(probe_arch) and args[1] == "reach":
                seen_base.append(env["CGO_CFLAGS"])
            return real_run(args, cwd=cwd, env=env)

        with mock.patch.object(arch_lint_changes, "run", side_effect=capture_base):
            arch_lint_changes.base_checks(self.repo, self.base, probe_arch, POLICY, self.work, go=True, den=False, refs=False)
        self.assertEqual(len(seen_base), 1)
        self.assertIn("-DPW_GO_ANALYSIS_DIR=", seen_base[0])
        self.assertNotEqual(seen_base[0], reach_cflags)

    def test_main_needs_a_base(self):
        with mock.patch.object(arch_lint_changes, "build", return_value=self.binary), \
                mock.patch.object(change_report, "resolve", return_value=None):
            with self.assertRaisesRegex(RuntimeError, "PW_CHANGE_BASE"):
                arch_lint_changes.main([])

    def test_build_and_checks_propagate_resolved_toolchain_and_preserve_errors(self):
        target_bin = self.tmp / "pinned-go" / "bin"
        target_bin.mkdir(parents=True)
        target_go = target_bin / "go"
        target_go.write_text(f"#!{sys.executable}\nprint('pinned-go-ok')\n")
        target_go.chmod(0o755)
        resolved_env = {
            **os.environ,
            "GOTOOLCHAIN": analysis_tools.toolchain(self.repo),
            "PATH": os.pathsep.join([str(target_bin), os.environ.get("PATH", "")]),
        }
        probe = self.executable(
            "probe-arch-lint",
            f"#!{sys.executable}\n"
            "import json, os, shutil, sys\n"
            "if sys.argv[1] in ('reach', 'vet'):\n"
            "    found = shutil.which('go')\n"
            f"    if not found or os.path.realpath(found) != os.path.realpath({str(target_go)!r}):\n"
            "        print('wrong go: ' + str(found), file=sys.stderr)\n"
            "        sys.exit(2)\n"
            f"    if os.environ.get('GOTOOLCHAIN') != {resolved_env['GOTOOLCHAIN']!r}:\n"
            "        print('wrong GOTOOLCHAIN', file=sys.stderr)\n"
            "        sys.exit(2)\n"
            "print('[]')\n",
        )
        with mock.patch.object(analysis_tools, "toolchain_env", return_value=resolved_env):
            self.assertEqual(arch_lint_changes.checks(probe, self.repo, POLICY, go=True, refs=True), {})

        failing = self.executable(
            "failing-arch-lint",
            f"#!{sys.executable}\nimport sys\nprint('analyzer boom', file=sys.stderr)\nsys.exit(2)\n",
        )
        with mock.patch.object(analysis_tools, "toolchain_env", return_value=resolved_env):
            with self.assertRaisesRegex(RuntimeError, "analyzer boom"):
                arch_lint_changes.checks(failing, self.repo, POLICY, go=True, refs=False)


if __name__ == "__main__":
    unittest.main()
