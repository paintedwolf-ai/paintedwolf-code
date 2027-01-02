"""Qualify the workbook workload and its performance report through their CLI entry points."""

from collections import Counter
import json
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import unittest

from openpyxl import load_workbook
import yaml


HERE = Path(__file__).resolve().parent
FIXTURES = HERE / "fixtures"


def perf_receipt(
    label,
    goos,
    backend,
    cold,
    warm,
    *,
    image="original",
    clean=True,
    revision="fixture-revision",
    cpu_info="fixture CPU",
    host_id="0123456789abcdef",
    git_dirty=False,
):
    receipt = {
        "schema_version": "portable-python.py06-perf/v1",
        "config_label": label,
        "goos": goos,
        "platform": {"darwin": "macOS arm64", "linux": "Linux amd64"}[goos],
        "selected_backend": backend,
        "default_backend_used": backend == "native-aot",
        "image_variant": image,
        "image_id": f"image-{image}",
        "revision": revision,
        "toolchain": "go-test-fixture",
        "signing_flags": "fixture",
        "cpu_info": cpu_info,
        "host_load_before": "0.01",
        "binary_size_bytes": 1024**2,
        "summary": {
            "cold_service_init_median_ms": 25,
            "cold_launch_to_first_result_median_ms": cold + 25,
            "cold_tool_latency_median_ms": cold,
            "warm_tool_latency_median_ms": warm,
            "warm_guest_work_median": 1200,
            "warm_host_work_median": 3,
            "warm_peak_memory_pages_median": 16,
            "warm_peak_memory_bytes_median": 1024**2,
            "warm_phases_median": {
                "yaml_import_ms": 1,
                "openpyxl_import_ms": 3,
                "yaml_parse_ms": 2,
                "workbook_build_save_ms": 8,
                "workbook_reopen_verify_ms": 5,
            },
        },
        "cold_runs": [{"service_init_ms": 25, "tool_latency_ms": cold, "clean_completion": clean}],
        "warm_runs": [{"tool_latency_ms": warm, "clean_completion": clean}],
    }
    if host_id is not None:
        receipt["host_id"] = host_id
    if git_dirty is not None:
        receipt["git_dirty"] = git_dirty
    return receipt


class WorkbookFixtureTest(unittest.TestCase):
    def test_workload_reopens_the_frozen_workbook_and_reports_each_phase(self):
        with tempfile.TemporaryDirectory() as temporary:
            workspace = Path(temporary)
            config_dir = workspace / "config"
            config_dir.mkdir()
            config = config_dir / "repos.yaml"
            shutil.copyfile(FIXTURES / "repos.yaml", config)
            repos = yaml.safe_load(config.read_text(encoding="utf-8"))["repos"]

            result = subprocess.run(
                [sys.executable, str(FIXTURES / "workbook.py")],
                cwd=workspace,
                capture_output=True,
                text=True,
                check=True,
            )
            phases = [line.split() for line in result.stdout.splitlines() if line.startswith("PHASE ")]
            self.assertEqual([phase[1] for phase in phases], [
                "start", "yaml_imported", "openpyxl_imported", "yaml_loaded", "saved", "end",
            ])
            marks = [float(phase[2]) for phase in phases]
            self.assertEqual(marks, sorted(marks))
            self.assertIn(f"repos rows: {len(repos)} freeze: A2 | A2", result.stdout)

            workbook = load_workbook(workspace / "repositories.xlsx")
            self.addCleanup(workbook.close)
            self.assertEqual(workbook.sheetnames, ["repositories", "counts_by_split_language"])
            entries, counts = workbook.worksheets
            self.assertEqual((entries.freeze_panes, counts.freeze_panes), ("A2", "A2"))
            self.assertEqual(tuple(entries.values), (
                ("name", "language", "split", "license", "pinned_commit"),
                *((r["name"], r["language"], r["split"], r["spdx"], r["commit"]) for r in repos),
            ))
            split_language = Counter((r["split"], r["language"]) for r in repos)
            totals = Counter(r["split"] for r in repos)
            self.assertEqual(list(counts.values), [
                ("split", "language", "count"),
                *((split, language, n) for (split, language), n in sorted(split_language.items())),
                (None, None, None),
                ("split", "count", None),
                *((split, n, None) for split, n in sorted(totals.items())),
            ])


class BenchmarkSummaryTest(unittest.TestCase):
    def invoke(self, *args):
        return subprocess.run(
            [sys.executable, str(HERE / "summarize.py"), *map(str, args)],
            capture_output=True,
            text=True,
            check=True,
        ).stdout

    def test_command_reports_matching_controls_and_rejects_contaminated_runs(self):
        with tempfile.TemporaryDirectory() as temporary:
            receipts_dir = Path(temporary) / "receipts"
            receipts_dir.mkdir()
            report = Path(temporary) / "summary.md"
            rows = [
                perf_receipt("mac-baseline", "darwin", "wazero", 30000, 25000),
                perf_receipt("mac-fast", "darwin", "native-aot", 5500, 5000),
                perf_receipt("mac-slow", "darwin", "native-aot", 6000, 5100),
                perf_receipt("linux-baseline", "linux", "wazero", 1000, 500),
                perf_receipt("linux-pass", "linux", "native-aot", 1100, 550),
                perf_receipt("linux-dirty", "linux", "native-aot", 1050, 500, clean=False),
                perf_receipt("linux-missing", "linux", "native-aot", 1050, 500, image="repacked"),
            ]
            rows[1]["native_engine"] = {
                "engine_tag": "fixture-engine", "source_commit": "fixture-commit",
                "abi_version": 1, "import_count": 43, "wabt_version": "fixture-wabt",
            }
            rows[1]["engine_sha256"] = "0123456789abcdef" * 4
            for index, receipt in enumerate(rows):
                (receipts_dir / f"{index}.json").write_text(json.dumps(receipt), encoding="utf-8")
            (receipts_dir / "unrelated.json").write_text('{"schema_version":"unrelated"}', encoding="utf-8")
            (receipts_dir / "partial.json").write_text("{", encoding="utf-8")

            self.assertEqual(self.invoke(receipts_dir, "--out", report), "")
            markdown = report.read_text(encoding="utf-8")
            self.assertIn("Warm Phase Breakdown", markdown)
            self.assertIn("Native Engine:** `fixture-engine`", markdown)
            self.assertIn("lib SHA-256 `0123456789abcdef...`", markdown)
            self.assertIn("1,200 | 3 | 16p (1.00 MiB)", markdown)
            self.assertIn("speedup `5.00x` (`>= 5.0x`: True) -> **PASS**", markdown)
            self.assertIn("speedup `4.90x` (`>= 5.0x`: False) -> **FAIL**", markdown)
            self.assertIn("within 10%: True, parity=True -> **PASS (SHIP_NATIVE_AOT_DEFAULT)**", markdown)
            self.assertIn("within 10%: True, parity=False -> **FAIL (REVERT_TO_LINUX_WAZERO_DEFAULT)**", markdown)
            self.assertIn("Missing same-variant wazero control (`repacked`)", markdown)
            self.assertNotIn("unrelated", markdown)

    def test_single_receipt_leaves_both_platform_gates_pending(self):
        with tempfile.TemporaryDirectory() as temporary:
            receipt = Path(temporary) / "control.json"
            receipt.write_text(json.dumps(perf_receipt("control", "linux", "wazero", 1000, 500)), encoding="utf-8")
            markdown = self.invoke(receipt)
            self.assertIn("Awaiting complete baseline + native-aot receipts", markdown)
            self.assertIn("Awaiting complete wazero control + native-aot receipts", markdown)

    def test_rejects_dirty_missing_provenance_or_mismatched_control(self):
        with tempfile.TemporaryDirectory() as temporary:
            receipts_dir = Path(temporary) / "receipts"
            receipts_dir.mkdir()
            rows = [
                perf_receipt("mac-dirty-ctrl", "darwin", "wazero", 30000, 25000, clean=False),
                perf_receipt("mac-foreign-rev-ctrl", "darwin", "wazero", 30000, 25000, revision="other-rev"),
                perf_receipt("mac-missing-host-ctrl", "darwin", "wazero", 30000, 25000, host_id=None),
                perf_receipt("mac-missing-dirty-ctrl", "darwin", "wazero", 30000, 25000, git_dirty=None),
                perf_receipt("mac-cand", "darwin", "native-aot", 4000, 4000),
                perf_receipt("linux-dirty-ctrl", "linux", "wazero", 1000, 500, git_dirty=True),
                perf_receipt("linux-other-host-ctrl", "linux", "wazero", 1000, 500, host_id="fedcba9876543210"),
                perf_receipt("linux-other-cpu-ctrl", "linux", "wazero", 1000, 500, cpu_info="other CPU"),
                perf_receipt("linux-cand", "linux", "native-aot", 1000, 500),
            ]
            for index, receipt in enumerate(rows):
                (receipts_dir / f"{index}.json").write_text(json.dumps(receipt), encoding="utf-8")
            markdown = self.invoke(receipts_dir)
            self.assertIn("Missing clean matching wazero control", markdown)
            self.assertIn("Missing same-variant wazero control (`original`)", markdown)
            self.assertNotIn("-> **PASS", markdown)

    def test_rejects_receipt_without_warm_runs(self):
        with tempfile.TemporaryDirectory() as temporary:
            receipts_dir = Path(temporary) / "receipts"
            receipts_dir.mkdir()
            mac_ctrl = perf_receipt("mac-baseline", "darwin", "wazero", 30000, 25000)
            mac_cand = perf_receipt("mac-no-warm", "darwin", "native-aot", 4000, 4000)
            mac_cand["warm_runs"] = []
            linux_ctrl = perf_receipt("linux-no-warm-ctrl", "linux", "wazero", 1000, 500)
            linux_ctrl["warm_runs"] = []
            linux_cand = perf_receipt("linux-cand", "linux", "native-aot", 1000, 500)
            for index, receipt in enumerate((mac_ctrl, mac_cand, linux_ctrl, linux_cand)):
                (receipts_dir / f"{index}.json").write_text(json.dumps(receipt), encoding="utf-8")
            markdown = self.invoke(receipts_dir)
            self.assertIn("`mac-no-warm` vs `mac-baseline`", markdown)
            self.assertIn("-> **FAIL**", markdown)
            self.assertIn("Missing same-variant wazero control (`original`)", markdown)
            self.assertNotIn("-> **PASS", markdown)
