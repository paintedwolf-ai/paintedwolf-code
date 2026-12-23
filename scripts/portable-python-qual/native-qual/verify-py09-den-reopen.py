#!/usr/bin/env python3
"""PY09 Targeted Native Python Activity -> Sidecar Restart -> Real Files/Den UI Reopen Witness.

Runs on macOS arm64 and Linux amd64 with PW_PORTABLE_PYTHON_IMAGE_DIR and
PW_PORTABLE_PYTHON_ENGINE_DIR UNSET:
  1. Starts the real staged `pw` sidecar (Run #1) and runs ONE real `native-aot`
     Python activity (`py09_witness.py`) that writes `py09-den-witness.txt` and
     emits >70 KiB stdout (triggering on-disk retained stdout artifact creation).
  2. Stops `pw` Run #1 and restarts `pw` Run #2 against the EXACT SAME
     `LYCAON_CONFIG_DIR`, `LYCAON_ENGINE_ROOT`, and workspace.
  3. Captures API-scope reopened responses (`api-reopen-*.json`) and copies raw
     persisted receipts (`executions.jsonl`, `admissions.jsonl`, `publications.jsonl`)
     and the raw retained stdout blob from disk.
  4. Starts `lycaon-den` Vite frontend proxied to `pw` Run #2 and drives headless
     Chromium via Playwright (`verify-py09-den-ui.mjs`) to reopen the session in
     Den and open `py09-den-witness.txt` in Files, capturing screenshots + DOM text.
"""

import argparse
import json
import os
import platform
import shutil
import subprocess
import sys
import tempfile

sys.path.insert(0, str(os.path.dirname(os.path.abspath(__file__))))
import qual_runtime
from qual_runtime import free_port, sha256_file
from qual_wire import (
    ApiRequestError,
    SESSION_ACTIVE_STATUSES,
    SESSION_PREPARING_CODE,
    SESSION_SETTLED_STATUSES,
    parse_python_tool_result,
)
import time
import urllib.error
import urllib.request
import uuid
from pathlib import Path

WITNESS_SCRIPT = """import sys
from pathlib import Path

marker = "PY09_DEN_WITNESS_OK_NATIVE_AOT"
content = (
    f"{marker}\\n"
    f"python_version={sys.version.splitlines()[0]}\\n"
    f"platform={sys.platform}\\n"
)
Path("py09-den-witness.txt").write_text(content, encoding="utf-8")

print("PY09_RETAINED_STDOUT_BEGIN", marker)
for i in range(1200):
    print(f"PY09_LINE_{i:04d}: retained output witness payload for Den/Files reopen verification ({marker})")
print("PY09_RETAINED_STDOUT_END", marker)
"""


def start_deterministic_provider(req_log_path: Path, tool_result_path: Path):
    return qual_runtime.start_provider(
        req_log_path, tool_result_path, script="py09_witness.py",
        completion="PY09 witness completed: py09-den-witness.txt written and retained stdout captured.",
        eval_count=12,
    )


class PwClient:
    def __init__(self, base_url: str, token: str):
        self.base_url = base_url.rstrip("/")
        self.token = token

    def req_text(self, method: str, path: str, timeout: float = 30.0) -> str:
        r = urllib.request.Request(
            self.base_url + path,
            headers={"Authorization": f"Bearer {self.token}"},
            method=method,
        )
        with urllib.request.urlopen(r, timeout=timeout) as resp:
            return resp.read().decode("utf-8", errors="replace")

    def req(self, method: str, path: str, body=None, timeout: float = 30.0):
        data = None
        headers = {"Authorization": f"Bearer {self.token}"}
        if body is not None:
            data = json.dumps(body).encode("utf-8")
            headers["Content-Type"] = "application/json"
        r = urllib.request.Request(
            self.base_url + path, data=data, headers=headers, method=method
        )
        try:
            with urllib.request.urlopen(r, timeout=timeout) as resp:
                raw = resp.read()
                return resp.status, json.loads(raw.decode("utf-8")) if raw else None
        except urllib.error.HTTPError as e:
            with e:
                err_body = e.read().decode("utf-8", errors="replace")
            raise ApiRequestError(method, path, e.code, err_body) from e


def wait_for_http(url: str, timeout_s: float = 60.0) -> None:
    deadline = time.time() + timeout_s
    while time.time() < deadline:
        try:
            with urllib.request.urlopen(url, timeout=2.0) as resp:
                if 200 <= resp.status < 500:
                    return
        except Exception:
            pass
        time.sleep(0.5)
    raise RuntimeError(f"endpoint did not become ready at {url} within {timeout_s}s")


def start_pw(binary: Path, engine_root: Path, repo_root: Path, scratch: Path, cfg_dir: Path, port: int, token: str, log_path: Path, llm_debug: Path):
    env = qual_runtime.server_environment(repo_root, scratch, cfg_dir, engine_root, port, token, llm_debug)
    fh = log_path.open("w", encoding="utf-8")
    proc = subprocess.Popen([str(binary), "serve"], env=env, stdout=fh, stderr=subprocess.STDOUT)
    return proc, fh


def stop_proc(proc: subprocess.Popen, fh=None):
    if proc.poll() is None:
        proc.terminate()
        try:
            proc.wait(timeout=10)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait()
    if fh is not None:
        fh.close()


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--binary", required=True)
    ap.add_argument("--engine-root", required=True)
    ap.add_argument("--repo-root", required=True)
    ap.add_argument("--out-dir", required=True)
    args = ap.parse_args()

    binary = Path(args.binary).resolve()
    engine_root = Path(args.engine_root).resolve()
    repo_root = Path(args.repo_root).resolve()
    out_dir = Path(args.out_dir).resolve()
    out_dir.mkdir(parents=True, exist_ok=True)
    script_dir = Path(__file__).resolve().parent

    scratch = Path(tempfile.mkdtemp(prefix="py09-den-reopen-")).resolve()
    try:
        ws = scratch / "workspace"
        ws.mkdir(parents=True, exist_ok=True)
        (ws / "py09_witness.py").write_text(WITNESS_SCRIPT, encoding="utf-8")
        cfg_dir = scratch / "cfg"
        cfg_dir.mkdir(parents=True, exist_ok=True)

        token = uuid.uuid4().hex + uuid.uuid4().hex

        # --- Phase 1: Initial pw serve run & native-aot Python activity ---
        prov_srv, prov_port, _ = start_deterministic_provider(
            out_dir / "run1-provider-requests.jsonl",
            out_dir / "run1-tool-result.txt",
        )
        pw1_port = free_port()
        pw1, pw1_fh = start_pw(
            binary, engine_root, repo_root, scratch, cfg_dir,
            pw1_port, token, out_dir / "run1-pw-server.log", out_dir / "run1-llm-requests.jsonl",
        )
        try:
            base1 = f"http://127.0.0.1:{pw1_port}"
            wait_for_http(base1 + "/health", timeout_s=60.0)
            c1 = PwClient(base1, token)
            proj_id, sess_id = qual_runtime.open_build_session(c1, prov_port, ws, "py09-den-reopen")

            op_id = str(uuid.uuid4())
            prep_deadline = time.time() + 45.0
            while True:
                try:
                    c1.req("POST", f"/v1/sessions/{sess_id}/prompts", {
                        "operation_id": op_id,
                        "text": "Run py09_witness.py with the python tool to create py09-den-witness.txt and retained stdout.",
                    })
                    break
                except ApiRequestError as exc:
                    if exc.error_code == SESSION_PREPARING_CODE and time.time() < prep_deadline:
                        time.sleep(0.5)
                        continue
                    raise

            t0 = time.time()
            seen_started = False
            deadline = time.time() + 120.0
            while time.time() < deadline:
                time.sleep(1.0)
                _, detail = c1.req("GET", f"/v1/sessions/{sess_id}")
                status = str((detail or {}).get("status") or "").lower()
                if status in SESSION_ACTIVE_STATUSES:
                    seen_started = True
                elif (seen_started or (time.time() - t0 > 4.0)) and status in SESSION_SETTLED_STATUSES:
                    break
        finally:
            stop_proc(pw1, pw1_fh)
            prov_srv.shutdown()

        # Verify settled file & parse Run #1 ToolResponse JSON
        witness_file = ws / "py09-den-witness.txt"
        if not witness_file.is_file():
            raise AssertionError("py09-den-witness.txt was not settled to workspace in Run #1")
        shutil.copy2(witness_file, out_dir / "py09-den-witness.txt")

        tool_text = (out_dir / "run1-tool-result.txt").read_text(encoding="utf-8")
        try:
            tool_json = parse_python_tool_result(tool_text)
        except ValueError:
            tool_json = None
        if not isinstance(tool_json, dict) or tool_json.get("backend") != "native-aot" or not tool_json.get("clean_completion"):
            raise AssertionError(f"Run #1 tool response invalid: {tool_text[:500]}")

        # Copy persisted receipts + raw retained stdout blob from cfg_dir
        retained_blobs = qual_runtime.archive_run(cfg_dir, out_dir, skip_unreadable=True)

        # --- Phase 2: Restart (reopen) pw serve against SAME cfg_dir & workspace ---
        pw2_port = free_port()
        pw2, pw2_fh = start_pw(
            binary, engine_root, repo_root, scratch, cfg_dir,
            pw2_port, token, out_dir / "run2-reopened-pw-server.log", out_dir / "run2-llm-requests.jsonl",
        )
        vite_proc = None
        vite_fh = None
        try:
            base2 = f"http://127.0.0.1:{pw2_port}"
            wait_for_http(base2 + "/health", timeout_s=60.0)
            c2 = PwClient(base2, token)

            # Capture API-scope reopened endpoints (labeled explicitly as API scope)
            api_artifacts = qual_runtime.archive_reopened_session(c2, sess_id, out_dir)

            # --- Phase 3: Launch real lycaon-den Vite UI proxied to reopened pw Run #2 ---
            den_dir = repo_root / "lycaon-den"
            ui_port = free_port()
            vite_env = os.environ.copy()
            vite_env.pop("PW_PORTABLE_PYTHON_IMAGE_DIR", None)
            vite_env.pop("PW_PORTABLE_PYTHON_ENGINE_DIR", None)
            vite_env["VITE_LYCAON_PROXY"] = "1"
            vite_env["VITE_LYCAON_PROXY_TARGET"] = base2
            vite_env["VITE_LYCAON_API_TOKEN"] = token
            vite_env["LYCAON_E2E_FROZEN"] = "1"
            vite_fh = (out_dir / "lycaon-den-vite.log").open("w", encoding="utf-8")
            vite_proc = subprocess.Popen(
                ["npx", "vite", "--port", str(ui_port), "--host", "127.0.0.1", "--strictPort"],
                cwd=str(den_dir),
                env=vite_env,
                stdout=vite_fh,
                stderr=subprocess.STDOUT,
            )
            ui_url = f"http://127.0.0.1:{ui_port}"
            wait_for_http(ui_url, timeout_s=60.0)

            # Drive real lycaon-den Files & Den UI via Playwright Chromium
            ui_cmd = [
                "node",
                str(script_dir / "verify-py09-den-ui.mjs"),
                "--ui-url", ui_url,
                "--project-id", proj_id,
                "--session-id", sess_id,
                "--execution-id", str(tool_json["execution_id"]),
                "--out-dir", str(out_dir),
            ]
            ui_res = subprocess.run(ui_cmd, cwd=str(den_dir), capture_output=True, text=True, timeout=180)
            (out_dir / "ui-reopen-driver.log").write_text(
                f"exit_code={ui_res.returncode}\n=== STDOUT ===\n{ui_res.stdout}\n=== STDERR ===\n{ui_res.stderr}\n",
                encoding="utf-8",
            )
            if ui_res.returncode != 0:
                raise RuntimeError(f"Playwright UI reopen check failed (rc={ui_res.returncode}):\n{ui_res.stdout}\n{ui_res.stderr}")
        finally:
            if vite_proc is not None:
                stop_proc(vite_proc, vite_fh)
            stop_proc(pw2, pw2_fh)

        ui_verdict = json.loads((out_dir / "ui-reopen-verdict.json").read_text(encoding="utf-8"))
        summary = {
            "status": "PASS",
            "platform": f"{platform.system().lower()}-{platform.machine().lower()}",
            "binary_path": str(binary),
            "binary_sha256": sha256_file(binary),
            "pw_portable_python_image_dir": "UNSET",
            "pw_portable_python_engine_dir": "UNSET",
            "project_id": proj_id,
            "session_id": sess_id,
            "execution_id": tool_json["execution_id"],
            "backend": tool_json["backend"],
            "engine_tag": tool_json.get("engine_tag"),
            "stdout_truncated": tool_json.get("stdout_truncated"),
            "witness_file_sha256": sha256_file(out_dir / "py09-den-witness.txt"),
            "retained_output_blobs": retained_blobs,
            "api_scope_artifacts": api_artifacts,
            "desktop_ui_scope": ui_verdict,
        }
        (out_dir / "reopen-witness-summary.json").write_text(json.dumps(summary, indent=2, sort_keys=True) + "\n", encoding="utf-8")
        print(f"PASS [PY09 reopen witness]: {out_dir / 'reopen-witness-summary.json'}")
    finally:
        shutil.rmtree(scratch, ignore_errors=True)


if __name__ == "__main__":
    main()
