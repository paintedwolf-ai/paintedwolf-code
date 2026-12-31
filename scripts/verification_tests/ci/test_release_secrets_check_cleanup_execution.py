"""The large R2 probe in release-secrets-check cleans up on mid-step failure via an EXIT trap."""
from __future__ import annotations

import os
from pathlib import Path
import re
import shutil
import stat
import subprocess
import tempfile
import unittest

from verification_tests.ci.workflows import workflow

REPO_ROOT = Path(__file__).resolve().parents[3]
STEP_NAME = "Write, re-put, and delete a large immutable object"


def large_probe_script() -> str:
    job = workflow("release-secrets-check").jobs["publication"]
    matches = [step.raw["run"] for step in job.steps if step.raw.get("name") == STEP_NAME]
    if len(matches) != 1:
        raise AssertionError(f"expected one {STEP_NAME!r} step, found {len(matches)}")
    return matches[0]


def write_executable(path: Path, body: str) -> None:
    path.write_text(body, encoding="utf-8")
    path.chmod(path.stat().st_mode | stat.S_IXUSR | stat.S_IXGRP | stat.S_IXOTH)


def run_probe_script(
    script: str,
    *,
    fail_curl: bool = False,
    third_put_exit: int = 65,
    after_conflict_bytes: str = "stub-bytes",
) -> tuple[int, list[str]]:
    with tempfile.TemporaryDirectory(prefix="secrets-check-r2-trap-") as tmp:
        root = Path(tmp)
        stub_bin = root / "bin"
        stub_bin.mkdir()
        (root / "scripts" / "lib").mkdir(parents=True)
        shutil.copyfile(REPO_ROOT / "scripts/lib/download.sh", root / "scripts/lib/download.sh")
        runner_temp = root / "runner-temp"
        runner_temp.mkdir()
        log_file = root / "aws-calls.log"
        put_count = root / "put-count"
        put_count.write_text("0\n", encoding="utf-8")
        curl_count = root / "curl-count"
        curl_count.write_text("0\n", encoding="utf-8")

        # Stub scripts/release-r2-rest.sh and scripts/release-r2-immutable-put.sh.
        (root / "scripts" / "release-r2-rest.sh").write_text(
            'r2_s3_require_env() { export R2_S3_ENDPOINT="https://example.invalid"; }\n',
            encoding="utf-8",
        )
        (root / "scripts" / "release-r2-immutable-put.sh").write_text(
            "#!/usr/bin/env bash\n"
            f'count=$(cat "{put_count}")\n'
            "count=$((count + 1))\n"
            f'printf "%s\\n" "$count" > "{put_count}"\n'
            # First two puts succeed (create + identical re-put); third returns configured status.
            f'if [[ "$count" -ge 3 ]]; then exit {third_put_exit}; fi\n'
            "exit 0\n",
            encoding="utf-8",
        )

        # Stub head so we do not read 400 MiB of /dev/urandom in a unit test.
        write_executable(
            stub_bin / "head",
            "#!/usr/bin/env bash\n"
            'printf "stub-bytes"\n',
        )
        write_executable(
            stub_bin / "curl",
            "#!/usr/bin/env bash\n"
            + (
                'printf "404"\nexit 22\n'
                if fail_curl
                else (
                    f'n=$(cat "{curl_count}")\n'
                    'n=$((n + 1))\n'
                    f'printf "%s\\n" "$n" > "{curl_count}"\n'
                    'out=""\n'
                    'while [[ $# -gt 0 ]]; do\n'
                    '  case "$1" in\n'
                    '    -o|--output) out="$2"; shift 2 ;;\n'
                    '    *) shift ;;\n'
                    '  esac\n'
                    'done\n'
                    'if [[ "$n" -eq 1 ]]; then\n'
                    '  printf "stub-bytes" > "${out}"\n'
                    'else\n'
                    f'  printf %s "{after_conflict_bytes}" > "${{out}}"\n'
                    'fi\n'
                    'printf "200"\n'
                    'exit 0\n'
                )
            ),
        )
        write_executable(
            stub_bin / "aws",
            "#!/usr/bin/env bash\n"
            f'printf "%s\\n" "$*" >> "{log_file}"\n'
            "exit 0\n",
        )

        env = os.environ.copy()
        env.update({
            "PATH": f"{stub_bin}:{env.get('PATH', '')}",
            "RUNNER_TEMP": str(runner_temp),
            "GITHUB_RUN_ID": "999001",
            "GITHUB_RUN_ATTEMPT": "2",
            "R2_BUCKET": "pw-test-bucket",
            "DOWNLOAD_BASE_URL": "https://downloads.paintedwolf.dev",
            "CLOUDFLARE_ACCOUNT_ID": "acct",
            "CLOUDFLARE_API_TOKEN": "tok",
        })
        result = subprocess.run(
            ["bash", "-c", script],
            cwd=root,
            env=env,
            capture_output=True,
            text=True,
            check=False,
        )
        calls = log_file.read_text(encoding="utf-8").splitlines() if log_file.exists() else []
        return result.returncode, calls


class ReleaseSecretsCheckR2CleanupTrapTest(unittest.TestCase):
    def test_large_probe_registers_exit_trap_before_first_upload(self) -> None:
        script = large_probe_script()
        trap_match = re.search(r"(?m)^\s*trap\s+\S+\s+EXIT\s*$", script)
        put_match = re.search(r"release-r2-immutable-put\.sh", script)
        self.assertIsNotNone(trap_match, "large R2 probe step must register an EXIT trap")
        self.assertIsNotNone(put_match)
        self.assertLess(
            trap_match.start(),
            put_match.start(),
            "EXIT trap must be registered before the first R2 upload",
        )

    def test_mid_step_failure_cleans_up_r2_object_and_preserves_exit_code(self) -> None:
        script = large_probe_script()
        rc, calls = run_probe_script(script, fail_curl=True)
        self.assertEqual(rc, 22, "original non-zero exit code must be preserved")
        self.assertEqual(
            len(calls),
            1,
            f"EXIT trap must delete the large probe object on mid-step failure; calls={calls!r}",
        )
        self.assertIn(
            "s3 rm s3://pw-test-bucket/release-system-tests/secrets-check/999001-2-large.bin",
            calls[0],
        )

    def test_happy_path_deletes_r2_object_exactly_once(self) -> None:
        script = large_probe_script()
        rc, calls = run_probe_script(script, fail_curl=False, third_put_exit=65)
        self.assertEqual(rc, 0)
        self.assertEqual(len(calls), 1, f"happy path should delete once, not twice; calls={calls!r}")
        self.assertIn(
            "s3 rm s3://pw-test-bucket/release-system-tests/secrets-check/999001-2-large.bin",
            calls[0],
        )

    def test_non_conflict_error_on_different_bytes_fails_and_cleans_up(self) -> None:
        script = large_probe_script()
        rc, calls = run_probe_script(script, fail_curl=False, third_put_exit=1)
        self.assertNotEqual(rc, 0, "a non-65 error such as a network failure must not count as conflict refusal")
        self.assertEqual(len(calls), 1, f"EXIT trap must still delete the probe object; calls={calls!r}")

    def test_conflict_exit_65_still_fails_if_stored_bytes_changed(self) -> None:
        script = large_probe_script()
        rc, calls = run_probe_script(
            script,
            fail_curl=False,
            third_put_exit=65,
            after_conflict_bytes="corrupted-bytes",
        )
        self.assertNotEqual(rc, 0, "stored bytes changing after exit 65 must fail the immutability check")
        self.assertEqual(len(calls), 1, f"EXIT trap must still delete the probe object; calls={calls!r}")

    def test_negative_control_without_exit_trap_leaks_r2_object(self) -> None:
        script = large_probe_script()
        untrapped = re.sub(r"(?m)^\s*trap\s+\S+\s+EXIT\s*$", "", script)
        self.assertNotEqual(script, untrapped, "expected an EXIT trap line to strip in negative control")
        rc, calls = run_probe_script(untrapped, fail_curl=True)
        self.assertEqual(rc, 22)
        self.assertEqual(calls, [], "removing the EXIT trap must reproduce the R2 object leak")


if __name__ == "__main__":
    unittest.main()
