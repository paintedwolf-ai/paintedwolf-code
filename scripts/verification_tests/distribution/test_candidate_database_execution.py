"""Run the native candidate workflow commands through the actual bundle driver."""
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest

import yaml


ROOT = Path(__file__).resolve().parents[3]


def executable(path, body):
    path.write_text("#!/bin/bash\nset -eu\n" + body)
    path.chmod(0o755)


class CandidateDatabaseTests(unittest.TestCase):
    def test_every_unsigned_native_build_checks_its_staged_inputs_before_packaging(self):
        jobs = yaml.load((ROOT / ".github/workflows/release-prepare.yml").read_text(), Loader=yaml.BaseLoader)["jobs"]
        builds = [(name, step["run"]) for name, job in jobs.items() for step in job["steps"]
                  if "./task den:bundle" in step.get("run", "")]
        self.assertTrue(builds)
        platforms = json.loads((ROOT / "packaging/release-platforms.json").read_text())["platforms"]
        for row in platforms:
            if row["publication"] != "public":
                continue
            with self.subTest(platform=row["updater_key"]):
                mac = row["goos"] == "darwin"
                job, command = next(entry for entry in builds if ("--phase compile" in entry[1]) == mac)
                suffix = "apple-darwin" if mac else "unknown-linux-gnu"
                target = row["artifact_arch"] + "-" + suffix
                with tempfile.TemporaryDirectory() as directory:
                    root = Path(directory).resolve()
                    self.fixture(root, target, mac)
                    smoke_tmp = root / "pw-installed-smoke"
                    smoke_tmp.mkdir()
                    env = {**os.environ, "PATH": str(root / "tools") + os.pathsep + os.environ["PATH"],
                           "RUNNER_TEMP": str(root), "GITHUB_WORKSPACE": str(root),
                           "GITHUB_ACTIONS": "true", "GITHUB_JOB": job,
                           "PW_INSTALLED_SMOKE_TMPDIR": str(smoke_tmp),
                           "GOMAXPROCS": "3", "GO_TEST_P": "2", "GOFLAGS": "-p=50",
                           "PACKAGE_EXTENSIONS": ",".join(row["package_extensions"]), "GH_TOKEN": "forbidden"}
                    probe_marker = root / "probe-ran"
                    for changes, expect_probe in (({}, True), ({"GITHUB_ACTIONS": ""}, False), ({"GITHUB_JOB": "other"}, False)):
                        if probe_marker.exists():
                            probe_marker.unlink()
                        run = subprocess.run(["bash", "-eu", "-c", command], cwd=root, env={**env, **changes},
                                             text=True, capture_output=True)
                        self.assertEqual(run.returncode, 32, run.stdout + run.stderr)
                        self.assertEqual(probe_marker.exists(), expect_probe, (changes, run.stdout + run.stderr))
                    if not mac:
                        missing = subprocess.run(
                            ["bash", "-eu", "-c", command],
                            cwd=root,
                            env={**env, "PW_INSTALLED_SMOKE_TMPDIR": ""},
                            text=True,
                            capture_output=True,
                        )
                        self.assertEqual(missing.returncode, 1, missing.stdout + missing.stderr)
                        self.assertIn("PW_INSTALLED_SMOKE_TMPDIR", missing.stderr)

    def fixture(self, root, target, mac):
        scripts, tools = root / "scripts", root / "tools"
        scripts.mkdir()
        tools.mkdir()
        shutil.copy2(ROOT / "scripts/den-build-bundle.sh", scripts)
        (scripts / "toolchain").mkdir()
        (scripts / "toolchain/rust-path-remap.sh").write_text("rust_path_remap() { :; }\n")
        for name in ("bun", "go", "cargo"):
            executable(tools / name, "exit 1")
        executable(tools / "rustc", "echo " + target)
        executable(tools / "uname", "echo " + ("Darwin" if mac else "Linux"))
        executable(root / "task", '[[ "$1" == den:bundle ]]; shift; if [[ "${1:-}" == -- ]]; then shift; fi\n'
                                  'exec bash scripts/den-build-bundle.sh "$@"')
        (root / "THIRD-PARTY-NOTICES.md").touch()
        for name in ("sync-den-versions.sh", "stage-bundled-opengrep.sh", "release-metadata.py", "update_keys.py"):
            (scripts / name).touch()
        (scripts / "stage-notices.py").write_text("raise SystemExit(32)")
        (scripts / "stage-engine.sh").write_text(f"""
            set -eu
            [[ "$1" == --release ]]
            cd lycaon-den/src-tauri
            mkdir -p binaries engine-root
            echo core > binaries/pw-document-core-{target}
            echo shipping > binaries/pw-{target}
            echo payload > engine-root/proof
        """)
        (root / "lycaon-den/src-tauri").mkdir(parents=True)
        probe = root / "lycaon/test/smoke/testdata/database/installed.py"
        probe.parent.mkdir(parents=True)
        probe.write_text(f"""
import os, sys, tempfile
from pathlib import Path
if 'GH_TOKEN' in os.environ:
    raise SystemExit('ambient runner credentials')
if os.environ.get("GOMAXPROCS") != "3" or os.environ.get("GOFLAGS") != "-p=2":
    raise SystemExit("scheduler limits lost")
if {not mac!r}:
    expected_tmp = Path({str((root / "pw-installed-smoke").resolve())!r})
    if Path(os.environ.get("TMPDIR", "")).resolve() != expected_tmp:
        raise SystemExit(f"TMPDIR not plumbed: {{os.environ.get('TMPDIR')!r}}")
    with tempfile.TemporaryDirectory(prefix="pw-installed-") as d:
        exe = Path(d).resolve() / "pw"
        if exe.parent.parent != expected_tmp or not exe.parent.name.startswith("pw-installed-"):
            raise SystemExit(f"unexpected resolved exe path: {{exe}}")
args = dict(zip(sys.argv[1::2], sys.argv[2::2], strict=True))
for key in ('payload', 'core', 'shipping'):
    path = Path(args['--' + key])
    if key == 'payload':
        path = path / 'proof'
    if path.read_text().strip() != key:
        raise SystemExit('wrong candidate input')
Path({str(root / "probe-ran")!r}).write_text("ok")
raise SystemExit(0)
""")
