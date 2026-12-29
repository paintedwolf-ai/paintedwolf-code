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

from wea.inproc_manifest import bind_manifest_to_go_results, parse_go_test_json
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
        checks[slot] = {"failed_checks": result["failure_reasons"], "checkpoints": checkpoint_states}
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


INPROC_MANIFEST_FILES = (
    "tb05_inproc_manifest.json",
    "tb06_inproc_manifest.json",
    "tb07_inproc_manifest.json",
)


def verify_inproc_go_results(manifest_paths, go_json_path):
    """Bind every manifest slot's full parent and child Go test name to executed Go test JSON."""
    results_path = Path(go_json_path)
    if not results_path.is_file():
        raise AssertionError(f"missing executed Go test JSON receipt: {results_path}")
    results_by_pkg = parse_go_test_json(results_path.read_text(encoding="utf-8").splitlines())
    failures = []
    for manifest_path in manifest_paths:
        path = Path(manifest_path)
        manifest = json.loads(path.read_text(encoding="utf-8"))
        for violation in bind_manifest_to_go_results(manifest, results_by_pkg):
            failures.append(f"{path.name}: {violation}")
    if failures:
        raise AssertionError("in-process manifest Go result binding failed:\n" + "\n".join(failures))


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
    inproc_go_results = os.environ.get("PW_WEA_INPROC_GO_RESULTS", "").strip()
    if inproc_go_results:
        wea_dir = Path(__file__).resolve().parent
        manifests = [wea_dir / name for name in INPROC_MANIFEST_FILES]

        def run_inproc_manifest_binding():
            verify_inproc_go_results(manifests, inproc_go_results)

        tests.addTest(
            unittest.FunctionTestCase(run_inproc_manifest_binding, description="in-process WEA manifest Go binding")
        )
    return tests
