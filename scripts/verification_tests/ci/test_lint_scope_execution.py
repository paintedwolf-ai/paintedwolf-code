import json
import os
from pathlib import Path
import shlex
import shutil
import subprocess
import tempfile
import unittest
from unittest.mock import patch

import analysis_tools
from ci_policy import lint_scope
from verification_resources import bounded_environment


_CGO_MODULE_GO_MOD = "module example.com/cgolint\n\ngo 1.27.5\n"
_CGO_LINT_CONFIG = (
    'version: "2"\n'
    "run:\n"
    "  timeout: 0\n"
    "  tests: true\n"
    "formatters:\n"
    "  enable:\n"
    "    - gofmt\n"
    "linters:\n"
    "  default: none\n"
    "  enable:\n"
    "    - govet\n"
)
_CGO_CLEAN_SOURCE = (
    "package pkg\n\n"
    "/*\n"
    "static int answer(void) { return 42; }\n"
    "*/\n"
    'import "C"\n\n'
    "func Answer() int {\n"
    "\treturn int(C.answer())\n"
    "}\n"
)
_CGO_UNFORMATTED_LINE = 9
_CGO_UNFORMATTED_SOURCE = _CGO_CLEAN_SOURCE.replace("\treturn int(C.answer())\n", "\treturn   int(C.answer())\n")


def _write_cgo_slot(slot_dir: Path) -> Path:
    module_dir = slot_dir / "lycaon"
    pkg_dir = module_dir / "pkg"
    pkg_dir.mkdir(parents=True)
    (module_dir / "go.mod").write_text(_CGO_MODULE_GO_MOD, encoding="utf-8")
    (module_dir / ".golangci.yml").write_text(_CGO_LINT_CONFIG, encoding="utf-8")
    (pkg_dir / "cgo_sample.go").write_text(_CGO_CLEAN_SOURCE, encoding="utf-8")
    return module_dir


def _compiled_cgo_files(module_dir: Path, env: dict[str, str]) -> list[str]:
    listed = subprocess.run(
        ["go", "list", "-compiled", "-json", "./pkg"],
        cwd=module_dir,
        env=env,
        capture_output=True,
        text=True,
        check=True,
    )
    info = json.loads(listed.stdout)
    files = info.get("CompiledGoFiles", [])
    if not files:
        raise AssertionError(f"go list -compiled returned no CompiledGoFiles for {module_dir}")
    return files


def _run_golangci_json(golangci: Path, module_dir: Path, env: dict[str, str]) -> subprocess.CompletedProcess[str]:
    return subprocess.run(
        [
            str(golangci),
            "run",
            "--concurrency=1",
            "--show-stats=false",
            "--output.json.path=stdout",
            "--config",
            str(module_dir / ".golangci.yml"),
            "./pkg",
        ],
        cwd=module_dir,
        env=env,
        capture_output=True,
        text=True,
        check=False,
    )


class LintScopeTests(unittest.TestCase):
    @patch.dict(os.environ, PW_TEST_WORKERS="6")
    def test_explicit_scope_reaches_analysis_without_appending_the_whole_module(self):
        commands = lint_scope.commands('full', '/tool/golangci-lint',
                                       ['--scope', './internal/launchguard', '--show-stats'])
        self.assertEqual(commands, [['/tool/golangci-lint', 'run', '--concurrency=2', '--show-stats', './internal/launchguard']])

    def test_analysis_uses_the_grant_without_widening_go_list(self):
        for workers, width in [(1, 1), (5, 1), (6, 2), (7, 5), (8, 7), (12, 12)]:
            env = dict(
                PW_TEST_WORKERS=str(workers),
                GOFLAGS=f'-trimpath -tags=cgotest -p={workers}',
                GOMAXPROCS='1',
            )
            with self.subTest(workers=workers), patch.dict(os.environ, env), \
                    patch.object(lint_scope.subprocess, 'call', return_value=0) as run:
                self.assertEqual(lint_scope.main(['full', 'lint', '--verbose']), 0)
                run.assert_called_once()
                args, kwargs = run.call_args
                self.assertEqual(args, (['lint', 'run', f'--concurrency={width}', '--verbose', './...'],))
                self.assertEqual(kwargs['cwd'], lint_scope.ROOT / 'lycaon')
                self.assertEqual(shlex.split(kwargs['env']['GOFLAGS']), ['-tags=cgotest', f'-p={workers}'])
                self.assertEqual(kwargs['env']['PW_TEST_WORKERS'], str(workers))
                self.assertEqual(kwargs['env']['GOMAXPROCS'], '1')
                self.assertEqual({key: os.environ[key] for key in env}, env)

    @patch.dict(os.environ, PW_TEST_WORKERS='6')
    def test_explicit_concurrency_can_narrow_analysis(self):
        for flags, width in [(['-j', '1'], 1), (['--concurrency=4'], 2), (['-j3'], 2), (['-j0'], 2)]:
            with self.subTest(flags=flags):
                self.assertEqual(lint_scope.commands('full', 'lint', flags),
                                 [['lint', 'run', f'--concurrency={width}', './...']])
        with self.assertRaises(ValueError):
            lint_scope.commands('full', 'lint', ['-j', '-1'])

    def test_default_and_fast_modes_keep_their_original_obligations(self):
        commands = lint_scope.commands('fast', 'golangci-lint', ['--show-stats'])
        self.assertEqual(commands, [
            ['golangci-lint', 'run', '--enable-only', 'govet', '--show-stats', './...'],
            ['golangci-lint', 'run', '--fast-only', '--show-stats', './...'],
        ])
        for scope in ('../outside', './internal/no_such_package'):
            with self.assertRaises(ValueError):
                lint_scope.commands('full', 'golangci-lint', ['--scope', scope])

    def test_first_failure_stops_later_checks_and_preserves_the_exit_code(self):
        with patch.object(lint_scope.subprocess, 'call', side_effect=[0, 1]) as run:
            self.assertEqual(lint_scope.main(['fast', 'golangci-lint', '--scope', './internal/launchguard']), 1)
            self.assertEqual(run.call_count, 2)

    def test_prepared_fails_closed_without_downloading_when_tool_is_missing(self):
        with tempfile.TemporaryDirectory(prefix="pw-empty-tools-") as tmp:
            with patch.object(analysis_tools, "run_go") as run_go:
                with self.assertRaises(ValueError):
                    analysis_tools.prepared("golangci-lint", directory=Path(tmp))
                run_go.assert_not_called()

    def test_cgo_lint_across_disposable_checkouts_preserves_build_trimpath_and_diagnostics(self):
        golangci = analysis_tools.prepared("golangci-lint")
        toolchain = analysis_tools.toolchain()
        with tempfile.TemporaryDirectory(prefix="pw-lint-cgo-trimpath-") as tmp:
            root = Path(tmp)
            gocache = root / "gocache"
            gocache.mkdir()
            goenv = root / "go.env"
            goenv.write_text("GOFLAGS=-trimpath\n", encoding="utf-8")
            lint_cache_b = root / "lint-cache-b"
            lint_cache_explicit = root / "lint-cache-explicit"
            lint_cache_diag = root / "lint-cache-diag"
            for cache in (lint_cache_b, lint_cache_explicit, lint_cache_diag):
                cache.mkdir()

            slot_a = root / "slotA"
            slot_b = root / "slotB"
            mod_a = _write_cgo_slot(slot_a)
            mod_b = _write_cgo_slot(slot_b)

            base_env = {k: v for k, v in os.environ.items() if k != "PW_TEST_WORKERS"}
            build_env = {
                **bounded_environment({**base_env, "GOFLAGS": "-tags=cgotest -ldflags='-s -w'"}, 2),
                "GOTOOLCHAIN": toolchain,
                "GOCACHE": str(gocache),
                "GOENV": str(goenv),
                "CGO_ENABLED": "1",
                "GOWORK": "off",
            }
            build_flags = shlex.split(build_env["GOFLAGS"])
            self.assertIn("-trimpath", build_flags)
            self.assertIn("-tags=cgotest", build_flags)
            self.assertIn("-ldflags=-s -w", build_flags)

            # Ordinary build in slotA populates the shared private GOCACHE with -trimpath,
            # and slotB reuses the same compiled cache entries under -trimpath.
            subprocess.run(["go", "build", "./pkg"], cwd=mod_a, env=build_env, check=True)
            compiled_a = _compiled_cgo_files(mod_a, build_env)
            compiled_b_trimpath = _compiled_cgo_files(mod_b, build_env)
            self.assertEqual(compiled_a, compiled_b_trimpath)

            # Delete slotA, then verify ordinary -trimpath build in slotB still succeeds.
            shutil.rmtree(slot_a)
            subprocess.run(["go", "build", "./pkg"], cwd=mod_b, env=build_env, check=True)

            # Scoped lint environment removes only -trimpath while preserving all other inherited GOFLAGS.
            expected_kept = [tok for tok in build_flags if tok != "-trimpath"]
            lint_env = lint_scope.lint_environment({**build_env, "GOLANGCI_LINT_CACHE": str(lint_cache_b)})
            self.assertEqual(shlex.split(lint_env["GOFLAGS"]), expected_kept)

            clean_run = _run_golangci_json(golangci, mod_b, lint_env)
            self.assertEqual(clean_run.returncode, 0, f"stdout:\n{clean_run.stdout}\nstderr:\n{clean_run.stderr}")
            clean_report = json.loads(clean_run.stdout)
            self.assertEqual(clean_report.get("Issues") or [], [])

            # Inherited explicit -trimpath=true alone must disable trimpath without reactivating
            # the persistent GOENV GOFLAGS=-trimpath default.
            explicit_trim_env = lint_scope.lint_environment({
                **build_env,
                "GOFLAGS": "-trimpath=true",
                "GOLANGCI_LINT_CACHE": str(lint_cache_explicit),
            })
            self.assertEqual(explicit_trim_env["GOFLAGS"], "-trimpath=false")
            effective_goflags = subprocess.run(
                ["go", "env", "GOFLAGS"],
                cwd=mod_b,
                env=explicit_trim_env,
                capture_output=True,
                text=True,
                check=True,
            ).stdout.strip()
            self.assertEqual(effective_goflags, "-trimpath=false")
            explicit_run = _run_golangci_json(golangci, mod_b, explicit_trim_env)
            self.assertEqual(explicit_run.returncode, 0, f"stdout:\n{explicit_run.stdout}\nstderr:\n{explicit_run.stderr}")

            # Introducing a real formatting issue in slotB yields exit status 1 and a structured
            # diagnostic naming gofmt at slotB's exact current file and line (not a tool error).
            (mod_b / "pkg" / "cgo_sample.go").write_text(_CGO_UNFORMATTED_SOURCE, encoding="utf-8")
            diag_env = lint_scope.lint_environment({**build_env, "GOLANGCI_LINT_CACHE": str(lint_cache_diag)})
            diag_run = _run_golangci_json(golangci, mod_b, diag_env)
            self.assertEqual(diag_run.returncode, 1, f"expected issue exit 1, got {diag_run.returncode}\nstdout:\n{diag_run.stdout}\nstderr:\n{diag_run.stderr}")
            report = json.loads(diag_run.stdout)
            issues = report.get("Issues") or []
            self.assertEqual(len(issues), 1, f"expected 1 structured issue, got {issues}")
            issue = issues[0]
            self.assertEqual(issue["FromLinter"], "gofmt")
            self.assertEqual(issue["Pos"]["Filename"], "pkg/cgo_sample.go")
            self.assertEqual(issue["Pos"]["Line"], _CGO_UNFORMATTED_LINE)
