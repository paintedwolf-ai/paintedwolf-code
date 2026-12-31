#!/usr/bin/env python3
"""Negative-control and identity-verification tests for run-paired.sh --mode compare."""

import json
import os
import subprocess
import tempfile
import unittest
from pathlib import Path

SCRIPT_DIR = Path(__file__).resolve().parent
REPO_ROOT = SCRIPT_DIR.parents[2]
RUN_PAIRED = SCRIPT_DIR / "run-paired.sh"


def make_fake_staged_root(root: Path, image_id: str, lib_bytes: bytes) -> None:
    img_dir = root / "portable-python" / "image"
    eng_dir = root / "portable-python" / "engine"
    img_dir.mkdir(parents=True, exist_ok=True)
    eng_dir.mkdir(parents=True, exist_ok=True)
    (img_dir / "image-manifest.json").write_text(
        json.dumps({"image_id": image_id, "cpython_wasm_sha256": "deadbeef"}) + "\n",
        encoding="utf-8",
    )
    (eng_dir / "artifact-manifest.json").write_text(
        json.dumps({"engine_tag": "pw-cpython-wasi-engine-v0.2.0", "source_commit": "a40127b0", "cpython_wasm_sha256": "deadbeef"}) + "\n",
        encoding="utf-8",
    )
    (eng_dir / "libpw_cpython_wasi.so").write_bytes(lib_bytes)


class PairedCompareIdentityControlsTest(unittest.TestCase):
    def test_same_root_fails_closed(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            root_a = t / "root-a"
            out_dir = t / "out"
            make_fake_staged_root(root_a, "pp-cpython-3.12.0-wasi-aaa", b"engine-bytes-v1")
            proc = subprocess.run(
                [
                    "bash",
                    str(RUN_PAIRED),
                    "--mode", "compare",
                    "--check-identities-only",
                    "--repo-root", str(REPO_ROOT),
                    "--out-dir", str(out_dir),
                    "--baseline-dir", str(root_a),
                    "--candidate-dir", str(root_a),
                    "--baseline-product-rev", "rev-a",
                    "--candidate-product-rev", "rev-b",
                ],
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertNotEqual(proc.returncode, 0, "same staged root must fail closed")
            self.assertIn("SAME staged engine root", proc.stderr)

    def test_distinct_dirs_with_identical_digests_fail_closed(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            root_a = t / "root-a"
            root_b = t / "root-b"
            out_dir = t / "out"
            make_fake_staged_root(root_a, "pp-cpython-3.12.0-wasi-same", b"engine-bytes-v1")
            make_fake_staged_root(root_b, "pp-cpython-3.12.0-wasi-same", b"engine-bytes-v1")
            proc = subprocess.run(
                [
                    "bash",
                    str(RUN_PAIRED),
                    "--mode", "compare",
                    "--check-identities-only",
                    "--repo-root", str(REPO_ROOT),
                    "--out-dir", str(out_dir),
                    "--baseline-dir", str(root_a),
                    "--candidate-dir", str(root_b),
                    "--baseline-product-rev", "rev-a",
                    "--candidate-product-rev", "rev-b",
                ],
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertNotEqual(proc.returncode, 0, "identical image+engine digests must fail closed")
            self.assertIn("IDENTICAL image_manifest_sha256", proc.stderr)

    def test_distinct_images_pass_and_record_separate_revisions(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            root_a = t / "root-a"
            root_b = t / "root-b"
            out_dir = t / "out"
            make_fake_staged_root(root_a, "pp-cpython-3.12.0-wasi-py10", b"engine-bytes-v1")
            make_fake_staged_root(root_b, "pp-cpython-3.12.0-wasi-py11", b"engine-bytes-v1")
            proc = subprocess.run(
                [
                    "bash",
                    str(RUN_PAIRED),
                    "--mode", "compare",
                    "--check-identities-only",
                    "--repo-root", str(REPO_ROOT),
                    "--out-dir", str(out_dir),
                    "--baseline-dir", str(root_a),
                    "--candidate-dir", str(root_b),
                    "--baseline-product-rev", "ed905e29c7",
                    "--candidate-product-rev", "1111222233",
                ],
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertEqual(proc.returncode, 0, proc.stderr)
            self.assertIn("COMPARE_IDENTITIES_OK", proc.stdout)
            idents = json.loads((out_dir / "compare-identities.json").read_text(encoding="utf-8"))
            self.assertEqual(idents["baseline"]["product_revision"], "ed905e29c7")
            self.assertEqual(idents["candidate"]["product_revision"], "1111222233")
            self.assertEqual(idents["baseline"]["image_id"], "pp-cpython-3.12.0-wasi-py10")
            self.assertEqual(idents["candidate"]["image_id"], "pp-cpython-3.12.0-wasi-py11")
            self.assertFalse(idents["same_root"])
            self.assertFalse(idents["same_image_and_engine_digest"])

    def test_folder_with_foreign_files_is_refused_untouched(self) -> None:
        for mode in ("baseline", "compare"):
            with self.subTest(mode=mode), tempfile.TemporaryDirectory() as tmp:
                out_dir = Path(tmp) / "out"
                notes = [out_dir / name / "notes.txt" for name in ("attempt-notes", "cold-rounds")]
                for note in notes:
                    note.parent.mkdir(parents=True)
                    note.write_text("mine", encoding="utf-8")
                before = sorted(out_dir.rglob("*"))
                missing = str(Path(tmp) / "missing-engine")
                proc = subprocess.run(
                    [
                        "bash", str(RUN_PAIRED), "--mode", mode, "--repo-root", str(REPO_ROOT),
                        "--out-dir", str(out_dir), "--engine-root", missing,
                        "--baseline-dir", missing, "--candidate-dir", missing,
                    ],
                    capture_output=True, text=True, check=False,
                )
                self.assertEqual(proc.returncode, 2, proc.stderr)
                self.assertIn("no paired run created", proc.stderr)
                self.assertEqual(sorted(out_dir.rglob("*")), before)

    def test_real_receipt_grader_blocks_malformed_warm_and_same_image(self) -> None:
        grader = SCRIPT_DIR / "grade_paired_receipt.py"
        fixture = REPO_ROOT / "lycaon" / "test" / "contract" / "portablepython" / "testdata" / "py14" / "paired-baseline-receipt-sanitized.json"
        self.assertTrue(fixture.is_file(), f"missing sanitized receipt fixture: {fixture}")

        # Clean real receipt passes
        ok = subprocess.run(
            ["python3", str(grader), "--kind", "baseline", "--receipt", str(fixture), "--expected-samples", "5"],
            capture_output=True, text=True, check=False,
        )
        self.assertEqual(ok.returncode, 0, ok.stderr)

        # Mutated warm sample with fresh service_construction_ms > 0 fails
        with tempfile.TemporaryDirectory() as tmp:
            bad = json.loads(fixture.read_text(encoding="utf-8"))
            bad["workloads"][0]["warm"]["samples"][0]["service_construction_ms"] = 1900.0
            bad_path = Path(tmp) / "bad-warm.json"
            bad_path.write_text(json.dumps(bad), encoding="utf-8")
            fail = subprocess.run(
                ["python3", str(grader), "--kind", "baseline", "--receipt", str(bad_path), "--expected-samples", "5"],
                capture_output=True, text=True, check=False,
            )
            self.assertNotEqual(fail.returncode, 0)
            self.assertIn("fresh service mislabeled warm", fail.stderr)

            # Changed service_instance_id with identical timings (service_construction_ms == 0) fails
            bad_svc = json.loads(fixture.read_text(encoding="utf-8"))
            bad_svc["workloads"][0]["warm"]["samples"][2]["service_instance_id"] = "svc-replaced-same-timings"
            bad_svc_path = Path(tmp) / "bad-warm-svc-id.json"
            bad_svc_path.write_text(json.dumps(bad_svc), encoding="utf-8")
            fail_svc = subprocess.run(
                ["python3", str(grader), "--kind", "baseline", "--receipt", str(bad_svc_path), "--expected-samples", "5"],
                capture_output=True, text=True, check=False,
            )
            self.assertNotEqual(fail_svc.returncode, 0)
            self.assertIn("warm service_instance_id changed", fail_svc.stderr)

            # Missing cold section fails
            no_cold = json.loads(fixture.read_text(encoding="utf-8"))
            del no_cold["workloads"][0]["cold"]
            no_cold_path = Path(tmp) / "missing-cold.json"
            no_cold_path.write_text(json.dumps(no_cold), encoding="utf-8")
            fail_cold = subprocess.run(
                ["python3", str(grader), "--kind", "baseline", "--receipt", str(no_cold_path), "--expected-samples", "5"],
                capture_output=True, text=True, check=False,
            )
            self.assertNotEqual(fail_cold.returncode, 0)
            self.assertIn("missing required 'cold' section", fail_cold.stderr)

            # Duplicate invocation_id fails
            dup_inv = json.loads(fixture.read_text(encoding="utf-8"))
            dup_inv["workloads"][0]["warm"]["samples"][1]["invocation_id"] = dup_inv["workloads"][0]["warm"]["samples"][0]["invocation_id"]
            dup_inv_path = Path(tmp) / "dup-inv.json"
            dup_inv_path.write_text(json.dumps(dup_inv), encoding="utf-8")
            fail_inv = subprocess.run(
                ["python3", str(grader), "--kind", "baseline", "--receipt", str(dup_inv_path), "--expected-samples", "5"],
                capture_output=True, text=True, check=False,
            )
            self.assertNotEqual(fail_inv.returncode, 0)
            self.assertIn("duplicate invocation_id", fail_inv.stderr)

    def test_baseline_attempt_fails_immediately_without_retry_and_clears_stale_receipts(self) -> None:
        fixture = REPO_ROOT / "lycaon" / "test" / "contract" / "portablepython" / "testdata" / "py14" / "paired-baseline-receipt-sanitized.json"
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            bin_dir = t / "bin"
            bin_dir.mkdir()
            engine_root = t / "engine-root"
            make_fake_staged_root(engine_root, "pp-cpython-3.12.0-wasi-test", b"engine-bytes")
            out_dir = t / "out"
            attempt1 = out_dir / "attempt-1"
            attempt1.mkdir(parents=True)
            old_contaminated = out_dir / "contaminated-attempt-1"
            old_contaminated.mkdir(parents=True)
            (out_dir / ".paired-run-output").touch()
            # Pre-seed stale final receipt, attempt-1 raw receipt, and old contaminated dir.
            (out_dir / "paired-baseline-receipt.json").write_text(fixture.read_text(encoding="utf-8"), encoding="utf-8")
            (attempt1 / "paired-baseline-raw.json").write_text(fixture.read_text(encoding="utf-8"), encoding="utf-8")
            (old_contaminated / "stale.txt").write_text("stale\n", encoding="utf-8")
            counter_file = t / "test-bin-calls.txt"

            # Stub `go` to emit a test binary that fails on call 1 and would pass on call 2.
            stub_go = bin_dir / "go"
            stub_go.write_text(
                "#!/usr/bin/env python3\n"
                "import os, shlex, stat, sys\n"
                "out = sys.argv[sys.argv.index('-o') + 1]\n"
                f"fixture = {json.dumps(str(fixture))}\n"
                f"counter = {json.dumps(str(counter_file))}\n"
                "script = (\n"
                "    '#!/usr/bin/env bash\\n'\n"
                "    'n=0\\n'\n"
                "    'if [[ -f ' + shlex.quote(counter) + ' ]]; then n=$(cat ' + shlex.quote(counter) + '); fi\\n'\n"
                "    'n=$((n + 1))\\n'\n"
                "    'printf \"%s\" \"$n\" > ' + shlex.quote(counter) + '\\n'\n"
                "    'cp ' + shlex.quote(fixture) + ' \"$PW_PAIRED_OUT_JSON\"\\n'\n"
                "    'if [[ \"$n\" -eq 1 ]]; then exit 1; fi\\n'\n"
                "    'exit 0\\n'\n"
                ")\n"
                "with open(out, 'w', encoding='utf-8') as f:\n"
                "    f.write(script)\n"
                "os.chmod(out, os.stat(out).st_mode | stat.S_IXUSR)\n",
                encoding="utf-8",
            )
            stub_go.chmod(0o755)

            env = dict(os.environ)
            env["PATH"] = f"{bin_dir}:{env.get('PATH', '')}"
            proc = subprocess.run(
                [
                    "bash", str(RUN_PAIRED),
                    "--mode", "baseline",
                    "--repo-root", str(REPO_ROOT),
                    "--engine-root", str(engine_root),
                    "--out-dir", str(out_dir),
                    "--samples", "5",
                    "--precheck-seconds", "1",
                    "--min-idle", "0",
                    "--max-attempts", "2",
                    "--retry-wait", "0",
                ],
                env=env,
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertNotEqual(proc.returncode, 0, "baseline attempt must fail when test binary exits non-zero")
            self.assertIn("paired baseline test exited with status 1", proc.stderr)
            self.assertNotIn("marked CONTAMINATED", proc.stderr)
            self.assertEqual(counter_file.read_text(encoding="utf-8").strip(), "1", "failed test must not be retried")
            self.assertFalse((out_dir / "paired-baseline-receipt.json").exists(), "stale final receipt must be cleared")
            self.assertFalse(old_contaminated.exists(), "stale contaminated-attempt-1 dir must be cleared")
            self.assertTrue((out_dir / "failed-attempt-1").is_dir(), "failed attempt files must be kept under failed-attempt-1")


if __name__ == "__main__":
    unittest.main()
