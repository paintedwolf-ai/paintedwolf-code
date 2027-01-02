"""Decision builds retain compiler inputs while isolating staged executables."""
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest
from unittest.mock import patch

from artifact_paths import compiler_cache_dir
from ci_policy import decide_sidecar
from verification_plan import execution_environment


class NativeCacheTests(unittest.TestCase):
    def test_compiler_directory_is_scoped_to_a_checkout_and_an_explicit_override(self):
        with tempfile.TemporaryDirectory() as directory, \
                patch.dict(os.environ, {"PW_ARTIFACT_ROOT": directory}, clear=True):
            self.assertEqual(compiler_cache_dir("/source"), Path(directory).resolve() / "compiler-cache")
            with patch.dict(os.environ, {"PW_COMPILER_CACHE_DIR": directory + "/custom"}):
                self.assertEqual(compiler_cache_dir("/snapshot"), Path(directory).resolve() / "custom")

    def test_decision_build_ignores_tauri_target_and_stages_each_output(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory).resolve()
            source = Path(__file__).resolve().parents[2]
            scripts = root / "scripts"
            (scripts / "toolchain").mkdir(parents=True)
            for name in ("build-decide.sh", "artifact-paths.sh", "artifact_paths.py", "digest-run-lock.sh"):
                shutil.copyfile(source / name, scripts / name)
            shutil.copytree(source / "toolchain", scripts / "toolchain", dirs_exist_ok=True)
            floor = root / "lycaon/internal/platformfloor/macos_floor.txt"
            floor.parent.mkdir(parents=True)
            floor.write_text("14.0\n")
            (scripts / "decide-features.sh").write_text("#!/bin/bash\necho cpu\n")
            tools = root / "tools"
            tools.mkdir()
            cargo = tools / "cargo"
            cargo.write_text('''#!/usr/bin/env python3
import json, os, pathlib, sys
with open(os.environ['NATIVE_CALLS'], 'a') as output:
    output.write(json.dumps({'arguments': sys.argv[1:], 'target': os.environ['CARGO_TARGET_DIR'], 'flags': os.environ['CARGO_ENCODED_RUSTFLAGS'], 'metal': os.environ['MLX_RS_METAL_PATH'], 'floor': os.environ.get('MACOSX_DEPLOYMENT_TARGET')}) + '\\n')
if sys.argv[1] == 'build':
    assert (pathlib.Path(os.environ['PW_COMPILER_CACHE_DIR']) / 'decide-build.lockdir').is_dir()
if os.environ.get('NATIVE_FAIL'):
    sys.exit(19)
target = pathlib.Path(os.environ['CARGO_TARGET_DIR']) / 'release'
target.mkdir(parents=True, exist_ok=True)
(target / 'bialy').write_text('qualified fixture')
''')
            cargo.chmod(0o755)
            calls = root / "calls"
            compiler = root / "compiler"
            env = {**os.environ, "PATH": str(tools) + os.pathsep + os.environ["PATH"],
                   "PW_COMPILER_CACHE_DIR": str(compiler), "PW_BIN_DIR": str(root / "pinned"),
                   "PW_ARTIFACT_ROOT": str(root / "artifacts"), "PW_LOCK_ROOT": str(root / "locks"),
                   "CARGO_TARGET_DIR": str(root / "tauri"), "NATIVE_CALLS": str(calls)}
            for name in ("first", "second"):
                output = root / name
                result = subprocess.run(["bash", str(scripts / "build-decide.sh")],
                                        env={**env, "PW_BUILD_DIR": str(output)}, capture_output=True, text=True)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual((output / "bialy").read_text(), "qualified fixture")
                self.assertFalse((compiler / "decide-build.lockdir").exists())
            records = [json.loads(line) for line in calls.read_text().splitlines()]
            self.assertEqual([record["target"] for record in records], [str(compiler / "decide")] * 2)
            self.assertTrue(all("--locked" in record["arguments"] and "--release" in record["arguments"]
                                for record in records))
            self.assertFalse((root / "tauri").exists())
            for arguments in (["--no-run"], ["--quiet"]):
                result = subprocess.run(["bash", str(scripts / "toolchain/decide-test.sh"), *arguments],
                                        env=env, capture_output=True, text=True)
                self.assertEqual(result.returncode, 0, result.stderr)
            prepared = [json.loads(line) for line in calls.read_text().splitlines()]
            for record in prepared:
                self.assertEqual({k: v for k, v in record.items() if k != "arguments"},
                                 {k: v for k, v in prepared[0].items() if k != "arguments"})
            self.assertIn("--no-run", prepared[-2]["arguments"])
            self.assertNotIn("--no-run", prepared[-1]["arguments"])

            failed = subprocess.run(["bash", str(scripts / "build-decide.sh")],
                                    env={**env, "PW_BUILD_DIR": str(root / "failed"), "NATIVE_FAIL": "1"},
                                    capture_output=True, text=True)
            self.assertEqual(failed.returncode, 19, failed.stderr)
            self.assertFalse((compiler / "decide-build.lockdir").exists())
            self.assertFalse((root / "failed/bialy").exists())

    def test_prepared_decision_sidecar_rebuilds_on_changed_source_or_build_policy(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory).resolve()
            source = Path(__file__).resolve().parents[2]
            scripts = root / "scripts"
            (scripts / "ci_policy").mkdir(parents=True)
            (scripts / "toolchain").mkdir()
            for name in ("build-decide.sh", "artifact-paths.sh", "artifact_paths.py", "digest-run-lock.sh",
                         "decide-features.sh", "ci_policy/decide_sidecar.py",
                         "toolchain/decide-environment.sh", "toolchain/rust-path-remap.sh"):
                shutil.copyfile(source / name, scripts / name)
            native = root / "lycaon/internal/decide/native/src/main.rs"
            native.parent.mkdir(parents=True)
            native.write_text("compiled from the first source\n")
            tools = root / "tools"
            tools.mkdir()
            (tools / "cargo").write_text('''#!/usr/bin/env python3
import os, pathlib, sys
if sys.argv[1] == "-V":
    print("cargo verification fixture")
    sys.exit(0)
assert sys.argv[1:3] == ["build", "--locked"]
assert "--release" in sys.argv and sys.argv[-2:] == ["--features", "vulkan"]
source = pathlib.Path(os.environ["NATIVE_SOURCE"])
with pathlib.Path(os.environ["NATIVE_CALLS"]).open("a") as calls:
    calls.write(source.read_text())
target = pathlib.Path(os.environ["CARGO_TARGET_DIR"]) / "release"
target.mkdir(parents=True, exist_ok=True)
(target / "bialy").write_text(source.read_text())
''')
            stubs = {
                "uname": 'case "$1" in -s) echo Linux;; -m) echo x86_64;; esac',
                "rustc": 'case "$1" in --print) echo x86_64-unknown-linux-gnu;; *) echo rustc fixture;; esac',
                "cc": "echo cc fixture", "c++": "echo c++ fixture",
                "cmake": "echo cmake fixture", "ld": "echo ld fixture",
            }
            for name, body in stubs.items():
                (tools / name).write_text(f"#!/bin/bash\n{body}\n")
            for tool in tools.iterdir():
                tool.chmod(0o755)
            calls = root / "calls"
            prepared = root / "prepared"
            env = {
                "PATH": str(tools) + os.pathsep + os.environ["PATH"], "HOME": str(root / "home"),
                "PW_ARTIFACT_ROOT": str(root / "artifacts"), "PW_PREPARED_DECIDE_DIR": str(prepared),
                "GITHUB_ACTIONS": "true", "RUNNER_OS": "Linux", "RUNNER_ARCH": "X64",
                "PW_PREPARED_DECIDE_IMAGE": "ubuntu24/fixture-image", "NATIVE_SOURCE": str(native),
                "NATIVE_CALLS": str(calls),
            }

            for name in ("PW_PREPARED_DECIDE_DIR", "PW_PREPARED_DECIDE_IMAGE", "GITHUB_ACTIONS", "RUNNER_OS", "RUNNER_ARCH"):
                self.assertEqual(execution_environment(env)[name], env[name])

            def git(*args):
                command = ["git", "-c", "user.name=Native Fixture", "-c", "user.email=fixture@example.test",
                           "-c", "commit.gpgsign=false", *args]
                return subprocess.check_output(command, env=env, cwd=root, stderr=subprocess.DEVNULL).decode().strip()

            tauri = root / "lycaon-den/src-tauri"
            tauri.mkdir(parents=True)
            git("init")
            git("add", ".")
            git("commit", "-m", "create native fixture")
            env["PW_SOURCE_SNAPSHOT_COMMIT"] = git("rev-parse", "HEAD")
            producer = {"commit": env["PW_SOURCE_SNAPSHOT_COMMIT"], "tree": git("rev-parse", "HEAD^{tree}")}

            def stage(output, mode, cwd=tauri, **overrides):
                result = subprocess.run(
                    ["bash", str(scripts / "build-decide.sh"), str(root / output), f"--prepared-decide={mode}"],
                    cwd=cwd, env={**env, **overrides}, capture_output=True, text=True,
                )
                self.assertEqual(result.returncode, 0, result.stderr)
                return result.stderr

            stage("producer", "publish", cwd=root)
            manifest_path, = prepared.glob("*/manifest.json")
            self.assertEqual(json.loads(manifest_path.read_text())["producer"], producer)

            # The artifact identity follows compiled inputs across unrelated commits.
            (root / "README.md").write_text("unrelated edit\n")
            git("add", "README.md")
            git("commit", "-m", "change unrelated source")
            env["PW_SOURCE_SNAPSHOT_COMMIT"] = git("rev-parse", "HEAD")
            self.assertIn("staged prepared verification sidecar", stage("warm", "consume"))
            self.assertEqual((root / "warm").read_text(), native.read_text())
            self.assertEqual(len(calls.read_text().splitlines()), 1)

            self.assertIn("cargo build", stage("unknown-override", "consume", CARGO_PROFILE_RELEASE_OPT_LEVEL="1"))
            (manifest_path.parent / "bialy").write_text("damaged artifact")
            self.assertIn("cargo build", stage("corrupt", "consume"))
            self.assertEqual((root / "corrupt").read_text(), native.read_text())

            # An old, intact artifact still cannot satisfy a changed compiled input.
            (manifest_path.parent / "bialy").write_text(native.read_text())
            native.write_text("compiled from the changed source\n")
            git("add", str(native.relative_to(root)))
            git("commit", "-m", "change compiled source")
            env["PW_SOURCE_SNAPSHOT_COMMIT"] = git("rev-parse", "HEAD")
            self.assertIn("cargo build", stage("changed-source", "consume"))
            self.assertEqual((root / "changed-source").read_text(), native.read_text())
            # The same captured tree can have different effective Cargo config from Tauri.
            nested = tauri / ".cargo/config.toml"
            nested.parent.mkdir()
            nested.write_text('[profile.release]\nopt-level = 1\n')
            git("add", str(nested.relative_to(root)))
            git("commit", "-m", "add Tauri Cargo configuration")
            env["PW_SOURCE_SNAPSHOT_COMMIT"] = git("rev-parse", "HEAD")
            self.assertIn("cargo build", stage("nested-producer", "publish", cwd=root))
            self.assertEqual(list(prepared.glob("*/manifest.json")), [manifest_path])
            self.assertIn("cargo build", stage("nested-consumer", "consume"))
            self.assertEqual((root / "nested-consumer").read_text(), native.read_text())
            self.assertEqual(calls.read_text().splitlines(), ["compiled from the first source"] * 3
                             + ["compiled from the changed source"] * 3)

    def test_prepared_mlx_sidecar_checks_the_matching_metal_library(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            asset_dir = root / "payload"
            binary = root / "bialy"
            metal = root / "mlx.metallib"
            binary.write_bytes(b"release executable")
            metal.write_bytes(b"release kernels")
            key = "compiled-input-identity"
            producer = {"commit": "1" * 40, "tree": "2" * 40}
            with patch.object(decide_sidecar, "identity", return_value=(key, producer)):
                decide_sidecar.publish(root, asset_dir, key, "mlx", binary, metal)
            decide_sidecar.check(asset_dir, key, "mlx")
            (asset_dir / metal.name).write_bytes(b"different release kernels")
            with self.assertRaisesRegex(ValueError, "did not match"):
                decide_sidecar.check(asset_dir, key, "mlx")

    def test_decide_test_stops_before_cargo_on_feature_selector_failure_and_allows_empty_features(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory).resolve()
            source = Path(__file__).resolve().parents[2]
            scripts = root / "scripts"
            (scripts / "toolchain").mkdir(parents=True)
            for name in ("artifact-paths.sh", "artifact_paths.py"):
                shutil.copyfile(source / name, scripts / name)
            shutil.copytree(source / "toolchain", scripts / "toolchain", dirs_exist_ok=True)
            floor = root / "lycaon/internal/platformfloor/macos_floor.txt"
            floor.parent.mkdir(parents=True)
            floor.write_text("14.0\n")
            tools = root / "tools"
            tools.mkdir()
            cargo = tools / "cargo"
            cargo.write_text('''#!/usr/bin/env python3
import json, os, sys
with open(os.environ["NATIVE_CALLS"], "a") as output:
    output.write(json.dumps(sys.argv[1:]) + "\\n")
''')
            cargo.chmod(0o755)
            calls = root / "calls"
            env = {
                **os.environ,
                "PATH": str(tools) + os.pathsep + os.environ["PATH"],
                "PW_COMPILER_CACHE_DIR": str(root / "compiler"),
                "PW_ARTIFACT_ROOT": str(root / "artifacts"),
                "NATIVE_CALLS": str(calls),
            }

            (scripts / "decide-features.sh").write_text("#!/bin/bash\necho selector failed >&2\nexit 42\n")
            failed = subprocess.run(
                ["bash", str(scripts / "toolchain/decide-test.sh"), "--no-run"],
                env=env, capture_output=True, text=True,
            )
            self.assertEqual(failed.returncode, 42, failed.stderr)
            self.assertFalse(calls.exists(), "cargo must not run when decide-features.sh fails")

            (scripts / "decide-features.sh").write_text("#!/bin/bash\nexit 0\n")
            empty = subprocess.run(
                ["bash", str(scripts / "toolchain/decide-test.sh"), "--no-run"],
                env=env, capture_output=True, text=True,
            )
            self.assertEqual(empty.returncode, 0, empty.stderr)
            recorded = [json.loads(line) for line in calls.read_text().splitlines()]
            self.assertEqual(len(recorded), 1)
            self.assertIn("--no-run", recorded[0])
            self.assertNotIn("--features", recorded[0])
