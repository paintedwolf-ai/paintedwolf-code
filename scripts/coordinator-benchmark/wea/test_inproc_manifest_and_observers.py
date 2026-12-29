"""Unit tests for WEA in-process manifest Go result binding and host process table observer."""

from __future__ import annotations

import json
import pathlib
import subprocess
import tempfile
import unittest
from unittest.mock import patch

from wea import observers
from wea.inproc_manifest import (
    bind_manifest_to_go_results,
    normalize_go_package,
    normalize_go_selector,
    parse_go_test_json,
    verify_go_test_selectors_in_overlays,
)
from wea.test_native_sidecar_coverage import INPROC_MANIFEST_FILES, verify_inproc_go_results


class TestReadHostProcessTableErrors(unittest.TestCase):
    def test_no_such_process_exit_1_empty_stderr_is_available_and_missing(self) -> None:
        completed = subprocess.CompletedProcess(args=["ps"], returncode=1, stdout="", stderr="")
        with patch.object(observers.subprocess, "run", return_value=completed):
            res = observers.read_host_process_table([999999])
        self.assertTrue(res["available"])
        self.assertEqual(res["alive"], {})
        self.assertEqual(res["missing"], [999999])

    def test_failed_ps_exit_1_with_stderr_is_unavailable(self) -> None:
        completed = subprocess.CompletedProcess(
            args=["ps"], returncode=1, stdout="", stderr="ps: illegal option -- z\n"
        )
        with patch.object(observers.subprocess, "run", return_value=completed):
            res = observers.read_host_process_table([4242])
        self.assertFalse(res["available"])
        self.assertEqual(res["missing"], [])
        self.assertIn("illegal option", res["error"])
        self.assertEqual(res["returncode"], 1)

    def test_failed_ps_nonzero_exit_code_2_is_unavailable(self) -> None:
        completed = subprocess.CompletedProcess(args=["ps"], returncode=2, stdout="", stderr="")
        with patch.object(observers.subprocess, "run", return_value=completed):
            res = observers.read_host_process_table([4242])
        self.assertFalse(res["available"])
        self.assertEqual(res["missing"], [])
        self.assertEqual(res["returncode"], 2)

    def test_missing_ps_binary_oserror_is_unavailable(self) -> None:
        with patch.object(observers.subprocess, "run", side_effect=FileNotFoundError("ps not found")):
            res = observers.read_host_process_table([4242])
        self.assertFalse(res["available"])
        self.assertEqual(res["missing"], [])
        self.assertIn("ps not found", res["error"])

    def test_live_pid_row_is_available_and_alive(self) -> None:
        completed = subprocess.CompletedProcess(
            args=["ps"], returncode=0, stdout="  4242     1 S    sidecar /usr/bin/sidecar --serve\n", stderr=""
        )
        with patch.object(observers.subprocess, "run", return_value=completed):
            res = observers.read_host_process_table([4242, 4243])
        self.assertTrue(res["available"])
        self.assertIn("4242", res["alive"])
        self.assertEqual(res["missing"], [4243])


class TestInprocManifestBindingAndOverlayScoping(unittest.TestCase):
    def test_overlay_selector_check_rejects_commented_or_wrong_parent_subtest(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            go_file = pathlib.Path(td) / "sample_test.go"
            go_file.write_text(
                "\n".join([
                    "package sample",
                    'import "testing"',
                    "func TestParentA(t *testing.T) {",
                    '\t// t.Run("commented_child", func(t *testing.T) {})',
                    '\tt.Run("real_child", func(t *testing.T) {})',
                    "}",
                    "func TestParentB(t *testing.T) {",
                    '\tt.Run("moved_child", func(t *testing.T) {})',
                    "}",
                ]),
                encoding="utf-8",
            )
            self.assertEqual(
                verify_go_test_selectors_in_overlays([go_file], ["TestParentA/real_child"]),
                [],
            )
            # Commented-out t.Run must be rejected.
            self.assertTrue(
                verify_go_test_selectors_in_overlays([go_file], ["TestParentA/commented_child"])
            )
            # Subtest inside a different parent function must be rejected.
            self.assertTrue(
                verify_go_test_selectors_in_overlays([go_file], ["TestParentA/moved_child"])
            )

    def test_go_results_binding_rejects_wrong_parent_and_skipped_child(self) -> None:
        manifest = {
            "slots": [
                {
                    "slot_id": "S1",
                    "go_package": "./test/wea",
                    "go_test_selector": "^TestParentA$/^child_one$",
                }
            ]
        }
        pkg = normalize_go_package("./test/wea")
        # Wrong parent passes with same child name -> MUST fail.
        wrong_parent = parse_go_test_json([
            json.dumps({"Package": pkg, "Test": "TestParentA", "Action": "pass"}),
            json.dumps({"Package": pkg, "Test": "TestOtherParent", "Action": "pass"}),
            json.dumps({"Package": pkg, "Test": "TestOtherParent/child_one", "Action": "pass"}),
        ])
        self.assertTrue(bind_manifest_to_go_results(manifest, wrong_parent))

        # Skipped child under right parent -> MUST fail.
        skipped_child = parse_go_test_json([
            json.dumps({"Package": pkg, "Test": "TestParentA", "Action": "pass"}),
            json.dumps({"Package": pkg, "Test": "TestParentA/child_one", "Action": "skip"}),
        ])
        self.assertTrue(bind_manifest_to_go_results(manifest, skipped_child))

        # Exact parent and parent/child passing -> succeeds.
        exact = parse_go_test_json([
            json.dumps({"Package": pkg, "Test": "TestParentA", "Action": "pass"}),
            json.dumps({"Package": pkg, "Test": "TestParentA/child_one", "Action": "pass"}),
        ])
        self.assertEqual(bind_manifest_to_go_results(manifest, exact), [])

    def test_verify_inproc_go_results_binds_all_three_manifests(self) -> None:
        wea_dir = pathlib.Path(__file__).resolve().parent
        manifests = [wea_dir / name for name in INPROC_MANIFEST_FILES]
        events = []
        seen = set()
        for mpath in manifests:
            data = json.loads(mpath.read_text(encoding="utf-8"))
            default_pkg = normalize_go_package(
                str((data.get("product_owner_source") or {}).get("go_package") or "")
            )
            for slot in data.get("scheduled_slots", data.get("slots", [])):
                pkg = normalize_go_package(str(slot.get("go_package") or default_pkg))
                parent, child = normalize_go_selector(slot["go_test_selector"])
                if (pkg, parent) not in seen:
                    seen.add((pkg, parent))
                    events.append(json.dumps({"Package": pkg, "Test": parent, "Action": "pass"}))
                if child is not None and (pkg, f"{parent}/{child}") not in seen:
                    seen.add((pkg, f"{parent}/{child}"))
                    events.append(json.dumps({"Package": pkg, "Test": f"{parent}/{child}", "Action": "pass"}))
        with tempfile.TemporaryDirectory() as td:
            receipt = pathlib.Path(td) / "go-test.json"
            receipt.write_text("\n".join(events) + "\n", encoding="utf-8")
            verify_inproc_go_results(manifests, receipt)

            # Removing one child event from the receipt must raise AssertionError.
            receipt.write_text("\n".join(events[:-1]) + "\n", encoding="utf-8")
            with self.assertRaises(AssertionError):
                verify_inproc_go_results(manifests, receipt)


if __name__ == "__main__":
    unittest.main()
