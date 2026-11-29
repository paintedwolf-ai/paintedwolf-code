"""Cross-platform checks for the CF09 native report boundary.

The fixture supplies desktop process outputs; native qualification still runs
the real Playwright desktop project on the matching operating system.
"""

from contextlib import ExitStack, redirect_stdout
import hashlib
import io
import json
from pathlib import Path
import subprocess
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

from catalog_feed_search.families import cf09_linux_native, cf09_macos_native


class NativeReceiptTests(unittest.TestCase):
    def run_native_fixture(self, runner, platform, shape):
        with tempfile.TemporaryDirectory() as scratch, ExitStack() as stack:
            root = Path(scratch)
            den = root / "den repo"
            specs = den / "lycaon-den" / "e2e"
            specs.mkdir(parents=True)
            engine = root / "lycaon-dev"
            engine.write_bytes(b"fixture engine")
            out = root / "evidence"
            launches, commands, requests, stopped = [], [], [], []

            def launch(argv, **kwargs):
                self.assertTrue(kwargs["start_new_session"])
                launches.append(argv)
                return SimpleNamespace(pid=len(launches))

            def urlopen(request, **kwargs):
                if isinstance(request, str):
                    self.assertTrue("/health" in request or ":1420" in request)
                    return SimpleNamespace()
                self.assertTrue(request.get_header("Authorization", "").startswith("Bearer cf09-"))
                requests.append(request)
                if request.full_url.endswith("/source/index"):
                    body = {"coverage": [{"discovery_complete": True}]}
                else:
                    self.assertEqual(request.get_method(), "POST")
                    self.assertIn("roots", json.loads(request.data))
                    body = {"id": "project-" + str(len(requests)), "roots": [{"id": "r1"}]}
                return Response(body)

            def run(argv, **kwargs):
                commands.append(argv)
                if argv[:3] == ["bun", "x", "playwright"]:
                    self.assertIn("--project=desktop", argv)
                    cfg = json.loads(Path(kwargs["env"]["CF09_RUN_CONFIG"]).read_text())
                    self.assertEqual(set(cfg["projects"]), {"incomplete", "refreshing"})
                    self.assertFalse(cfg["warming_roots"])
                    observations = [
                        {"surface": "search_stage", "state": state, "platform": platform,
                         "native_window": True, "api_response": {"issues": [{"reason": reason, "count": 1}]},
                         "coverage_note_visible": True}
                        for state, reason in (("incomplete", "catalog_bounded"),
                                              ("refreshing", "catalog_refreshing"))
                    ]
                    if shape == "missing":
                        observations.pop()
                    elif shape == "duplicate":
                        observations[1] = observations[0]
                    elif shape == "browser":
                        observations[0]["native_window"] = False
                    (out / f"raw_observations_{platform}.json").write_text(json.dumps(observations))
                elif argv[0] == "xwd" or argv[0] == "screencapture":
                    Path(argv[-1]).write_bytes(b"desktop screenshot")
                return subprocess.CompletedProcess(argv, 0, "fixture build id", "")

            class Response:
                status = 200

                def __init__(self, body=None):
                    self.body = body

                def read(self):
                    return json.dumps(self.body).encode()

                def __enter__(self):
                    return self

                def __exit__(self, *_):
                    return None

            def route(request, **kwargs):
                return Response() if isinstance(request, str) and (
                    "/health" in request or ":1420" in request
                ) else urlopen(request, **kwargs)

            stack.enter_context(patch.object(runner.subprocess, "Popen", side_effect=launch))
            stack.enter_context(patch.object(runner.subprocess, "run", side_effect=run))
            stack.enter_context(patch.object(runner.urllib.request, "urlopen", side_effect=route))
            stack.enter_context(patch.object(runner, "_stop_proc",
                                             side_effect=lambda process: stopped.append(process.pid) if process else None))
            stack.enter_context(patch.object(runner.time, "sleep"))
            stack.enter_context(redirect_stdout(io.StringIO()))
            status = runner.main(["--den-repo", str(den), "--engine-bin", str(engine),
                                  "--out-dir", str(out), "--warming-files", "5",
                                  "--slots", "search_stage:incomplete,search_stage:refreshing"])
            report_path = out / f"cf09_presentation_{platform}.json"
            report = json.loads(report_path.read_text())
            checksums = json.loads((out / "sha256_manifest.json").read_text())
            self.assertEqual(report["binary_sha256"], hashlib.sha256(engine.read_bytes()).hexdigest())
            self.assertEqual(checksums[report_path.name], hashlib.sha256(report_path.read_bytes()).hexdigest())
            self.assertEqual(len([r for r in requests if r.get_method() == "POST"]), 2)
            self.assertEqual(stopped, list(reversed(range(1, len(launches) + 1))))
            self.assertFalse(list(specs.iterdir()))
            self.assertTrue(any("playwright" in command for command in commands))
            return status, report["summary"]

    def test_native_clis_require_exactly_the_requested_passing_slots(self):
        for runner, platform in ((cf09_linux_native, "linux"), (cf09_macos_native, "macos")):
            for shape in ("valid", "missing", "duplicate", "browser"):
                with self.subTest(platform=platform, shape=shape):
                    code, summary = self.run_native_fixture(runner, platform, shape)
                    self.assertEqual(code, 0 if shape == "valid" else 1)
                    if shape == "browser":
                        self.assertEqual(summary["failed"], 1)

    def test_invalid_direct_selection_and_preexisting_spec_start_no_child(self):
        with tempfile.TemporaryDirectory() as scratch:
            root = Path(scratch)
            specs = root / "lycaon-den" / "e2e"
            specs.mkdir(parents=True)
            spec = specs / "cf09-coverage.desktop.spec.ts"
            spec.write_text("keep the existing spec")
            options = {"den_repo": root, "engine_bin": root / "engine",
                       "out_dir": root / "out", "baseline_commit": "fixture"}
            with patch.object(cf09_linux_native.subprocess, "Popen") as launch:
                with self.assertRaises(ValueError):
                    cf09_linux_native.run_linux_native(**options, slots=["files_tree:invalid"])
                with self.assertRaises(FileExistsError):
                    cf09_linux_native.run_linux_native(**options, slots=["files_tree:warming"])
                launch.assert_not_called()
            self.assertEqual(spec.read_text(), "keep the existing spec")
