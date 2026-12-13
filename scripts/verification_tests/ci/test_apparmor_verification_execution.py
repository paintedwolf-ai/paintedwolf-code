"""Tests for the shared CI AppArmor verification profile template and renderer."""

from __future__ import annotations

import contextlib
import io
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

from artifact_paths import run_root
from ci_policy import render_apparmor_verification as renderer

ROOT = Path(__file__).resolve().parents[3]


class AppArmorVerificationRendererTests(unittest.TestCase):
    def test_template_retains_both_shared_run_root_declarations(self):
        template = renderer.TEMPLATE.read_text(encoding="utf-8")
        self.assertIn('profile paintedwolf-go-test "@RUN_ROOT@/**/*.test" flags=(unconfined)', template)
        self.assertIn('profile paintedwolf-smoke "@RUN_ROOT@/**/lycaon-smoke-bin-*/lycaon" flags=(unconfined)', template)
        self.assertIn("profile paintedwolf-e2e-container /tmp/lycaon flags=(unconfined)", template)

    def test_both_workflows_use_the_shared_renderer_without_duplicated_printf_blocks(self):
        setup_action = (ROOT / ".github/actions/setup-verification/action.yml").read_text(encoding="utf-8")
        e2e_workflow = (ROOT / ".github/workflows/e2e-verification.yml").read_text(encoding="utf-8")
        for text in (setup_action, e2e_workflow):
            self.assertIn("scripts/ci_policy/render_apparmor_verification.py", text)
            self.assertNotIn("profile paintedwolf-go-test", text)
            self.assertNotIn("profile paintedwolf-smoke", text)
        self.assertIn("paintedwolf-verification-sidecar=", setup_action)
        self.assertIn("paintedwolf-verification-wea-sidecar=", setup_action)
        self.assertIn("paintedwolf-e2e-sidecar=", e2e_workflow)

    def test_both_consumers_emit_identical_shared_declarations_and_distinct_sidecars(self):
        resolved_root = "/var/scratch/pw-runner/tmp/pw-r-1001"
        verification_profile = renderer.render_profile(
            resolved_root,
            sidecars=[
                ("paintedwolf-verification-sidecar", "/var/cache/pw/build", "/lycaon-dev"),
                ("paintedwolf-verification-wea-sidecar", "/var/runner/temp", "/wea-coverage/runtime/sidecar"),
            ],
        )
        e2e_profile = renderer.render_profile(
            resolved_root,
            sidecars=[
                ("paintedwolf-e2e-sidecar", "/var/cache/pw/artifacts", "/e2e-state/**/runtime/sidecar"),
            ],
        )
        shared = renderer.render_shared(resolved_root).rstrip("\n")
        self.assertTrue(verification_profile.startswith(shared + "\n\n"))
        self.assertTrue(e2e_profile.startswith(shared + "\n\n"))
        self.assertIn('profile paintedwolf-verification-sidecar "/var/cache/pw/build/lycaon-dev"', verification_profile)
        self.assertIn(
            'profile paintedwolf-verification-wea-sidecar "/var/runner/temp/wea-coverage/runtime/sidecar"',
            verification_profile,
        )
        self.assertNotIn("paintedwolf-e2e-sidecar", verification_profile)
        self.assertIn(
            'profile paintedwolf-e2e-sidecar "/var/cache/pw/artifacts/e2e-state/**/runtime/sidecar"',
            e2e_profile,
        )
        self.assertNotIn("paintedwolf-verification-sidecar", e2e_profile)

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
                self.assertIn(f'profile paintedwolf-go-test "{expected_root}/**/*.test"', rendered)
                self.assertIn(f'profile paintedwolf-smoke "{expected_root}/**/lycaon-smoke-bin-*/lycaon"', rendered)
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
