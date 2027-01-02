"""Only actual selected product probes can produce a passed installed case."""
import copy
import hashlib
import io
import json
from pathlib import Path
import platform
import sys
from types import SimpleNamespace
import tempfile
import unittest
from unittest.mock import patch

from scripts.linux_release.installed_cases import products
from scripts.linux_release.installed_cases.process import probe_path, run
from scripts.linux_release.campaign.runtime import file_identity


class InstalledProductTests(unittest.TestCase):
    def binding(self):
        binary = "/nix/store/" + "0" * 32 + "-application/lib/painted-wolf-code/engine-root/bundled/opengrep"
        root = binary.partition("/engine-root")[0]
        return {"source_commit": "a" * 40, "install_root": root,
                "artifact": {"architecture": "amd64", "identity": {"store_path": root.partition("/lib/")[0]}},
                "images": {binary: {"sha256": "b" * 64, "bytes": 4096}}}

    def report(self, binding):
        return {"schema_version": 1, "status": "passed", "goos": "linux", "goarch": "amd64",
                "engine_root": binding["install_root"] + "/engine-root", "confined": True,
                "binary": next(iter(binding["images"])), "binary_sha256": "b" * 64, "binary_bytes": 4096,
                "cases": [{"file": file, "passed": True, "findings": count}
                          for file, count in sorted(products.SCANNER_EXPECTED_FINDINGS.items())]}

    def test_scanner_requires_actual_confined_native_identity_and_all_product_cases(self):
        binding = self.binding()
        report = self.report(binding)
        self.assertEqual(products.scanner_report(json.dumps(report).encode(), binding), report)
        for field, value in [("status", "unverified"), ("confined", False), ("goarch", "arm64"),
                             ("binary_sha256", "c" * 64), ("binary", "/unrelated/scanner"),
                             ("cases", report["cases"][:-1]), ("schema_version", True)]:
            changed = {**report, field: value}
            with self.subTest(field=field), self.assertRaises(ValueError):
                products.scanner_report(json.dumps(changed).encode(), binding)
        contradictory = copy.deepcopy(report)
        for entry in contradictory["cases"]:
            if entry["file"] == "main.rs":
                entry["findings"] = 0
        with self.assertRaises(ValueError):
            products.scanner_report(json.dumps(contradictory).encode(), binding)
        report["cases"][0]["passed"] = False
        with self.assertRaises(ValueError):
            products.scanner_report(json.dumps(report).encode(), binding)

    def test_scanner_expected_findings_come_from_go_fixture_contract(self):
        self.assertTrue(
            hasattr(products, "load_scanner_expected_findings"),
            "products.py must derive SCANNER_EXPECTED_FINDINGS from lycaon/internal/scan/installed/fixtures.go",
        )
        go_fixtures = Path(__file__).resolve().parents[4] / "lycaon/internal/scan/installed/fixtures.go"
        self.assertEqual(products.SCANNER_EXPECTED_FINDINGS, products.load_scanner_expected_findings(go_fixtures))
        with tempfile.TemporaryDirectory() as directory:
            mutated = Path(directory) / "fixtures.go"
            mutated.write_text(
                go_fixtures.read_text().replace(
                    '"opengrep:lycaon.javascript.code-injection", 2',
                    '"", 0',
                )
            )
            derived = products.load_scanner_expected_findings(mutated)
            self.assertEqual(derived["app.vue"], 0)
            self.assertEqual(derived["main.rs"], 1)

            # A row split across two lines must not be silently skipped.
            multiline = Path(directory) / "multiline.go"
            multiline.write_text(
                go_fixtures.read_text().replace(
                    '{"app.vue", ',
                    '{\n\t"app.vue", ',
                )
            )
            with self.assertRaisesRegex(ValueError, "parse|row|fixture"):
                products.load_scanner_expected_findings(multiline)

            # A duplicate filename entry in the Go table must be refused.
            duplicate = Path(directory) / "duplicate.go"
            duplicate.write_text(
                go_fixtures.read_text().replace(
                    '\t{".semgrepignore", "ignored.vue\\n", "", 0},\n',
                    '\t{".semgrepignore", "ignored.vue\\n", "", 0},\n\t{"app.vue", "", "", 0},\n',
                )
            )
            with self.assertRaisesRegex(ValueError, "duplicate"):
                products.load_scanner_expected_findings(duplicate)

    def test_missing_driver_never_invokes_a_command_or_passes(self):
        with patch.object(products, "run") as execute:
            result = products.execute({}, "vault", "service-and-password-onboarding", Path("unused"))
        self.assertEqual(result["status"], "unverified")
        execute.assert_not_called()

    def test_refused_guest_never_launches_product(self):
        with patch.object(products, "require_owned_guest", side_effect=ValueError("not owned")), patch.object(products, "run") as execute:
            with self.assertRaises(ValueError):
                products.execute(self.binding(), "documents", "helper-startup", Path("unused"))
        execute.assert_not_called()

    def test_product_execution_retains_exact_logs_and_cannot_substitute_a_proof_only_command(self):
        binding = self.binding()
        response = {"exit_code": 0, "timed_out": False, "output_limit": False,
                    "stdout": json.dumps(self.report(binding)).encode(), "stderr": b"diagnostic"}
        with tempfile.TemporaryDirectory() as directory, patch.object(products, "require_owned_guest"), patch.object(
                products, "run", return_value=copy.deepcopy(response)) as execute:
            root = Path(directory)
            result = products.execute(binding, "documents", "pinned-scanner-execution", root)
            self.assertEqual(result["status"], "passed")
            self.assertEqual(execute.call_args.args[2], ["scan", "engines", "verify-installed", "--root", binding["install_root"] + "/engine-root"])
            for item in result["evidence"]:
                self.assertEqual(hashlib.sha256((root / item["path"]).read_bytes()).hexdigest(), item["sha256"])
            record = json.loads((root / result["evidence"][-1]["path"]).read_text())
            self.assertEqual(record["artifact"], binding["artifact"])

    def test_failure_timeout_output_limit_and_incomplete_report_keep_evidence_and_fail(self):
        for outcome in [{"exit_code": 1}, {"timed_out": True}, {"output_limit": True}, {"stdout": b"{}"}]:
            response = {"exit_code": 0, "timed_out": False, "output_limit": False,
                        "stdout": json.dumps(self.report(self.binding())).encode(), "stderr": b"diagnostic", **outcome}
            with self.subTest(outcome=outcome), tempfile.TemporaryDirectory() as directory, patch.object(
                    products, "require_owned_guest"), patch.object(products, "run", return_value=response):
                result = products.execute(self.binding(), "documents", "pinned-scanner-execution", Path(directory))
                self.assertEqual(result["status"], "failed")
                self.assertEqual(len(result["evidence"]), 3)

    def test_descriptor_replacement_refuses_before_exec(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "pw"
            path.write_bytes(b"replaced native image")
            info = path.stat()
            binding = {"images": {str(path): {"sha256": "0" * 64, "bytes": info.st_size,
                       "mode": info.st_mode & 0o777, "device": info.st_dev, "inode": info.st_ino}}}
            with patch("scripts.linux_release.installed_cases.process.platform.system", return_value="Linux"), patch(
                    "scripts.linux_release.installed_cases.process.unchanged", return_value=path), patch(
                    "scripts.linux_release.installed_cases.process.subprocess.Popen") as execute:
                with self.assertRaisesRegex(ValueError, "descriptor"):
                    run(binding, "pw", ["diagnostics", "document-core"])
            execute.assert_not_called()

    def test_native_descriptor_process_completes_and_bounds_timeout_and_output(self):
        if platform.system() != "Linux":
            with self.assertRaisesRegex(ValueError, "require Linux"):
                run({}, "pw", [])
            return
        path = Path(sys.executable).resolve()
        identity = file_identity(path)
        identity.pop("header")
        binding = {"images": {str(path): identity}}
        with patch("scripts.linux_release.installed_cases.process.unchanged", return_value=path):
            result = run(binding, "pw", ["-I", "-c", "import sys; print('completed'); print('diagnostic',file=sys.stderr)"])
            self.assertEqual(result["exit_code"], 0)
            self.assertEqual(result["stdout"], b"completed\n")
            self.assertEqual(result["stderr"], b"diagnostic\n")
            self.assertFalse(result["timed_out"] or result["output_limit"])
            result = run(binding, "pw", ["-I", "-c", "import time; time.sleep(30)"], timeout=0.05)
            self.assertTrue(result["timed_out"])
            with patch("scripts.linux_release.installed_cases.process.LIMIT", 1024):
                result = run(binding, "pw", ["-I", "-c", "print('x'*2048)"])
            self.assertTrue(result["output_limit"])

    def test_nixos_root_controlled_symlink_marker_is_supported_but_root_execution_is_refused(self):
        binding = self.binding()
        with tempfile.TemporaryDirectory() as directory:
            physical = Path(directory) / "actual"
            physical.write_text(json.dumps({"format_version": 1, "desktop": "gnome", "package": binding["artifact"]["identity"]["store_path"]}))
            marker = Path(directory) / "declaration"
            marker.symlink_to(physical)
            info = SimpleNamespace(st_uid=0, st_mode=0o100444, st_size=physical.stat().st_size)
            with patch.object(Path, "lstat", return_value=info), patch.object(Path, "resolve", return_value=physical), patch.object(
                    Path, "stat", return_value=info), patch("os.getuid", return_value=1000):
                self.assertEqual(products.require_owned_guest(binding, marker)["desktop"], "gnome")
                native = dict(binding, install_root="/opt/painted-wolf-code", artifact={"identity": {"kind": "file"}})
                selected = {"format_version": 1, "desktop": "gnome", "package": native["install_root"]}
                for invalid in (None, "", " ", "/opt/other", binding["artifact"]["identity"]["store_path"]):
                    physical.write_text(json.dumps(dict(selected, package=invalid)))
                    with self.subTest(package=invalid), self.assertRaises(ValueError):
                        products.require_owned_guest(native, marker)
                physical.write_text(json.dumps(selected))
                self.assertEqual(products.require_owned_guest(native, marker), selected)
            with patch.object(Path, "lstat", return_value=info), patch.object(Path, "resolve", return_value=physical), patch.object(
                    Path, "stat", return_value=info), patch("os.getuid", return_value=0):
                with self.assertRaises(ValueError):
                    products.require_owned_guest(native, marker)

    def test_resource_observer_resolves_in_root_symlink_and_refuses_escape(self):
        with tempfile.TemporaryDirectory() as directory:
            root = (Path(directory) / "install").resolve()
            target = root / "engine-root/gitengine/libexec/git-core/git"
            target.parent.mkdir(parents=True)
            target.write_bytes(b"#!/bin/sh\nexit 0\n")
            target.chmod(0o755)
            link = root / "engine-root/gitengine/bin/git"
            link.parent.mkdir(parents=True)
            link.symlink_to("../libexec/git-core/git")
            identity = file_identity(target)
            identity.pop("header")
            binding = {"install_root": str(root), "images": {str(target): identity}}
            self.assertEqual(probe_path(binding, "git-observer"), target)
            outside = (Path(directory) / "outside").resolve()
            outside.write_bytes(b"#!/bin/sh\nexit 0\n")
            outside.chmod(0o755)
            link.unlink()
            link.symlink_to(outside)
            with self.assertRaisesRegex(ValueError, "escapes"):
                probe_path(binding, "git-observer")

    def test_ocr_observer_passes_shipped_tessdata_prefix_and_omp_thread_limit(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory).resolve()
            binary = root / "engine-root/ocr/bin/tesseract"
            binary.parent.mkdir(parents=True)
            binary.write_bytes(b"#!/bin/sh\nexit 0\n")
            binary.chmod(0o755)
            identity = file_identity(binary)
            identity.pop("header")
            binding = {"install_root": str(root), "images": {str(binary): identity}}
            captured_env = {}

            class DummyProcess:
                pid = 4242
                returncode = 0
                def __init__(self):
                    self.stdout = io.BytesIO(b"")
                    self.stderr = io.BytesIO(b"")
                def poll(self): return 0
                def wait(self, timeout=None): return 0

            def fake_popen(_args, **kwargs):
                captured_env.update(kwargs["env"])
                return DummyProcess()

            with patch("scripts.linux_release.installed_cases.process.platform.system", return_value="Linux"), patch(
                    "scripts.linux_release.installed_cases.process.subprocess.Popen", side_effect=fake_popen), patch(
                    "scripts.linux_release.installed_cases.process.identity", return_value={"pid": 4242, "start_time_ticks": 1}), patch(
                    "scripts.linux_release.installed_cases.process.stop_stack"):
                run(binding, "ocr-observer", ["--list-langs"])
            self.assertEqual(captured_env["TESSDATA_PREFIX"], str(root / "engine-root/ocr/tessdata"))
            self.assertEqual(captured_env["OMP_THREAD_LIMIT"], "1")

    def test_binding_with_recovery_case_input_dispatches_to_interrupted_recovery(self):
        from scripts.linux_release.installed_cases import desktop_git_recovery, interrupted_recovery
        binding = {"case_inputs": {"recovery": {"fixture": "ok"}}}
        sentinel = ({"dispatched": True}, {"stdout.log": b"ok"})
        with patch.object(interrupted_recovery, "run", return_value=sentinel) as recovery_run:
            result = desktop_git_recovery._run_interrupted_capture_and_restore(binding)
        self.assertEqual(result, sentinel)
        recovery_run.assert_called_once_with(binding)
