"""Behavioral tests for E2E Docker lifecycle, sidecar teardown, and macOS signing scripts."""

from http.server import BaseHTTPRequestHandler, HTTPServer
import os
from pathlib import Path
import subprocess
import tempfile
import threading
import unittest


REPO_ROOT = Path(__file__).resolve().parents[3]


def _write_executable(path: Path, body: str) -> None:
    path.write_text(body, encoding="utf-8")
    path.chmod(0o755)


class E2EDockerLifecycleTests(unittest.TestCase):
    def test_purge_orphan_projects_removes_only_own_and_orphan_keeps_live_and_unknown(self) -> None:
        with tempfile.TemporaryDirectory(prefix="e2e-purge-") as tmp:
            tmp_path = Path(tmp)
            stub_bin = tmp_path / "bin"
            stub_bin.mkdir()
            down_log = tmp_path / "down.log"
            projects_dir = tmp_path / "projects"
            projects_dir.mkdir()
            own_state = tmp_path / "own-state"
            own_state.mkdir()
            live_state = tmp_path / "live-state"
            live_state.mkdir()

            # Spawn a live process and a short-lived process that has already exited.
            live_proc = subprocess.Popen(["sleep", "60"])
            try:
                dead_proc = subprocess.Popen(["true"])
                dead_proc.wait()
                live_started = subprocess.check_output(
                    ["ps", "-p", str(live_proc.pid), "-o", "lstart="],
                    env={**os.environ, "TZ": "UTC0", "LC_ALL": "C"},
                    text=True,
                ).strip()

                (projects_dir / "lycae2elive002").write_text(
                    f"pid={live_proc.pid}\nstarted={live_started}\nstate_dir={live_state}\n",
                    encoding="utf-8",
                )
                (projects_dir / "lycae2eorph003").write_text(
                    f"pid={dead_proc.pid}\nstarted=Mon Jan  1 00:00:00 2000\nstate_dir={tmp_path / 'gone-state'}\n",
                    encoding="utf-8",
                )
                (own_state / "docker-project").write_text("lycae2eown0001\n", encoding="utf-8")

                _write_executable(
                    stub_bin / "docker",
                    f"""#!/usr/bin/env bash
if [[ "${{1:-}}" == "info" ]]; then
  exit 0
fi
if [[ "${{1:-}}" == "compose" && "${{2:-}}" == "ls" ]]; then
  printf '%s\\n' lycae2eown0001 lycae2elive002 lycae2eorph003 lycae2eunkn004
  exit 0
fi
if [[ "${{1:-}}" == "compose" ]]; then
  proj=""
  while [[ $# -gt 0 ]]; do
    if [[ "$1" == "-p" ]]; then
      proj="$2"
      shift 2
      continue
    fi
    shift
  done
  printf '%s\\n' "${{proj}}" >> "{down_log}"
  exit 0
fi
exit 0
""",
                )

                env = {
                    **os.environ,
                    "PATH": f"{stub_bin}{os.pathsep}{os.environ.get('PATH', '')}",
                    "LYCAON_E2E_STATE_DIR": str(own_state),
                    "LYCAON_E2E_PROJECTS_DIR": str(projects_dir),
                }
                proc = subprocess.run(
                    [
                        "bash",
                        "-c",
                        f'source "{REPO_ROOT}/scripts/e2e/docker-lib.sh" && e2e_docker_purge_orphan_projects "{REPO_ROOT}"',
                    ],
                    env=env,
                    capture_output=True,
                    text=True,
                    check=False,
                )
                self.assertEqual(proc.returncode, 0, f"purge failed: {proc.stderr}")
                removed = down_log.read_text(encoding="utf-8").splitlines() if down_log.exists() else []
                self.assertEqual(
                    sorted(removed),
                    ["lycae2eorph003", "lycae2eown0001"],
                    f"expected only own and orphan projects to be removed, got {removed}",
                )
                self.assertIn("lycae2elive002", proc.stderr, "live project must be listed on stderr")
                self.assertIn("lycae2eunkn004", proc.stderr, "unknown project must be listed on stderr")
            finally:
                live_proc.terminate()
                live_proc.wait()

    def test_e2e_den_passes_grep_to_shard_listing(self) -> None:
        script = (REPO_ROOT / "scripts/e2e-den.sh").read_text(encoding="utf-8")
        with tempfile.TemporaryDirectory(prefix="e2e-grep-") as tmp:
            tmp_path = Path(tmp)
            stub_bin = tmp_path / "bin"
            stub_bin.mkdir()
            pw_log = tmp_path / "playwright.args"

            _write_executable(
                stub_bin / "docker",
                """#!/usr/bin/env bash
if [[ "${1:-}" == "info" ]]; then
  if [[ "${2:-}" == "--format" ]]; then
    echo "x86_64"
  fi
  exit 0
fi
exit 0
""",
            )
            _write_executable(stub_bin / "bun", "#!/usr/bin/env bash\nexit 0\n")
            _write_executable(
                stub_bin / "bunx",
                f"""#!/usr/bin/env bash
if [[ "${{1:-}}" == "playwright" && "${{2:-}}" == "test" ]]; then
  printf '%s\\n' "$*" > "{pw_log}"
  printf '{{"suites":[]}}\\n'
  exit 0
fi
exit 0
""",
            )
            # Extract and run the shard listing invocation logic via a minimal harness that
            # stubs prepare_e2e_images and prepare_engine so no Docker build runs.
            (tmp_path / "lycaon-den").mkdir()
            harness = tmp_path / "run-list.sh"
            patched = (
                script.replace(
                    'ROOT="$(cd "$(dirname "$0")/.." && pwd)"',
                    f'ROOT="{tmp_path}"',
                )
                .replace(
                    'DIR="$(cd "$(dirname "$0")" && pwd)"',
                    f'DIR="{REPO_ROOT / "scripts"}"',
                )
                .replace(
                    "prepare_e2e_images\n",
                    ":\n",
                )
                .replace(
                    'prepare_engine "${prepared}"',
                    'mkdir -p "${prepared}/runtime" "${prepared}/container"',
                )
            )
            harness.write_text(patched, encoding="utf-8")
            env = {
                **os.environ,
                "PATH": f"{stub_bin}{os.pathsep}{os.environ.get('PATH', '')}",
                "LYCAON_E2E_SHARDS": "2",
                "LYCAON_E2E_PLAYWRIGHT_READY": "1",
                "LYCAON_E2E_GREP": "@smoke-only",
                "PW_ARTIFACT_ROOT": str(tmp_path / "artifacts"),
            }
            subprocess.run(
                ["bash", str(harness)],
                cwd=tmp_path,
                env=env,
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertTrue(pw_log.exists(), "playwright --list was not invoked")
            recorded = pw_log.read_text(encoding="utf-8")
            self.assertIn(
                "--grep @smoke-only",
                recorded,
                f"LYCAON_E2E_GREP must be passed to shard --list invocation; got: {recorded!r}",
            )

    def test_teardown_failure_is_reported_and_keeps_project_record(self) -> None:
        with tempfile.TemporaryDirectory(prefix="e2e-teardown-") as tmp:
            tmp_path = Path(tmp)
            stub_bin = tmp_path / "bin"
            stub_bin.mkdir()
            state_dir = tmp_path / "state"
            state_dir.mkdir()
            projects_dir = tmp_path / "projects"
            projects_dir.mkdir()

            (state_dir / "docker-project").write_text("lycae2efail001\n", encoding="utf-8")
            (projects_dir / "lycae2efail001").write_text("pid=999999\n", encoding="utf-8")

            _write_executable(
                stub_bin / "docker",
                """#!/usr/bin/env bash
if [[ "${1:-}" == "compose" ]]; then
  echo "simulated compose down failure" >&2
  exit 17
fi
exit 0
""",
            )
            env = {
                **os.environ,
                "PATH": f"{stub_bin}{os.pathsep}{os.environ.get('PATH', '')}",
                "LYCAON_E2E_STATE_DIR": str(state_dir),
                "LYCAON_E2E_PROJECTS_DIR": str(projects_dir),
            }
            proc = subprocess.run(
                ["bash", str(REPO_ROOT / "scripts/e2e/docker-stack-down.sh")],
                env=env,
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertNotEqual(proc.returncode, 0, "docker-stack-down must report teardown failure")
            self.assertTrue((state_dir / "docker-project").exists(), "docker-project record must be kept on failure")
            self.assertTrue((projects_dir / "lycae2efail001").exists(), "registry record must be kept on failure")
            self.assertIn("simulated compose down failure", proc.stderr)

    def test_free_local_ports_allocates_distinct_ports_and_wait_http_verifies_identity(self) -> None:
        ports_proc = subprocess.run(
            [
                "bash",
                "-c",
                f'source "{REPO_ROOT}/scripts/e2e/docker-lib.sh" && e2e_free_local_ports 3',
            ],
            capture_output=True,
            text=True,
            check=False,
        )
        self.assertEqual(ports_proc.returncode, 0, f"e2e_free_local_ports failed: {ports_proc.stderr}")
        ports = ports_proc.stdout.split()
        self.assertEqual(len(ports), 3, f"expected 3 ports, got {ports}")
        self.assertEqual(len(set(ports)), 3, f"ports must be distinct: {ports}")

        class Handler(BaseHTTPRequestHandler):
            body = b"wrong service"

            def do_GET(self) -> None:  # noqa: N802
                self.send_response(200)
                self.end_headers()
                self.wfile.write(self.body)

            def log_message(self, format: str, *args: object) -> None:  # noqa: A002
                pass

        server = HTTPServer(("127.0.0.1", 0), Handler)
        port = server.server_address[1]
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            wrong = subprocess.run(
                [
                    "bash",
                    "-c",
                    f'source "{REPO_ROOT}/scripts/e2e/docker-lib.sh" && e2e_wait_http "http://127.0.0.1:{port}/" "vite" 1 0.05 "Painted Wolf Code"',
                ],
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertNotEqual(
                wrong.returncode,
                0,
                "e2e_wait_http must reject an HTTP 200 response that does not match expected identity",
            )

            Handler.body = b"<title>Painted Wolf Code</title>"
            right = subprocess.run(
                [
                    "bash",
                    "-c",
                    f'source "{REPO_ROOT}/scripts/e2e/docker-lib.sh" && e2e_wait_http "http://127.0.0.1:{port}/" "vite" 1 0.05 "Painted Wolf Code"',
                ],
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertEqual(right.returncode, 0, f"e2e_wait_http should accept matching identity: {right.stderr}")
        finally:
            server.shutdown()
            server.server_close()

    def test_stop_sidecar_keeps_record_and_fails_when_process_survives_kill(self) -> None:
        with tempfile.TemporaryDirectory(prefix="e2e-sidecar-") as tmp:
            tmp_path = Path(tmp)
            state_dir = tmp_path / "state"
            state_dir.mkdir()
            (state_dir / "sidecar.pid").write_text("424242\n", encoding="utf-8")
            (state_dir / "sidecar.started").write_text("Mon Jan 01 00:00:00 2026\n", encoding="utf-8")

            # Override kill and ps in bash so pid 424242 stays alive even after KILL.
            cmd = f"""
set -euo pipefail
STATE_DIR="{state_dir}"
kill() {{ return 0; }}
ps() {{ if [[ "$*" == *"stat="* ]]; then echo "S"; else echo "Mon Jan 01 00:00:00 2026"; fi; }}
sleep() {{ return 0; }}
source "{REPO_ROOT}/scripts/e2e/sidecar-process.sh"
e2e_stop_sidecar TERM
"""
            proc = subprocess.run(
                ["bash", "-c", cmd],
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertNotEqual(proc.returncode, 0, "e2e_stop_sidecar must fail if process stays alive after KILL")
            self.assertTrue((state_dir / "sidecar.pid").exists(), "sidecar.pid must be preserved if process stays alive")
            self.assertTrue(
                (state_dir / "sidecar.started").exists(),
                "sidecar.started must be preserved if process stays alive",
            )

    def test_macos_signing_umask_trap_cleanup_and_api_key_error(self) -> None:
        signing = REPO_ROOT / "scripts/macos-notary-tools/signing.sh"
        with tempfile.TemporaryDirectory(prefix="macos-signing-") as tmp:
            tmp_path = Path(tmp)
            stub_bin = tmp_path / "bin"
            stub_bin.mkdir()
            runner_temp = tmp_path / "runner-temp"
            runner_temp.mkdir()
            github_env = tmp_path / "github-env"
            github_env.write_text("", encoding="utf-8")
            mode_log = tmp_path / "cert.mode"

            _write_executable(
                stub_bin / "security",
                f"""#!/usr/bin/env bash
if [[ "${{1:-}}" == "import" ]]; then
  python3 -c 'import os, stat, sys; print(oct(stat.S_IMODE(os.stat(sys.argv[1]).st_mode)))' "${{2}}" > "{mode_log}"
  echo "simulated security import failure" >&2
  exit 1
fi
exit 0
""",
            )

            env_import = {
                **os.environ,
                "PATH": f"{stub_bin}{os.pathsep}{os.environ.get('PATH', '')}",
                "APPLE_CERTIFICATE": "ZHVtbXk=",
                "APPLE_CERTIFICATE_PASSWORD": "secret",
                "APPLE_API_KEY_P8": "ZHVtbXk=",
                "APPLE_ENGINE_PROVISIONING_PROFILE_BASE64": "ZHVtbXk=",
                "APPLE_SIGNING_IDENTITY": "Developer ID Application: Test",
                "RUNNER_TEMP": str(runner_temp),
                "GITHUB_ENV": str(github_env),
            }
            proc_import = subprocess.run(
                ["bash", "-c", f'umask 022 && bash "{signing}" import'],
                env=env_import,
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertNotEqual(proc_import.returncode, 0, "import must fail when security import fails")
            self.assertFalse(
                (runner_temp / "cert.p12").exists(),
                "cert.p12 must be removed via trap even when import fails",
            )
            self.assertTrue(mode_log.exists(), "stub security import should have inspected cert.p12")
            cert_mode = int(mode_log.read_text(encoding="utf-8").strip(), 8)
            self.assertEqual(
                cert_mode & 0o077,
                0,
                f"cert.p12 must have no group/other permission bits (umask 077); got {oct(cert_mode)}",
            )

            # Verify probe names APPLE_API_KEY (not APPLE_API_KEY_ID) when missing.
            env_probe = {
                "PATH": os.environ.get("PATH", ""),
                "APPLE_SIGNING_IDENTITY": "Developer ID Application: Test",
                "APPLE_API_ISSUER": "issuer-uuid",
                "APPLE_API_KEY_PATH": str(runner_temp / "AuthKey.p8"),
                "APPLE_ENGINE_PROVISIONING_PROFILE": str(runner_temp / "engine.provisionprofile"),
                "RUNNER_TEMP": str(runner_temp),
            }
            proc_probe = subprocess.run(
                ["bash", str(signing), "probe"],
                env=env_probe,
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertNotEqual(proc_probe.returncode, 0, "probe must fail when APPLE_API_KEY is unset")
            self.assertIn("missing APPLE_API_KEY", proc_probe.stderr)
            self.assertNotIn("APPLE_API_KEY_ID", proc_probe.stderr)

    def test_purge_keeps_other_user_live_process_and_when_ps_cannot_answer(self) -> None:
        with tempfile.TemporaryDirectory(prefix="e2e-other-user-") as tmp:
            tmp_path = Path(tmp)
            stub_bin = tmp_path / "bin"
            stub_bin.mkdir()
            down_log = tmp_path / "down.log"
            projects_dir = tmp_path / "projects"
            projects_dir.mkdir()
            (projects_dir / "lycae2eother01").write_text(
                "pid=55555\nstarted=Mon Jan  1 00:00:00 2026\nstate_dir=/tmp/other-state\n",
                encoding="utf-8",
            )
            _write_executable(
                stub_bin / "docker",
                f"""#!/usr/bin/env bash
if [[ "${{1:-}}" == "info" ]]; then exit 0; fi
if [[ "${{1:-}}" == "compose" && "${{2:-}}" == "ls" ]]; then
  printf '%s\\n' lycae2eother01
  exit 0
fi
printf '%s\\n' "$*" >> "{down_log}"
exit 0
""",
            )
            # Case 1: kill -0 fails (simulating EPERM on another user's PID), while ps reports it alive.
            cmd_eperm = f"""
set -euo pipefail
export PATH="{stub_bin}:$PATH"
export LYCAON_E2E_PROJECTS_DIR="{projects_dir}"
kill() {{ return 1; }}
ps() {{
  if [[ "$*" == *"55555"* && "$*" == *"stat="* ]]; then
    echo "S Mon Jan  1 00:00:00 2026"
    return 0
  fi
  if [[ "$*" == *"55555"* ]]; then
    echo "Mon Jan  1 00:00:00 2026"
    return 0
  fi
  echo "$$"
  return 0
}}
source "{REPO_ROOT}/scripts/e2e/docker-lib.sh"
e2e_docker_purge_orphan_projects "{REPO_ROOT}"
"""
            proc_eperm = subprocess.run(["bash", "-c", cmd_eperm], capture_output=True, text=True, check=False)
            self.assertEqual(proc_eperm.returncode, 0, proc_eperm.stderr)
            self.assertFalse(
                down_log.exists() and down_log.read_text(encoding="utf-8").strip(),
                f"other user's live project must not be removed when kill -0 fails with EPERM; log={down_log.read_text(encoding='utf-8') if down_log.exists() else ''}",
            )
            self.assertIn("lycae2eother01", proc_eperm.stderr)

            # Case 2: ps itself cannot answer (fails with error) -> project must be kept.
            cmd_ps_err = f"""
set -euo pipefail
export PATH="{stub_bin}:$PATH"
export LYCAON_E2E_PROJECTS_DIR="{projects_dir}"
ps() {{ echo "ps: cannot read procfs" >&2; return 1; }}
source "{REPO_ROOT}/scripts/e2e/docker-lib.sh"
e2e_docker_purge_orphan_projects "{REPO_ROOT}"
"""
            proc_ps_err = subprocess.run(["bash", "-c", cmd_ps_err], capture_output=True, text=True, check=False)
            self.assertEqual(proc_ps_err.returncode, 0, proc_ps_err.stderr)
            self.assertFalse(
                down_log.exists() and down_log.read_text(encoding="utf-8").strip(),
                "project must be kept when ps cannot answer",
            )
            self.assertIn("lycae2eother01", proc_ps_err.stderr)

    def test_persist_project_round_trip_keeps_live_then_purges_after_exit(self) -> None:
        with tempfile.TemporaryDirectory(prefix="e2e-roundtrip-") as tmp:
            tmp_path = Path(tmp)
            stub_bin = tmp_path / "bin"
            stub_bin.mkdir()
            down_log = tmp_path / "down.log"
            projects_dir = tmp_path / "projects"
            projects_dir.mkdir()
            state_dir = tmp_path / "owner-state"
            state_dir.mkdir()
            ready_fifo = tmp_path / "ready.fifo"
            os.mkfifo(ready_fifo)

            _write_executable(
                stub_bin / "docker",
                f"""#!/usr/bin/env bash
if [[ "${{1:-}}" == "info" ]]; then exit 0; fi
if [[ "${{1:-}}" == "compose" && "${{2:-}}" == "ls" ]]; then
  printf '%s\\n' lycae2eround01
  exit 0
fi
if [[ "${{1:-}}" == "compose" ]]; then
  proj=""
  while [[ $# -gt 0 ]]; do
    if [[ "$1" == "-p" ]]; then proj="$2"; shift 2; continue; fi
    shift
  done
  printf '%s\\n' "${{proj}}" >> "{down_log}"
  exit 0
fi
exit 0
""",
            )
            env = {
                **os.environ,
                "PATH": f"{stub_bin}{os.pathsep}{os.environ.get('PATH', '')}",
                "LYCAON_E2E_PROJECTS_DIR": str(projects_dir),
            }
            owner_cmd = f"""
set -euo pipefail
export LYCAON_E2E_STATE_DIR="{state_dir}"
export LYCAON_E2E_PROJECTS_DIR="{projects_dir}"
source "{REPO_ROOT}/scripts/e2e/docker-lib.sh"
e2e_docker_persist_project "lycae2eround01"
printf 'ready\\n' > "{ready_fifo}"
exec sleep 60
"""
            owner = subprocess.Popen(["bash", "-c", owner_cmd], env=env)
            try:
                with ready_fifo.open("r", encoding="utf-8") as fifo:
                    self.assertEqual(fifo.readline().strip(), "ready")
                self.assertTrue((projects_dir / "lycae2eround01").is_file(), "record must be created by e2e_docker_persist_project")

                # Second process purges while owner is alive -> must keep project.
                purge1 = subprocess.run(
                    ["bash", "-c", f'source "{REPO_ROOT}/scripts/e2e/docker-lib.sh" && e2e_docker_purge_orphan_projects "{REPO_ROOT}"'],
                    env=env,
                    capture_output=True,
                    text=True,
                    check=False,
                )
                self.assertEqual(purge1.returncode, 0, purge1.stderr)
                self.assertFalse(down_log.exists(), "live persisted project must not be torn down")
                self.assertIn("lycae2eround01", purge1.stderr)
            finally:
                owner.terminate()
                owner.wait()

            # Now that owner has exited, next purge must remove project and its record.
            purge2 = subprocess.run(
                ["bash", "-c", f'source "{REPO_ROOT}/scripts/e2e/docker-lib.sh" && e2e_docker_purge_orphan_projects "{REPO_ROOT}"'],
                env=env,
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertEqual(purge2.returncode, 0, purge2.stderr)
            removed = down_log.read_text(encoding="utf-8").splitlines() if down_log.exists() else []
            self.assertEqual(removed, ["lycae2eround01"], f"exited owner's project must be purged; got {removed}")
            self.assertFalse((projects_dir / "lycae2eround01").exists(), "registry record must be deleted after purge")

    def test_wait_http_with_per_stack_token_rejects_second_stack_with_same_health_and_title(self) -> None:
        def make_handler(expected_token: str) -> type[BaseHTTPRequestHandler]:
            class StackHandler(BaseHTTPRequestHandler):
                def do_GET(self) -> None:  # noqa: N802
                    if self.path == "/health":
                        self.send_response(200)
                        self.end_headers()
                        self.wfile.write(b'{"status":"ok"}')
                        return
                    if self.path == "/":
                        self.send_response(200)
                        self.end_headers()
                        self.wfile.write(b"<title>Painted Wolf Code</title>")
                        return
                    if self.path == "/v1/projects":
                        if self.headers.get("Authorization") == f"Bearer {expected_token}":
                            self.send_response(200)
                            self.end_headers()
                            self.wfile.write(b'{"projects":[]}')
                        else:
                            self.send_response(401)
                            self.end_headers()
                            self.wfile.write(b'{"error":"unauthorized"}')
                        return
                    self.send_response(404)
                    self.end_headers()

                def log_message(self, format: str, *args: object) -> None:  # noqa: A002
                    pass

            return StackHandler

        stack_a = HTTPServer(("127.0.0.1", 0), make_handler("stack-token-a"))
        stack_b = HTTPServer(("127.0.0.1", 0), make_handler("stack-token-b"))
        port_a = stack_a.server_address[1]
        port_b = stack_b.server_address[1]
        threading.Thread(target=stack_a.serve_forever, daemon=True).start()
        threading.Thread(target=stack_b.serve_forever, daemon=True).start()
        try:
            # Stack B serves the exact same /health and / title, but must fail Stack A's authenticated probe.
            wrong = subprocess.run(
                [
                    "bash",
                    "-c",
                    f'source "{REPO_ROOT}/scripts/e2e/docker-lib.sh" && e2e_wait_http "http://127.0.0.1:{port_b}/v1/projects" "other stack" 1 0.05 "" "stack-token-a"',
                ],
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertNotEqual(
                wrong.returncode,
                0,
                "e2e_wait_http with per-stack token must reject a second stack serving identical /health and title",
            )
            right = subprocess.run(
                [
                    "bash",
                    "-c",
                    f'source "{REPO_ROOT}/scripts/e2e/docker-lib.sh" && e2e_wait_http "http://127.0.0.1:{port_a}/v1/projects" "own stack" 1 0.05 "" "stack-token-a"',
                ],
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertEqual(right.returncode, 0, f"own stack with matching token must pass: {right.stderr}")
        finally:
            stack_a.shutdown()
            stack_a.server_close()
            stack_b.shutdown()
            stack_b.server_close()

    def test_persist_project_survives_different_tz_and_locale(self) -> None:
        with tempfile.TemporaryDirectory(prefix="e2e-tz-locale-") as tmp:
            tmp_path = Path(tmp)
            stub_bin = tmp_path / "bin"
            stub_bin.mkdir()
            down_log = tmp_path / "down.log"
            projects_dir = tmp_path / "projects"
            projects_dir.mkdir()
            state_dir = tmp_path / "owner-state"
            state_dir.mkdir()
            ready_fifo = tmp_path / "ready.fifo"
            os.mkfifo(ready_fifo)

            _write_executable(
                stub_bin / "docker",
                f"""#!/usr/bin/env bash
if [[ "${{1:-}}" == "info" ]]; then exit 0; fi
if [[ "${{1:-}}" == "compose" && "${{2:-}}" == "ls" ]]; then
  printf '%s\\n' lycae2etz0001
  exit 0
fi
if [[ "${{1:-}}" == "compose" ]]; then
  proj=""
  while [[ $# -gt 0 ]]; do
    if [[ "$1" == "-p" ]]; then proj="$2"; shift 2; continue; fi
    shift
  done
  printf '%s\\n' "${{proj}}" >> "{down_log}"
  exit 0
fi
exit 0
""",
            )
            base_env = {
                **os.environ,
                "PATH": f"{stub_bin}{os.pathsep}{os.environ.get('PATH', '')}",
                "LYCAON_E2E_PROJECTS_DIR": str(projects_dir),
            }
            owner_env = {**base_env, "TZ": "UTC0", "LC_ALL": "C"}
            owner_cmd = f"""
set -euo pipefail
export LYCAON_E2E_STATE_DIR="{state_dir}"
export LYCAON_E2E_PROJECTS_DIR="{projects_dir}"
source "{REPO_ROOT}/scripts/e2e/docker-lib.sh"
e2e_docker_persist_project "lycae2etz0001"
printf 'ready\\n' > "{ready_fifo}"
exec sleep 60
"""
            owner = subprocess.Popen(["bash", "-c", owner_cmd], env=owner_env)
            try:
                with ready_fifo.open("r", encoding="utf-8") as fifo:
                    self.assertEqual(fifo.readline().strip(), "ready")

                # Case 1: Purge from a different TZ must keep the live project.
                purge_tz = subprocess.run(
                    ["bash", "-c", f'source "{REPO_ROOT}/scripts/e2e/docker-lib.sh" && e2e_docker_purge_orphan_projects "{REPO_ROOT}"'],
                    env={**base_env, "TZ": "America/New_York", "LC_ALL": "C"},
                    capture_output=True,
                    text=True,
                    check=False,
                )
                self.assertEqual(purge_tz.returncode, 0, purge_tz.stderr)
                self.assertFalse(
                    down_log.exists() and down_log.read_text(encoding="utf-8").strip(),
                    "purge under different TZ must not remove a live project",
                )
                self.assertIn("lycae2etz0001", purge_tz.stderr)

                # Case 2: Purge from a different LC_ALL must keep the live project.
                purge_locale = subprocess.run(
                    ["bash", "-c", f'source "{REPO_ROOT}/scripts/e2e/docker-lib.sh" && e2e_docker_purge_orphan_projects "{REPO_ROOT}"'],
                    env={**base_env, "TZ": "UTC0", "LC_ALL": "de_DE.UTF-8"},
                    capture_output=True,
                    text=True,
                    check=False,
                )
                self.assertEqual(purge_locale.returncode, 0, purge_locale.stderr)
                self.assertFalse(
                    down_log.exists() and down_log.read_text(encoding="utf-8").strip(),
                    "purge under different LC_ALL must not remove a live project",
                )
                self.assertIn("lycae2etz0001", purge_locale.stderr)
            finally:
                owner.terminate()
                owner.wait()

            # After owner exits, purge under a different TZ removes the orphan.
            purge_after = subprocess.run(
                ["bash", "-c", f'source "{REPO_ROOT}/scripts/e2e/docker-lib.sh" && e2e_docker_purge_orphan_projects "{REPO_ROOT}"'],
                env={**base_env, "TZ": "America/New_York", "LC_ALL": "C"},
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertEqual(purge_after.returncode, 0, purge_after.stderr)
            removed = down_log.read_text(encoding="utf-8").splitlines() if down_log.exists() else []
            self.assertEqual(removed, ["lycae2etz0001"])


if __name__ == "__main__":
    unittest.main()
