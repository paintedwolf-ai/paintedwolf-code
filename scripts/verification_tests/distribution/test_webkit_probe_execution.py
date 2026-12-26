import os
from pathlib import Path
import subprocess
import tempfile
import unittest


ROOT = Path(__file__).resolve().parents[3]


class WebKitProbeTests(unittest.TestCase):
    def probe(self, status, hosted=True):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            for name, body in {"uname": "echo Darwin", "cargo": f"exit {status}"}.items():
                executable = root / name
                executable.write_text(f"#!/bin/sh\n{body}\n")
                executable.chmod(0o755)
            summary = root / "summary.md"
            environment = {**os.environ, "PATH": f"{root}:{os.environ['PATH']}",
                           "GITHUB_ACTIONS": "true" if hosted else "false",
                           "GITHUB_STEP_SUMMARY": str(summary)}
            result = subprocess.run(["bash", str(ROOT / "scripts/den-webkit-scroll.sh"), "--supervised"],
                                    env=environment, capture_output=True, text=True)
            return result, summary.read_text() if summary.exists() else ""

    def test_absent_scrolling_thread_reports_unexecuted_scenarios(self):
        result, summary = self.probe(3)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("::notice", result.stdout)
        self.assertIn("**skipped**", summary)
        self.assertIn("./task den:webkit:scroll", summary)

    def test_probe_failure_does_not_become_a_supported_skip(self):
        for status in [1, 2, 7]:
            with self.subTest(status=status):
                result, summary = self.probe(status)
                self.assertEqual(result.returncode, status, result.stderr)
                self.assertNotIn("::notice", result.stdout)
                self.assertEqual(summary, "")

    def test_local_skip_does_not_write_hosted_evidence(self):
        result, summary = self.probe(3, hosted=False)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(summary, "")


class WebKitAtspiPrepareTests(unittest.TestCase):
    def prepare(self, build_status, *, with_progress=True):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            podman = f"""case "$1" in
  info) exit 0 ;;
  image) exit 1 ;;
  build)
    echo "STEP 1/2: FROM fedora:44"
    echo "Error: mirror returned 503 Service Unavailable" >&2
    exit {build_status}
    ;;
  *) exit 1 ;;
esac"""
            go_stub = 'while [ "$1" != "-o" ]; do shift; done; printf "#!/bin/sh\\nexit 0\\n" > "$2"; chmod +x "$2"'
            for name, body in {"uname": "echo Linux", "podman": podman, "go": go_stub}.items():
                executable = root / name
                executable.write_text(f"#!/bin/sh\n{body}\n")
                executable.chmod(0o755)
            environment = {**os.environ, "PATH": f"{root}:{os.environ['PATH']}"}
            progress = root / "progress.log"
            if with_progress:
                environment["PW_TEST_STAGE_PROGRESS"] = str(progress)
            else:
                environment.pop("PW_TEST_STAGE_PROGRESS", None)
            result = subprocess.run(
                ["bash", str(ROOT / "scripts/den-webkit-atspi.sh"), "--supervised", "--prepare", "2.54"],
                env=environment, capture_output=True, text=True,
            )
            return result, progress.read_text() if progress.exists() else ""

    def test_failed_image_build_surfaces_output_with_progress_log(self):
        result, progress = self.prepare(125, with_progress=True)
        self.assertEqual(result.returncode, 2, result.stderr)
        self.assertIn("STEP 1/2: FROM fedora:44", result.stderr)
        self.assertIn("Error: mirror returned 503 Service Unavailable", result.stderr)
        self.assertIn("could not build the WebKitGTK 2.54 image", result.stderr)
        self.assertIn("Error: mirror returned 503 Service Unavailable", progress)

    def test_failed_image_build_surfaces_output_without_progress_log(self):
        result, progress = self.prepare(125, with_progress=False)
        self.assertEqual(result.returncode, 2, result.stderr)
        self.assertIn("STEP 1/2: FROM fedora:44", result.stderr)
        self.assertIn("Error: mirror returned 503 Service Unavailable", result.stderr)
        self.assertIn("could not build the WebKitGTK 2.54 image", result.stderr)
        self.assertEqual(progress, "")

    def test_successful_image_build_keeps_logs_in_progress_only(self):
        result, progress = self.prepare(0, with_progress=True)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("WebKitGTK 2.54 image ready", result.stdout)
        self.assertNotIn("STEP 1/2: FROM fedora:44", result.stdout)
        self.assertNotIn("STEP 1/2: FROM fedora:44", result.stderr)
        self.assertIn("STEP 1/2: FROM fedora:44", progress)
