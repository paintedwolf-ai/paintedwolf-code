"""Engine staging builds macOS executables at the platform floor without build-host paths."""
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[3]
STUBBED_SCRIPTS = ["resolve-opengrep.sh", "stage-bundled-opengrep.sh", "build-document-core.sh", "build-decide.sh",
                   "stage-decide-heads.sh", "generation/run.sh", "stage-macos-host.py"]
GO_STUB = r"""#!{python}
import json, os, pathlib, sys
args = sys.argv[1:]
if args[0] == "run":
    if "./cmd/portable-python-artifact" in args:
        if os.environ.get("STAGE_TEST_RUNS"):
            with open(os.environ["STAGE_TEST_RUNS"], "a") as log:
                log.write(json.dumps(args) + "\n")
        if "-mode" in args and args[args.index("-mode") + 1] == "verify-bundle":
            if os.environ.get("STAGE_TEST_FAIL_PYTHON_VERIFY"):
                sys.stderr.write("portable-python-artifact: artifact manifest engine_tag mismatch\n")
                sys.exit(1)
            sys.exit(0)
        if os.environ.get("STAGE_TEST_NO_PYTHON_IDENTITY"):
            sys.exit(0)
    print("aWRlbnRpdHk=")
    sys.exit(0)
assert args[0] == "build", args
output = pathlib.Path(args[args.index("-o") + 1])
output.parent.mkdir(parents=True, exist_ok=True)
output.write_text('''#!{python}
import os, pathlib, sys
config = pathlib.Path(os.environ["HOME"]) / ".config" / "paintedwolf"
if sys.argv[1:3] == ["browser", "ensure"]:
    browser = config / "browser-cache" / "chrome-headless-shell"
    browser.parent.mkdir(parents=True, exist_ok=True)
    browser.write_text("#!/bin/sh\\n")
    browser.chmod(0o755)
    (browser.parent / ".complete").write_text("ok\\n")
    print(f"browser ready source=managed path={{browser}}")
elif sys.argv[1:3] == ["decide", "ensure"]:
    model = config / "decide-models" / "model@rev"
    model.mkdir(parents=True, exist_ok=True)
    (model / ".complete").write_text("rev\\n")
    print(f"decision model ready model=model revision=rev path={{model}}")
''')
output.chmod(0o755)
with open(os.environ["STAGE_TEST_BUILDS"], "a") as log:
    log.write(json.dumps({{"package": args[-1], "args": args,
                          "deployment_target": os.environ.get("MACOSX_DEPLOYMENT_TARGET"),
                          "cgo": os.environ.get("CGO_ENABLED")}}) + "\n")
"""


class StageEngineFloorTests(unittest.TestCase):
    def test_macos_executables_build_at_the_declared_floor(self):
        with tempfile.TemporaryDirectory(prefix="stage-engine-floor-") as temporary:
            work = Path(temporary)
            fixture, tools, builds = work / "repo", work / "tools", work / "builds.jsonl"
            home = work / "home"
            home.mkdir()
            (fixture / "scripts" / "generation").mkdir(parents=True)
            python_stager = fixture / "scripts" / "portable-python" / "stage-bundled.sh"
            python_stager.parent.mkdir()
            python_stager.write_text(
                'set -eu\n'
                '[[ "$1" == --root && "$3" == --target && "$4" == aarch64-apple-darwin ]]\n'
                '[[ "$5" == --require-engine && "$6" == --require-image ]]\n'
                'mkdir -p "$2/portable-python"\n'
            )
            shutil.copy2(ROOT / "scripts" / "stage-engine.sh", fixture / "scripts" / "stage-engine.sh")
            for name in (*STUBBED_SCRIPTS, "gitengine-fetch.sh"):
                (fixture / "scripts" / name).write_text("")
            (fixture / "scripts" / "resolve-opengrep.sh").write_text(f"echo {work / 'opengrep'}\n")
            (fixture / "scripts" / "stage-decide-heads.sh").write_text('mkdir -p "$1/decide/heads"\n')
            (fixture / "schemas").mkdir()
            (fixture / "VERSION").write_text("1.2.3\n")
            floor = fixture / "lycaon" / "internal" / "platformfloor" / "macos_floor.txt"
            floor.parent.mkdir(parents=True)
            # A sentinel floor no host SDK defaults to.
            floor.write_text("13.7\n")
            tools.mkdir()
            (tools / "go").write_text(GO_STUB.format(python=sys.executable))
            (tools / "rustc").write_text("#!/bin/sh\necho aarch64-apple-darwin\n")
            for tool in tools.iterdir():
                tool.chmod(0o700)
            env = {key: value for key, value in os.environ.items()
                   if key not in {"MACOSX_DEPLOYMENT_TARGET", "CGO_ENABLED", "LYCAON_OPENGREP_CANDIDATE"}}
            runs = work / "runs.jsonl"
            env.update(HOME=str(home), PATH=str(tools) + os.pathsep + env["PATH"], STAGE_TEST_BUILDS=str(builds))
            command = ["bash", str(fixture / "scripts" / "stage-engine.sh"), "--release"]
            missing_identity = subprocess.run(command, env={**env, "STAGE_TEST_NO_PYTHON_IDENTITY": "1"},
                                              capture_output=True, text=True)
            self.assertNotEqual(missing_identity.returncode, 0)
            self.assertIn("Portable Python produced no build identity", missing_identity.stderr)
            self.assertFalse(builds.exists())
            failed_verify = subprocess.run(command, env={**env, "STAGE_TEST_FAIL_PYTHON_VERIFY": "1"},
                                           capture_output=True, text=True)
            self.assertNotEqual(failed_verify.returncode, 0)
            self.assertIn("engine_tag mismatch", failed_verify.stderr)
            self.assertFalse(builds.exists())
            result = subprocess.run(command, env={**env, "STAGE_TEST_RUNS": str(runs)}, capture_output=True, text=True)
            self.assertEqual(result.returncode, 0, result.stderr)
            python_runs = [json.loads(line) for line in runs.read_text().splitlines()]
            verify_calls = [call for call in python_runs if "verify-bundle" in call]
            self.assertEqual(len(verify_calls), 1, python_runs)
            self.assertIn("-build-identity", verify_calls[0])
            self.assertEqual(verify_calls[0][verify_calls[0].index("-build-identity") + 1], "aWRlbnRpdHk=")
            self.assertEqual(verify_calls[0][verify_calls[0].index("-target") + 1], "aarch64-apple-darwin")
            recorded = [json.loads(line) for line in builds.read_text().splitlines()]
            self.assertEqual([build["package"] for build in recorded], ["./cmd/lycaon", "./cmd/pw-logs"])
            for build in recorded:
                with self.subTest(package=build["package"]):
                    self.assertEqual(build["deployment_target"], "13.7")
                    self.assertEqual(build["cgo"], "1")
                    self.assertIn("-trimpath", build["args"])
                    self.assertIn("-tags=paintedwolf_release", build["args"])
                    flags = next(arg for arg in build["args"] if arg.startswith("-ldflags="))
                    self.assertIn("internal/pythonruntime.engineBuildIdentityBase64=aWRlbnRpdHk=", flags)
            self.assertFalse((home / ".config" / "paintedwolf").exists())
            self.assertTrue((home / ".config" / "paintedwolf-dev" / "browser-cache").is_dir())
            self.assertTrue((fixture / "lycaon-den/src-tauri/engine-root/browser/chrome-headless-shell").is_file())
            self.assertTrue((fixture / "lycaon-den/src-tauri/engine-root/portable-python").is_dir())
            self.assertTrue((fixture / "lycaon-den/src-tauri/engine-root/decide/models/model@rev/.complete").is_file())

            # Non-release staging must not pass the release credential build tag.
            dev_builds = work / "dev-builds.jsonl"
            dev_result = subprocess.run(
                ["bash", str(fixture / "scripts" / "stage-engine.sh"), "--minimal"],
                env={**env, "STAGE_TEST_BUILDS": str(dev_builds)},
                capture_output=True, text=True,
            )
            self.assertEqual(dev_result.returncode, 0, dev_result.stderr)
            dev_recorded = [json.loads(line) for line in dev_builds.read_text().splitlines()]
            self.assertEqual([build["package"] for build in dev_recorded], ["./cmd/lycaon", "./cmd/pw-logs"])
            for build in dev_recorded:
                with self.subTest(mode="dev", package=build["package"]):
                    self.assertNotIn("-tags=paintedwolf_release", build["args"])

    def test_verify_bundle_does_not_create_release_config_dir_in_caller_home(self):
        with tempfile.TemporaryDirectory(prefix="verify-bundle-home-") as temporary:
            work = Path(temporary)
            home, tools, build, marker = work / "home", work / "tools", work / "build", work / "invoked.json"
            (home / "Library").mkdir(parents=True)
            tools.mkdir()
            (tools / "go").write_text(f"""#!{sys.executable}
import os, pathlib, sys
args = sys.argv[1:]
output = pathlib.Path(args[args.index("-o") + 1])
output.parent.mkdir(parents=True, exist_ok=True)
output.write_text('''#!{sys.executable}
import json, os, pathlib, sys
(pathlib.Path(os.environ["HOME"]) / ".config" / "paintedwolf").mkdir(parents=True, exist_ok=True)
assert (pathlib.Path(os.environ["HOME"]) / "Library").is_dir()
pathlib.Path(os.environ["VERIFY_BUNDLE_MARKER"]).write_text(json.dumps({{
    "argv": sys.argv[1:],
    "home": os.environ["HOME"],
    "userprofile": os.environ.get("USERPROFILE"),
}}))
''')
output.chmod(0o755)
""")
            (tools / "go").chmod(0o700)
            env = {**os.environ, "HOME": str(home), "PW_BUILD_DIR": str(build),
                   "VERIFY_BUNDLE_MARKER": str(marker),
                   "PATH": str(tools) + os.pathsep + os.environ["PATH"]}
            result = subprocess.run(["bash", str(ROOT / "scripts" / "verify-bundle.sh"), "--app", "Painted Wolf Code.app"],
                                    env=env, capture_output=True, text=True)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertTrue(marker.is_file(), "verify-bundle.sh never invoked lycaon-debug bundle-verify")
            invoked = json.loads(marker.read_text())
            self.assertEqual(invoked["argv"], ["bundle-verify", "--app", "Painted Wolf Code.app"])
            self.assertNotEqual(invoked["home"], str(home))
            self.assertEqual(invoked["userprofile"], invoked["home"])
            self.assertFalse((home / ".config" / "paintedwolf").exists())


if __name__ == "__main__":
    unittest.main()
