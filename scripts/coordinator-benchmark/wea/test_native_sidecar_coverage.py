"""Run the declared Workers and Approvals sidecar families during changed coverage."""

from concurrent.futures import ThreadPoolExecutor
import functools
import json
import os
from pathlib import Path
import signal
import subprocess
import sys
import tempfile
import unittest

from wea.provenance import REPO_ROOT, file_sha256, inspect_product_source
from wea.tb03_tb04_sidecar_runner import select_slots
from wea.tb07_sidecar_runner import TB07_SIDECAR_SLOT_SPECS

FAMILY_TIMEOUT_SECONDS = 2700


def verify_runtime(runtime):
    sidecar = runtime / "sidecar"
    document_core = runtime / "pw-document-core"
    receipt = runtime / "coverage-inputs.json"
    if not (os.access(sidecar, os.X_OK) and os.access(document_core, os.X_OK)
            and (runtime / "engine-root").is_dir() and receipt.is_file()):
        raise RuntimeError(f"incomplete native WEA inputs in {runtime}")
    expected = subprocess.check_output(["git", "rev-parse", "HEAD"], cwd=REPO_ROOT, text=True).strip()
    recorded = json.loads(receipt.read_text(encoding="utf-8"))
    if recorded != {"source": expected, "document_core_sha256": file_sha256(document_core)}:
        raise RuntimeError(f"native WEA document core must be built from source {expected}")
    source = inspect_product_source(engine_bin=sidecar)
    if not (source["verified"] and source["go_build_id"] and source["vcs_revision"] == expected
            and source["vcs_modified"] == "false"):
        raise RuntimeError(f"native WEA sidecar must be built from clean source {expected}")



def read_slot_receipt(path, output):
    path = Path(path).resolve()
    if not path.is_relative_to(Path(output).resolve()):
        return {}
    try:
        return json.loads(path.read_text(encoding="utf-8"))
    except (OSError, ValueError):
        return {}


def failed_family_checks(summary, output):
    checks = {}
    for result in summary.get("results", []):
        if result["passed"]:
            continue
        receipt = read_slot_receipt(result["receipt"], output)
        verdict = receipt.get("verdict", {})
        names = [failure["name"] for failure in verdict.get("failures", [])]
        checks[result["slot_id"]] = {"state": result["status"], "failed_checks": names}
    for result in summary.get("failed_slots", []):
        slot = result["slot_id"]
        receipt = read_slot_receipt(Path(output) / "receipts" / f"{slot}.json", output)
        typed = receipt.get("typed_result", {})
        checkpoint_states = {
            name: {key: value[key] for key in ("asked", "timed_out") if key in value}
            for name, value in typed.items()
            if isinstance(value, dict) and ("asked" in value or "timed_out" in value)
        }
        observed = {
            name: value
            for name, value in {**typed, **receipt.get("independent_observation", {})}.items()
            if isinstance(value, (bool, int))
        }
        checks[slot] = {"failed_checks": result["failure_reasons"], "checkpoints": checkpoint_states, "observed": observed}
    return checks


def run_family(runner, family, family_flag, binary_flag, output_flag, summary_name, expected_count, runtime):
    with tempfile.TemporaryDirectory(prefix=f"wea-coverage-{family.lower()}-") as output:
        command = [sys.executable, str(Path(__file__).with_name(runner)), family_flag, family,
                   binary_flag, str(runtime / "sidecar"), "--engine-root", str(runtime / "engine-root"),
                   output_flag, output]
        with subprocess.Popen(command, cwd=REPO_ROOT, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                              text=True, start_new_session=True) as process:
            try:
                stdout, stderr = process.communicate(timeout=FAMILY_TIMEOUT_SECONDS)
            except subprocess.TimeoutExpired:
                try:
                    os.killpg(process.pid, signal.SIGKILL)
                except ProcessLookupError:
                    pass
                process.communicate()
                raise AssertionError(f"native WEA {family} exceeded {FAMILY_TIMEOUT_SECONDS} seconds") from None
        summary_path = Path(output) / summary_name
        summary = json.loads(summary_path.read_text(encoding="utf-8")) if summary_path.exists() else {}
        if process.returncode or summary.get("passed_count", summary.get("passed")) != expected_count:
            details = json.dumps(failed_family_checks(summary, output), sort_keys=True)
            raise AssertionError(f"native WEA {family} failed the {expected_count}-case batch: {details}"
                                 f"\n{stdout}\n{stderr}")


def run_batches(batches):
    runtime = Path(os.environ.get("PW_WEA_COVERAGE_STATE", "")) / "runtime"
    if not runtime.is_absolute():
        raise RuntimeError("native WEA coverage requires prepared PW_WEA_COVERAGE_STATE")
    verify_runtime(runtime)
    failures = []
    with ThreadPoolExecutor(max_workers=3) as executor:
        for task in [executor.submit(run, runtime) for run in batches]:
            try:
                task.result()
            except AssertionError as error:
                failures.append(str(error))
    if failures:
        raise AssertionError("\n".join(failures))


class FailedFamilyTests(unittest.TestCase):
    def test_a_failed_slot_names_what_it_observed_and_the_call_that_got_no_turn(self):
        slot = "A02-07-scope-chat-revoked-reasks"
        with tempfile.TemporaryDirectory() as output:
            receipts = Path(output) / "receipts"
            receipts.mkdir()
            (receipts / f"{slot}.json").write_text(json.dumps({
                "typed_result": {"grants_before_revoke": 1, "asked_after_revoke": False,
                                 "call": {"asked": False, "timed_out": True, "plan_id": "plan"}},
                "independent_observation": {"fixture_arrivals_delta": 0, "marker_path": "notes.txt"},
            }))
            checks = failed_family_checks({"failed_slots": [{"slot_id": slot, "failure_reasons": ["assertion_failed"]}]}, output)
        self.assertEqual(checks[slot], {
            "failed_checks": ["assertion_failed"],
            "checkpoints": {"call": {"asked": False, "timed_out": True}},
            "observed": {"grants_before_revoke": 1, "asked_after_revoke": False, "fixture_arrivals_delta": 0},
        })


def load_tests(loader, tests, pattern):
    selected = set(os.environ.get("PW_WEA_COVERAGE_SELECTION", "").split(","))
    batches = []
    if "workers" in selected:
        slots = select_slots()
        for family in sorted({spec.family for spec in slots}):
            count = sum(spec.family == family for spec in slots)
            run = functools.partial(run_family, "tb03_tb04_sidecar_runner.py", family,
                                    "--family", "--engine", "--out", "summary.json", count)
            batches.append(run)
    if "approvals" in selected:
        for family in sorted({spec["family"] for spec in TB07_SIDECAR_SLOT_SPECS}):
            count = sum(spec["family"] == family for spec in TB07_SIDECAR_SLOT_SPECS)
            run = functools.partial(run_family, "tb07_sidecar_runner.py", family,
                                    "--families", "--engine-bin", "--out-dir", "tb07_sidecar_summary.json", count)
            batches.append(run)
    if batches:
        def run_selected_batches():
            run_batches(batches)

        tests.addTest(unittest.FunctionTestCase(run_selected_batches, description="native WEA sidecar families"))
    return tests
