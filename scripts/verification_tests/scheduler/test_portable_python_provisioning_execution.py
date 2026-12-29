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
            ("test:full", ["./internal/portablepython/"], ["./internal/portablepython/"], True),
            ("test:full", ["./internal/portablepython"], ["github.com/lycaon/lycaon/internal/portablepython"], True),
            ("test:integration", [], ["./internal/..."], True),
            ("test:integration", ["./internal/toolhost"], ["github.com/lycaon/lycaon/internal/toolhost"], True),
            ("test:race", [], ["./..."], True),
            ("test:digest", ["-short=false", "-tags=integration", "./internal/portablepython"],
             ["github.com/lycaon/lycaon/internal/portablepython"], True),
            ("test:digest", ["-short=false", "-tags=integration", "./internal/portablepython/"],
             ["./internal/portablepython/"], True),
            ("test:digest", ["-short=false", "./internal/pythonruntime"],
             ["github.com/lycaon/lycaon/internal/pythonruntime"], True),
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
                self.assertEqual("scripts/portable-python/with-portable-python.sh" in command, expected)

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
        shutil.copy2(SCRIPTS / "portable-python/with-portable-python.sh", self.py_scripts / "with-portable-python.sh")
        shutil.copy2(SCRIPTS / "portable-python/with_portable_python.py", self.py_scripts / "with_portable_python.py")
        shutil.copy2(SCRIPTS / "artifact_paths.py", self.scripts / "artifact_paths.py")
        (self.py_scripts / "with-portable-python.sh").chmod(0o755)
        self.fake_bin = self.root / "bin"
        self.fake_bin.mkdir()
        self.stage_count = self.root / "stage-count.txt"
        self.result_file = self.root / "result.json"
        self._write_executable(
            self.scripts / "test-execution.py",
            "#!/usr/bin/env python3\nimport sys\nsys.exit(0 if sys.argv[1:] == ['holding'] else 1)\n",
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
            'IMG_ARG=""; ENG_ARG=""\n'
            'while [[ $# -gt 0 ]]; do\n'
            '  case "$1" in -image-dir) IMG_ARG="$2"; shift 2 ;; -engine-dir) ENG_ARG="$2"; shift 2 ;; *) shift ;; esac\n'
            'done\n'
            '[[ -n "${IMG_ARG}" && -n "${ENG_ARG}" && -f "${IMG_ARG}/manifest.json" && -f "${ENG_ARG}/lib.so" ]]\n',
        )
        self._write_executable(
            self.root / "record.py",
            "#!/usr/bin/env python3\nimport fcntl, json, os, pathlib, sys\n"
            "consumer_cwd = os.environ.get('FIXTURE_CONSUMER_CWD', '')\n"
            "if consumer_cwd:\n"
            "  os.chdir(consumer_cwd)\n"
            "lock_held = False\n"
            "lock_file = os.environ.get('FIXTURE_CHECK_LOCK', '')\n"
            "if lock_file:\n"
            "  fd = os.open(lock_file, os.O_RDWR)\n"
            "  try:\n"
            "    fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)\n"
            "  except BlockingIOError:\n"
            "    lock_held = True\n"
            "  finally:\n"
            "    os.close(fd)\n"
            "manifest_env = os.environ.get('PW_PORTABLE_PYTHON_ENGINE_MANIFEST', '')\n"
            "manifest_readable = bool(manifest_env and pathlib.Path(manifest_env).is_file())\n"
            f"pathlib.Path({str(self.result_file)!r}).write_text(json.dumps({{\n"
            "  'image': os.environ.get('PW_PORTABLE_PYTHON_IMAGE_DIR', ''),\n"
            "  'engine': os.environ.get('PW_PORTABLE_PYTHON_ENGINE_DIR', ''),\n"
            "  'manifest': manifest_env,\n"
            "  'manifest_readable': manifest_readable,\n"
            "  'lock_held': lock_held,\n"
            "  'args': sys.argv[1:],\n"
            "}))\n",
        )
        self.env = {
            **os.environ,
            "PATH": f"{self.fake_bin}:{os.environ.get('PATH', '')}",
            "PW_BUILD_DIR": str(self.root / "build"),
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
            ["bash", str(self.py_scripts / "with-portable-python.sh"), "--",
             "python3", str(self.root / "record.py"), "ok"],
            cwd=self.root,
            env=env,
            capture_output=True,
            text=True,
        )

    def test_clean_stage_then_warm_reuse_stages_only_once_and_holds_shared_lock(self):
        stage_root = self.root / "custom-stage"
        lock_file = self.root / "custom-stage.lock"
        first = self.run_wrapper({
            "PW_PORTABLE_PYTHON_STAGE_ROOT": str(stage_root),
            "FIXTURE_CHECK_LOCK": str(lock_file),
        })
        self.assertEqual(first.returncode, 0, first.stdout + first.stderr)
        rec1 = json.loads(self.result_file.read_text())
        self.assertTrue(rec1["image"].endswith("/portable-python/image"))
        self.assertTrue(rec1["engine"].endswith("/portable-python/engine"))
        self.assertEqual(rec1["manifest"], "")
        self.assertTrue(rec1["lock_held"], "shared kernel lock must be held while consumer runs")
        self.assertEqual(self.stage_count.read_text().splitlines(), ["1"])

        self.result_file.unlink()
        second = self.run_wrapper({
            "PW_PORTABLE_PYTHON_STAGE_ROOT": str(stage_root),
            "FIXTURE_CHECK_LOCK": str(lock_file),
        })
        self.assertEqual(second.returncode, 0, second.stdout + second.stderr)
        rec2 = json.loads(self.result_file.read_text())
        self.assertEqual(rec2["image"], rec1["image"])
        self.assertEqual(rec2["engine"], rec1["engine"])
        self.assertTrue(rec2["lock_held"])
        self.assertEqual(self.stage_count.read_text().splitlines(), ["1"])

    def test_missing_swapped_or_unrelated_existing_dirs_fail_closed_before_running_tests(self):
        res = self.run_wrapper({"FIXTURE_STAGE_FAIL": "1"})
        self.assertNotEqual(res.returncode, 0)
        self.assertFalse(self.result_file.exists())

        res_partial = self.run_wrapper({"PW_PORTABLE_PYTHON_IMAGE_DIR": str(self.root / "missing")})
        self.assertNotEqual(res_partial.returncode, 0)
        self.assertFalse(self.result_file.exists())

        # Two existing directories outside any portable-python parent must fail verification.
        dir_a = self.root / "unrelated-a"
        dir_b = self.root / "unrelated-b"
        dir_a.mkdir()
        dir_b.mkdir()
        res_unrelated = self.run_wrapper({
            "PW_PORTABLE_PYTHON_IMAGE_DIR": str(dir_a),
            "PW_PORTABLE_PYTHON_ENGINE_DIR": str(dir_b),
        })
        self.assertNotEqual(res_unrelated.returncode, 0)
        self.assertFalse(self.result_file.exists())

        # Even with a valid bundle under portable-python/, swapping image and engine must fail closed.
        supplied = self.root / "swapped"
        (supplied / "portable-python/image").mkdir(parents=True)
        (supplied / "portable-python/engine").mkdir(parents=True)
        (supplied / "portable-python/image/manifest.json").write_text("ok\n")
        (supplied / "portable-python/engine/lib.so").write_text("ok\n")
        res_swapped = self.run_wrapper({
            "PW_PORTABLE_PYTHON_IMAGE_DIR": str(supplied / "portable-python/engine"),
            "PW_PORTABLE_PYTHON_ENGINE_DIR": str(supplied / "portable-python/image"),
        })
        self.assertNotEqual(res_swapped.returncode, 0)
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
        self.assertEqual(rec["image"], str((supplied / "portable-python/image").resolve()))
        self.assertEqual(rec["engine"], str((supplied / "portable-python/engine").resolve()))
        self.assertEqual(rec["manifest"], "")

        # Relative caller-supplied paths and explicit relative manifest resolve once to
        # exact absolute paths and remain readable when the consumer runs in another cwd.
        other_cwd = self.root / "pkg-subdir"
        other_cwd.mkdir()
        want_manifest = str((self.root / "lycaon/config/runtime/portable-python/bundled-manifest.yaml").resolve())
        self.result_file.unlink()
        res_rel = self.run_wrapper({
            "PW_PORTABLE_PYTHON_IMAGE_DIR": "ci-staged/portable-python/image",
            "PW_PORTABLE_PYTHON_ENGINE_DIR": "ci-staged/portable-python/engine",
            "PW_PORTABLE_PYTHON_ENGINE_MANIFEST": "lycaon/config/runtime/portable-python/bundled-manifest.yaml",
            "FIXTURE_CONSUMER_CWD": str(other_cwd),
        })
        self.assertEqual(res_rel.returncode, 0, res_rel.stdout + res_rel.stderr)
        self.assertFalse(self.stage_count.exists())
        rec_rel = json.loads(self.result_file.read_text())
        self.assertEqual(rec_rel["image"], str((supplied / "portable-python/image").resolve()))
        self.assertEqual(rec_rel["engine"], str((supplied / "portable-python/engine").resolve()))
        self.assertEqual(rec_rel["manifest"], want_manifest)
        self.assertTrue(rec_rel["manifest_readable"])

        # Same explicit relative manifest override on the staged route exports the absolute path.
        self.result_file.unlink()
        res_staged = self.run_wrapper({
            "PW_PORTABLE_PYTHON_STAGE_ROOT": "rel-stage",
            "PW_PORTABLE_PYTHON_ENGINE_MANIFEST": "lycaon/config/runtime/portable-python/bundled-manifest.yaml",
            "FIXTURE_CONSUMER_CWD": str(other_cwd),
        })
        self.assertEqual(res_staged.returncode, 0, res_staged.stdout + res_staged.stderr)
        rec_staged = json.loads(self.result_file.read_text())
        self.assertEqual(rec_staged["manifest"], want_manifest)
        self.assertTrue(rec_staged["manifest_readable"])


class WithPortablePythonInProcessTests(unittest.TestCase):
    def test_in_process_main_covers_usage_missing_manifest_supplied_and_staging_paths(self):
        import importlib.util
        from unittest.mock import patch

        spec = importlib.util.spec_from_file_location(
            "with_portable_python", SCRIPTS / "portable-python" / "with_portable_python.py"
        )
        wpp = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(wpp)

        self.assertEqual(wpp.main([]), 2)
        with tempfile.TemporaryDirectory(prefix="pw-wpp-inproc-") as tmp:
            root = Path(tmp)
            manifest = root / "manifest.yaml"
            with patch.dict(os.environ, {wpp.MANIFEST_ENV: str(manifest)}, clear=False):
                self.assertEqual(wpp.main(["--", "true"]), 1)

            manifest.write_text("version: fixture\n")
            img = root / "img"
            eng = root / "eng"
            img.mkdir()
            eng.mkdir()

            with patch.dict(os.environ, {wpp.MANIFEST_ENV: str(manifest), wpp.IMAGE_ENV: str(img), wpp.ENGINE_ENV: ""}, clear=False):
                self.assertEqual(wpp.main(["--", "true"]), 1)

            with patch.dict(os.environ, {wpp.MANIFEST_ENV: str(manifest), wpp.IMAGE_ENV: str(img), wpp.ENGINE_ENV: str(eng)}, clear=False):
                with patch.object(wpp, "verify_pair", return_value=False):
                    self.assertEqual(wpp.main(["--", "true"]), 1)
                with patch.object(wpp, "verify_pair", return_value=True), \
                        patch.object(wpp, "run_consumer", return_value=0) as run_cmd:
                    self.assertEqual(wpp.main(["--", "true"]), 0)
                    run_cmd.assert_called_once()

            stage_root = root / "stage"
            clean_env = {k: v for k, v in os.environ.items() if k not in {wpp.IMAGE_ENV, wpp.ENGINE_ENV}}
            clean_env[wpp.MANIFEST_ENV] = str(manifest)
            clean_env[wpp.STAGE_ROOT_ENV] = str(stage_root)
            with patch.dict(os.environ, clean_env, clear=True):
                with patch.object(wpp, "verify_pair", side_effect=[False, False, True]), \
                        patch.object(wpp.subprocess, "run", return_value=subprocess.CompletedProcess([], 0)) as stage_run, \
                        patch.object(wpp, "run_consumer", return_value=0) as run_cmd:
                    self.assertEqual(wpp.main(["--", "true"]), 0)
                    stage_run.assert_called_once()
                    run_cmd.assert_called_once()

                with patch.object(wpp, "verify_pair", side_effect=[False, False]), \
                        patch.object(wpp.subprocess, "run", return_value=subprocess.CompletedProcess([], 1)):
                    self.assertEqual(wpp.main(["--", "true"]), 1)


if __name__ == "__main__":
    unittest.main()
