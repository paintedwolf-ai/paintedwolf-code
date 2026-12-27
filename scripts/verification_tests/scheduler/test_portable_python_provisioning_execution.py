"""Tests for single-declaration Portable Python runtime provisioning across ./task and CI."""

import json
import os
from pathlib import Path
import shutil
import stat
import subprocess
import tempfile
import unittest

import verification_plan as planning
from ci_policy import hosted_plan

ROOT = Path(__file__).resolve().parents[3]
SCRIPTS = ROOT / "scripts"


class PortablePythonPlanEquivalenceTests(unittest.TestCase):
    def test_single_declaration_drives_managed_digest_command_across_modes_and_packages(self):
        cases = [
            # Full / integration selections that reach Portable Python packages require the wrapper.
            ("test:full", [], ["./..."], True),
            ("test:full", ["./internal/portablepython"], ["./internal/portablepython"], True),
            ("test:full", ["./internal/portablepython"], ["github.com/lycaon/lycaon/internal/portablepython"], True),
            ("test:integration", [], ["./internal/..."], True),
            ("test:integration", ["./internal/toolhost"], ["github.com/lycaon/lycaon/internal/toolhost"], True),
            ("test:race", [], ["./..."], True),
            ("test:digest", ["-short=false", "-tags=integration", "./internal/portablepython"],
             ["github.com/lycaon/lycaon/internal/portablepython"], True),
            ("test:digest", ["-short=false", "./internal/pythonruntime"],
             ["github.com/lycaon/lycaon/internal/pythonruntime"], True),
            ("test:digest", ["-tags=integration", "./test/contract/invariants/..."],
             ["github.com/lycaon/lycaon/test/contract/invariants/promptrender"], True),
            ("test:digest", ["-short=false", "-tags=integration", "./test/wiring/commands"],
             ["github.com/lycaon/lycaon/test/wiring/commands"], True),
            # Short runs and unrelated packages stay light without provisioning Portable Python.
            ("test:short", [], ["./..."], False),
            ("test:digest", ["./internal/portablepython"],
             ["github.com/lycaon/lycaon/internal/portablepython"], False),
            ("test:digest", ["-short=false", "-short=true", "./internal/portablepython"],
             ["github.com/lycaon/lycaon/internal/portablepython"], False),
            ("test:digest", ["-short=false", "-tags=integration", "./internal/sourcegraph/graph"],
             ["github.com/lycaon/lycaon/internal/sourcegraph/graph"], False),
            ("test:full", ["./internal/sourcegraph/graph"],
             ["github.com/lycaon/lycaon/internal/sourcegraph/graph"], False),
            ("test:integration", ["./internal/sourcegraph/graph"],
             ["github.com/lycaon/lycaon/internal/sourcegraph/graph"], False),
        ]
        for target, cli, packages, expected in cases:
            with self.subTest(target=target, cli=cli, packages=packages):
                stage = planning.expand([target], cli)[0]
                self.assertEqual(planning.stage_needs_portable_python(stage, packages), expected)
                command = planning.digest_command(stage, packages)
                self.assertEqual("scripts/with-portable-python.sh" in command, expected)

    def test_ci_provisioned_matches_managed_task_decisions(self):
        lanes = hosted_plan.lanes()
        # Unscoped behavior (test:full) and race (test:race) and ready-tests (test:integration:changes) need Python.
        self.assertTrue(hosted_plan.provisioned(lanes["behavior"], "check")["portable_python"])
        self.assertTrue(hosted_plan.provisioned(lanes["race"], "nightly")["portable_python"])
        self.assertTrue(hosted_plan.provisioned(lanes["ready-tests"], "fast")["portable_python"])
        # Scoped affected/changed packages match the exact same package-mode declaration as ./task.
        self.assertTrue(
            hosted_plan.provisioned(lanes["behavior"], "integration", packages=["./internal/portablepython"])["portable_python"]
        )
        self.assertFalse(
            hosted_plan.provisioned(lanes["behavior"], "integration", packages=["./internal/sourcegraph/graph"])["portable_python"]
        )
        self.assertTrue(
            hosted_plan.provisioned(lanes["race-changes"], "integration", packages=["./internal/toolhost"])["portable_python"]
        )
        self.assertFalse(
            hosted_plan.provisioned(lanes["race-changes"], "integration", packages=["./internal/sourcegraph/graph"])["portable_python"]
        )
        # Unrelated lanes stay light.
        self.assertFalse(hosted_plan.provisioned(lanes["build"], "check")["portable_python"])
        self.assertFalse(hosted_plan.provisioned(lanes["ready-lint"], "fast")["portable_python"])

    def test_valid_input_declarations_rejects_invalid_package_modes(self):
        for bad in (
            {"portable_python": {"targets": {"test:full": []}, "package_modes": ["full"]}},
            {"portable_python": {"packages": ["./internal/portablepython"], "package_modes": []}},
            {"portable_python": {"packages": ["./internal/portablepython"], "package_modes": ["unknown"]}},
        ):
            with self.subTest(bad=bad), self.assertRaises(ValueError):
                planning.valid_input_declarations("provision", bad)


class WithPortablePythonWrapperTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="pw-with-py-")
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.scripts = self.root / "scripts"
        self.py_scripts = self.scripts / "portable-python"
        self.py_scripts.mkdir(parents=True)
        (self.root / "lycaon/config/runtime/portable-python").mkdir(parents=True)
        (self.root / "lycaon/config/runtime/portable-python/bundled-manifest.yaml").write_text("version: fixture\n")
        shutil.copy2(SCRIPTS / "with-portable-python.sh", self.scripts / "with-portable-python.sh")
        (self.scripts / "with-portable-python.sh").chmod(0o755)
        self.fake_bin = self.root / "bin"
        self.fake_bin.mkdir()
        self.stage_count = self.root / "stage-count.txt"
        self.result_file = self.root / "result.json"
        self._write_executable(
            self.scripts / "test-execution.py",
            "#!/usr/bin/env python3\nimport sys\nsys.exit(0 if sys.argv[1:] == ['holding'] else 1)\n",
        )
        self._write_executable(
            self.scripts / "artifact-paths.sh",
            f"PW_BUILD_DIR={self.root / 'build'}\n",
        )
        self._write_executable(
            self.py_scripts / "stage-bundled.sh",
            "#!/usr/bin/env bash\nset -euo pipefail\n"
            'if [[ "${FIXTURE_STAGE_FAIL:-}" == "1" ]]; then echo "stage failed" >&2; exit 43; fi\n'
            'ROOT_ARG=""\n'
            'while [[ $# -gt 0 ]]; do\n'
            '  case "$1" in --root) ROOT_ARG="$2"; shift 2 ;; *) shift ;; esac\n'
            'done\n'
            'mkdir -p "${ROOT_ARG}/portable-python/image" "${ROOT_ARG}/portable-python/engine"\n'
            'printf "staged\\n" > "${ROOT_ARG}/portable-python/image/manifest.json"\n'
            'printf "staged\\n" > "${ROOT_ARG}/portable-python/engine/lib.so"\n'
            f'printf "1\\n" >> "{self.stage_count}"\n',
        )
        self._write_executable(
            self.fake_bin / "go",
            "#!/usr/bin/env bash\nset -euo pipefail\n"
            'if [[ "${FIXTURE_VERIFY_FAIL:-}" == "1" ]]; then exit 44; fi\n'
            'ROOT_ARG=""\n'
            'while [[ $# -gt 0 ]]; do\n'
            '  case "$1" in -root) ROOT_ARG="$2"; shift 2 ;; *) shift ;; esac\n'
            'done\n'
            '[[ -f "${ROOT_ARG}/portable-python/image/manifest.json" && -f "${ROOT_ARG}/portable-python/engine/lib.so" ]]\n',
        )
        self._write_executable(
            self.root / "record.py",
            "#!/usr/bin/env python3\nimport json, os, pathlib, sys\n"
            f"pathlib.Path({str(self.result_file)!r}).write_text(json.dumps({{\n"
            "  'image': os.environ.get('PW_PORTABLE_PYTHON_IMAGE_DIR', ''),\n"
            "  'engine': os.environ.get('PW_PORTABLE_PYTHON_ENGINE_DIR', ''),\n"
            "  'args': sys.argv[1:],\n"
            "}))\n",
        )
        self.env = {
            **os.environ,
            "PATH": f"{self.fake_bin}:{os.environ.get('PATH', '')}",
        }
        self.env.pop("PW_PORTABLE_PYTHON_IMAGE_DIR", None)
        self.env.pop("PW_PORTABLE_PYTHON_ENGINE_DIR", None)
        self.env.pop("PW_PORTABLE_PYTHON_STAGE_ROOT", None)
        self.env.pop("PW_PORTABLE_PYTHON_ENGINE_MANIFEST", None)

    def _write_executable(self, path: Path, content: str):
        path.write_text(content)
        path.chmod(path.stat().st_mode | stat.S_IXUSR | stat.S_IXGRP | stat.S_IXOTH)

    def run_wrapper(self, extra_env=None):
        env = {**self.env, **(extra_env or {})}
        return subprocess.run(
            ["bash", str(self.scripts / "with-portable-python.sh"), "--",
             "python3", str(self.root / "record.py"), "ok"],
            cwd=self.root,
            env=env,
            capture_output=True,
            text=True,
        )

    def test_clean_stage_then_warm_reuse_stages_only_once(self):
        first = self.run_wrapper()
        self.assertEqual(first.returncode, 0, first.stdout + first.stderr)
        rec1 = json.loads(self.result_file.read_text())
        self.assertTrue(rec1["image"].endswith("/portable-python/image"))
        self.assertTrue(rec1["engine"].endswith("/portable-python/engine"))
        self.assertEqual(self.stage_count.read_text().splitlines(), ["1"])

        self.result_file.unlink()
        second = self.run_wrapper()
        self.assertEqual(second.returncode, 0, second.stdout + second.stderr)
        rec2 = json.loads(self.result_file.read_text())
        self.assertEqual(rec2["image"], rec1["image"])
        self.assertEqual(rec2["engine"], rec1["engine"])
        self.assertEqual(self.stage_count.read_text().splitlines(), ["1"])

    def test_missing_or_unverifiable_runtime_fails_closed_before_running_tests(self):
        res = self.run_wrapper({"FIXTURE_STAGE_FAIL": "1"})
        self.assertNotEqual(res.returncode, 0)
        self.assertFalse(self.result_file.exists())

        res_partial = self.run_wrapper({"PW_PORTABLE_PYTHON_IMAGE_DIR": str(self.root / "missing")})
        self.assertNotEqual(res_partial.returncode, 0)
        self.assertFalse(self.result_file.exists())

        supplied = self.root / "supplied"
        (supplied / "portable-python/image").mkdir(parents=True)
        (supplied / "portable-python/engine").mkdir(parents=True)
        res_bad = self.run_wrapper({
            "PW_PORTABLE_PYTHON_IMAGE_DIR": str(supplied / "portable-python/image"),
            "PW_PORTABLE_PYTHON_ENGINE_DIR": str(supplied / "portable-python/engine"),
        })
        self.assertNotEqual(res_bad.returncode, 0)
        self.assertFalse(self.result_file.exists())

    def test_caller_supplied_verified_bundle_reuses_without_staging(self):
        supplied = self.root / "ci-staged"
        (supplied / "portable-python/image").mkdir(parents=True)
        (supplied / "portable-python/engine").mkdir(parents=True)
        (supplied / "portable-python/image/manifest.json").write_text("ok\n")
        (supplied / "portable-python/engine/lib.so").write_text("ok\n")
        res = self.run_wrapper({
            "PW_PORTABLE_PYTHON_IMAGE_DIR": str(supplied / "portable-python/image"),
            "PW_PORTABLE_PYTHON_ENGINE_DIR": str(supplied / "portable-python/engine"),
        })
        self.assertEqual(res.returncode, 0, res.stdout + res.stderr)
        self.assertFalse(self.stage_count.exists())
        rec = json.loads(self.result_file.read_text())
        self.assertEqual(rec["image"], str(supplied / "portable-python/image"))
        self.assertEqual(rec["engine"], str(supplied / "portable-python/engine"))


if __name__ == "__main__":
    unittest.main()
