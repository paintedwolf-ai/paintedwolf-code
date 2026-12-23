"""Tests for the shared CI AppArmor verification profile template and renderer."""

from __future__ import annotations

import contextlib
import io
import os
from pathlib import Path
import shlex
import shutil
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

from artifact_paths import run_root
from ci_policy import render_apparmor_verification as renderer
from verification_tests.ci import workflows

ROOT = Path(__file__).resolve().parents[3]


# PATH is an isolated temp directory. Neither install
# nor the parser runs here. Capture the bytes handed to each in scratch.
STUBS = r"""
cat() {
    [[ "$1" == /proc/sys/kernel/apparmor_restrict_unprivileged_userns ]] || return 21
    printf '%s\n' "$RESTRICTED"
}
python3() {
    case "$1" in
        scripts/ci_policy/render_apparmor_verification.py|scripts/artifact_paths.py) "$PYTHON" "$@" ;;
        *) return 22 ;;
    esac
}
capture() {
    "$PYTHON" -c 'import shutil, sys; shutil.copyfile(*sys.argv[1:])' "$1" "$2"
}
sudo() {
    case "$1" in
        install)
            [[ "$2" == -m && "$3" == 0644 && "$4" == "$RUNNER_TEMP/$TARGET" &&
                "$5" == "/etc/apparmor.d/$TARGET" && ! -e "$RUNNER_TEMP/staged" ]] || return 23
            capture "$4" "$RUNNER_TEMP/staged" ;;
        apparmor_parser)
            [[ "$2" == -r && "$3" == "/etc/apparmor.d/$TARGET" &&
                -f "$RUNNER_TEMP/staged" && ! -e "$RUNNER_TEMP/loaded" ]] || return 24
            capture "$RUNNER_TEMP/staged" "$RUNNER_TEMP/loaded" ;;
        *) return 25 ;;
    esac
}
"""


class AppArmorVerificationRendererTests(unittest.TestCase):
    def assert_profiles(self, rendered, root, sidecars):
        expected = {
            "paintedwolf-go-test": f"{root}/**/*.test",
            "paintedwolf-smoke": f"{root}/**/lycaon-smoke-bin-*/lycaon",
            "paintedwolf-e2e-container": "/tmp/lycaon",
            **sidecars,
        }
        tokens = shlex.split(rendered, comments=True)
        self.assertEqual(tokens[:4], ["abi", "<abi/4.0>,", "include", "<tunables/global>"])
        profiles = {}
        for start in range(4, len(tokens), 7):
            declaration = tokens[start:start + 7]
            self.assertEqual(len(declaration), 7, declaration)
            kind, name, executable, *policy = declaration
            self.assertEqual(kind, "profile")
            self.assertNotIn(name, profiles)
            self.assertEqual(policy, ["flags=(unconfined)", "{", "userns,", "}"])
            profiles[name] = executable
        self.assertEqual(profiles, expected)

    def test_workflows_stage_only_their_own_rendered_profiles(self):
        setup = workflows.load(".github/actions/setup-verification/action.yml")["runs"]
        e2e = workflows.load(".github/workflows/e2e-verification.yml")["jobs"]["playwright-web"]
        with tempfile.TemporaryDirectory() as directory:
            scratch = Path(directory).resolve()
            build, artifacts = scratch / "build", scratch / "artifacts"
            for job, target, sidecars in (
                (setup, "paintedwolf-verification", {
                    "paintedwolf-verification-sidecar": f"{build}/lycaon-dev",
                    "paintedwolf-verification-wea-sidecar": f"{scratch}/wea-coverage/runtime/sidecar",
                }),
                (e2e, "paintedwolf-e2e", {
                    "paintedwolf-e2e-sidecar": f"{artifacts}/e2e-state/**/runtime/sidecar",
                }),
            ):
                scripts = [
                    step["run"] for step in job["steps"]
                    for command in workflows.commands(step.get("run", ""))
                    if workflows.invocation(command)[0] == "scripts/ci_policy/render_apparmor_verification.py"
                ]
                self.assertEqual(len(scripts), 1, target)
                for restricted, invalid in ((False, False), (True, False), (True, True)):
                    with self.subTest(target=target, restricted=restricted, invalid=invalid):
                        env = {
                            "PATH": str(scratch), "PYTHON": sys.executable,
                            "GITHUB_WORKSPACE": str(ROOT), "RUNNER_TEMP": str(scratch),
                            "PW_BUILD_DIR": str(build), "PW_ARTIFACT_ROOT": str(artifacts),
                            "PW_HOST_TMPDIR": str(scratch / ("invalid*" if invalid else "host")),
                            "RESTRICTED": str(int(restricted)), "TARGET": target,
                        }
                        result = subprocess.run(
                            ["/bin/bash", "-euo", "pipefail", "-c", STUBS + scripts[0]],
                            cwd=ROOT, env=env, text=True, capture_output=True, check=False,
                        )
                        loaded = scratch / "loaded"
                        staged = scratch / "staged"
                        self.assertEqual(result.returncode == 0, not invalid, result.stderr)
                        if restricted and not invalid:
                            self.assert_profiles(loaded.read_text(), run_root(env), sidecars)
                            self.assertEqual(loaded.read_bytes(), staged.read_bytes())
                            staged.unlink()
                            loaded.unlink()
                        else:
                            self.assertFalse(staged.exists())
                            self.assertFalse(loaded.exists())

    def test_cli_renders_default_and_configured_roots_and_parses_when_apparmor_available(self):
        parser = shutil.which("apparmor_parser")
        for configured_tmp in ("/tmp", "/var/scratch/pw-runner/tmp"):
            with self.subTest(configured_tmp=configured_tmp):
                expected_root = str(run_root({"TMPDIR": configured_tmp}))
                stdout = io.StringIO()
                with mock.patch.dict(os.environ, {"TMPDIR": configured_tmp, "PW_HOST_TMPDIR": ""}), \
                        contextlib.redirect_stdout(stdout):
                    code = renderer.main([
                        "--sidecar",
                        "paintedwolf-verification-sidecar=/var/cache/pw/build:/lycaon-dev",
                    ])
                self.assertEqual(code, 0)
                rendered = stdout.getvalue()
                proc = subprocess.run(
                    [
                        sys.executable,
                        str(ROOT / "scripts/ci_policy/render_apparmor_verification.py"),
                        "--run-root",
                        expected_root,
                        "--sidecar",
                        "paintedwolf-verification-sidecar=/var/cache/pw/build:/lycaon-dev",
                    ],
                    capture_output=True, text=True, check=True,
                )
                self.assertEqual(proc.stdout, rendered)
                self.assert_profiles(rendered, expected_root, {
                    "paintedwolf-verification-sidecar": "/var/cache/pw/build/lycaon-dev",
                })
                if parser:
                    with tempfile.NamedTemporaryFile("w", encoding="utf-8", delete=False) as handle:
                        handle.write(rendered)
                        profile_path = Path(handle.name)
                    self.addCleanup(lambda p=profile_path: p.unlink(missing_ok=True))
                    check = subprocess.run(
                        [parser, "--skip-kernel-load", "--skip-cache", "--skip-read-cache", str(profile_path)],
                        capture_output=True, text=True, check=False,
                    )
                    self.assertEqual(check.returncode, 0, check.stderr)

    def test_invalid_paths_and_metacharacters_fail_closed(self):
        bad_paths = [
            "",
            "relative/tmp",
            "/tmp/with space",
            "/tmp/with\nnewline",
            "/tmp/with\x00nul",
            '/tmp/with"quote',
            "/tmp/with'quote",
            "/tmp/with\\slash",
            "/tmp/with*glob",
            "/tmp/with?glob",
            "/tmp/with[class]",
            "/tmp/with{alt}",
            "/tmp/with^neg",
            "/tmp/with#comment",
            "/tmp/with@var",
            "/tmp/../escape",
            "/tmp/trailing/",
        ]
        for bad in bad_paths:
            with self.subTest(bad=bad), self.assertRaises(ValueError):
                renderer.validate_literal_path(bad)
            with self.subTest(render_bad=bad), self.assertRaises(ValueError):
                renderer.render_shared(bad)

        for bad_sidecar in (
            "missing-equals",
            "BadName=/var/tmp:/ok",
            "good-name=/var/tmp",
            "good-name=/var/tmp*:/ok",
            "good-name=/var/tmp:no-leading-slash",
            "good-name=/var/tmp:/../escape",
            'good-name=/var/tmp:/bad"quote',
        ):
            with self.subTest(bad_sidecar=bad_sidecar), self.assertRaises(ValueError):
                renderer.parse_sidecar(bad_sidecar)

        with self.assertRaises(ValueError):
            renderer.render_profile("/tmp/pw-r-1", sidecars=[("BadName", "/var/tmp", "/ok")])
        with self.assertRaises(ValueError):
            renderer.render_profile("/tmp/pw-r-1", sidecars=[("good-name", "/var/tmp", "bad-suffix")])

        with tempfile.TemporaryDirectory() as scratch:
            broken = Path(scratch) / "broken"
            broken.write_text("abi <abi/4.0>,\n", encoding="utf-8")
            with self.assertRaises(ValueError):
                renderer.render_shared("/tmp/pw-r-1", template_path=broken)
