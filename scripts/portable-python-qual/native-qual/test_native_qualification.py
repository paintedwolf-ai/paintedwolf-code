"""Contract tests for installed Portable Python evidence drivers."""
from collections import Counter
import contextlib
import hashlib
import importlib.util
import io
import json
from pathlib import Path
import subprocess
import sys
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch
import urllib.request
from xml.sax.saxutils import escape
import zipfile


HERE = Path(__file__).resolve().parent
REPO_ROOT = HERE.parents[2]
ENGINE_TAG = "pw-cpython-wasi-engine-v-test"
IMAGE_ID = "verified-image"
RESULT = {
    "execution_id": "exec-qualified",
    "backend": "native-aot",
    "engine_tag": ENGINE_TAG,
    "clean_completion": True,
    "exit_code": 0,
    "stdout_truncated": True,
}
REOPEN_OBSERVATION = {
    "status": "PASS",
    "is_tauri_wkwebview": True,
    "has_tauri_internals": True,
    "den_reopened_has_session": True,
    "files_reopened_has_artifact_name": True,
    "files_reopened_has_marker": True,
}


def load_driver(name):
    spec = importlib.util.spec_from_file_location(name, HERE / f"{name}.py")
    driver = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(driver)
    return driver


def json_file(path, value):
    path.write_text(json.dumps(value) + "\n", encoding="utf-8")


def write_workbook(path, freeze="A2", repo_rows=None, pair_counts=None):
    ns = "http://schemas.openxmlformats.org/spreadsheetml/2006/main"
    rel_ns = "http://schemas.openxmlformats.org/officeDocument/2006/relationships"

    if repo_rows is None:
        repo_rows = load_driver("verify-build-to-tool").load_expected_repos()

    def sheet(rows):
        rendered = []
        for number, row in enumerate(rows, 1):
            cells = "".join(
                f'<c r="{column}{number}" t="s"><v>0</v></c>' if value == "name" else
                f'<c r="{column}{number}" t="inlineStr"><is><t>{escape(value)}</t></is></c>' if isinstance(value, str) else
                f'<c r="{column}{number}"><v>{value}</v></c>'
                for column, value in zip("ABCDE", row)
            )
            rendered.append(f"<row>{cells}</row>")
        return (f'<worksheet xmlns="{ns}"><sheetViews><sheetView><pane topLeftCell="{freeze}" ySplit="1"/>'
                f'</sheetView></sheetViews><sheetData>{"".join(rendered)}</sheetData></worksheet>')

    with zipfile.ZipFile(path, "w") as workbook:
        workbook.writestr(
            "xl/workbook.xml",
            f'<workbook xmlns="{ns}" xmlns:r="{rel_ns}"><sheets>'
            '<sheet name="repositories" r:id="one"/><sheet name="counts_by_split_language" r:id="two"/>'
            '</sheets></workbook>',
        )
        workbook.writestr(
            "xl/_rels/workbook.xml.rels",
            '<Relationships><Relationship Id="one" Target="worksheets/1.xml"/>'
            '<Relationship Id="two" Target="/xl/worksheets/2.xml"/></Relationships>',
        )
        workbook.writestr(
            "xl/sharedStrings.xml",
            f'<sst xmlns="{ns}"><si><r><t>na</t></r><r><t>me</t></r></si></sst>',
        )
        workbook.writestr(
            "xl/worksheets/1.xml",
            sheet([["name", "language", "split", "license", "pinned_commit"]] + repo_rows),
        )
        # The layout that bench/fixtures/workbook.py writes: pairs, an empty row, then the totals.
        pairs = pair_counts or Counter((split, language) for _, language, split, *_ in repo_rows)
        totals = Counter(split for _, _, split, *_ in repo_rows)
        workbook.writestr("xl/worksheets/2.xml", sheet([
            ["split", "language", "count"], *([*pair, count] for pair, count in sorted(pairs.items())),
            [], ["split", "count"], *(list(total) for total in sorted(totals.items())),
        ]))


class SimulatedProcess:
    def __init__(self, pid):
        self.pid = pid
        self.stopped = False

    def poll(self):
        return 0 if self.stopped else None

    def terminate(self):
        self.stopped = True

    def wait(self, timeout=None):
        return 0

    kill = terminate


class InstalledScenario:
    """Retain real driver I/O. Substitute only external process and sidecar boundaries."""

    def __init__(self, root, driver, result=None, windows=True, verified=True, pending_checkpoint=None):
        self.driver = driver
        self.out = root / "evidence"
        self.engine_root = root / "engine-root"
        self.binary = root / "pw"
        self.tauri = root / "painted-wolf-code"
        self.workbook = driver.__name__ == "verify-build-to-tool"
        self.macos = driver.__name__ == "verify-py09-macos-tauri-reopen"
        self.result = RESULT.copy() if result is None else result
        self.windows = windows
        self.verified = verified
        self.pending_checkpoint = (
            {
                "id": "checkpoint",
                "kind": "tool_approval",
                "status": "pending",
                "tool_approval": {
                    "plan": {
                        "options": [{"decision_action": "approve", "id": "selected"}],
                    }
                },
            }
            if pending_checkpoint is None
            else pending_checkpoint
        )
        self.processes = []
        self.invocations = []
        self.approvals = []
        self.sidecar_profiles = []
        self.prompt_ids = []
        self.workbook_workflow_started = False
        self.session_polls = 0
        for binary in (self.binary, self.tauri):
            binary.write_text("test executable\n", encoding="utf-8")
            binary.chmod(0o700)
        image = self.engine_root / "portable-python" / "image"
        native = image.parent / "engine"
        image.mkdir(parents=True)
        native.mkdir()
        lib = native / "libpw_cpython_wasi.so"
        lib.write_bytes(b"native fixture")
        json_file(native / "artifact-manifest.json", {
            "engine_tag": ENGINE_TAG, "source_commit": "producer", "abi_version": 1,
            "library_sha256": hashlib.sha256(lib.read_bytes()).hexdigest(),
        })
        json_file(image / "image-manifest.json", {"image_id": IMAGE_ID, "bytecode": {"mode": "checked-hash"}})

    def start_provider(self, requests, result):
        self.result_path = result
        server = SimpleNamespace(shutdown=lambda: None)
        if self.macos:
            return server, 1111
        return server, 1111, {"calls": 2}

    def popen(self, args, *, env, stdout, stderr, cwd=None):
        self.invocations.append(list(args))
        assert not {"PW_PORTABLE_PYTHON_IMAGE_DIR", "PW_PORTABLE_PYTHON_ENGINE_DIR"} & env.keys()
        if args[0] == str(self.binary):
            self.sidecar_profiles.append(env["LYCAON_CONFIG_DIR"])
            assert env["LYCAON_ENGINE_ROOT"] == str(self.engine_root)
            stdout.write("/v1/host /v1/projects /v1/events\n")
            stdout.flush()
        if args[0] == str(self.tauri):
            assert env["LYCAON_ATTACH_ONLY"] == "1"
            assert env["LYCAON_CONFIG_DIR"] == self.sidecar_profiles[-1]
            json_file(self.out / "wkwebview-dom-observation.json", REOPEN_OBSERVATION)
        proc = SimulatedProcess(100 + len(self.processes))
        self.processes.append(proc)
        return proc

    def run(self, args, **kwargs):
        self.invocations.append(list(args))
        cmd = args[0]
        if cmd == "go":
            assert args == ["go", "run", "./cmd/portable-python-artifact", "-mode", "verify-bundle",
                            "-root", str(self.engine_root)]
            assert "PW_PORTABLE_PYTHON_ENGINE_MANIFEST" not in kwargs["env"]
            if not self.verified:
                raise subprocess.CalledProcessError(1, args)
        elif cmd == "node":
            self.assert_ui_scope(args)
            json_file(self.out / "ui-reopen-verdict.json", {"status": "PASS"})
        elif cmd == "swift":
            pid = int(args[-1])
            return subprocess.CompletedProcess(args, 0, json.dumps([{
                "owner_pid": pid, "window_number": 12, "is_onscreen": True, "bounds": {"Height": 800},
            }] if self.windows else []), "")
        elif cmd == "screencapture":
            if self.windows:
                assert args[1:3] == ["-l", "12"]
                Path(args[-1]).write_bytes(b"fixture screenshot")
        elif cmd not in {"ps", "file"}:
            raise AssertionError(f"unexpected external command: {args}")
        return subprocess.CompletedProcess(args, 0, "painted-wolf-code WebKit fixture\n", "")

    def assert_ui_scope(self, args):
        for flag, val in (("--project-id", "project-qualified"), ("--session-id", "session-qualified"),
                          ("--execution-id", RESULT["execution_id"])):
            assert args[args.index(flag) + 1] == val

    def client(self, base_url, token):
        return SimpleNamespace(req=self.request, req_text=lambda *_: "retained transcript\n")

    def request(self, method, path, body=None):
        if path == "/v1/providers":
            return 200, {}
        if path == "/v1/projects":
            self.workspace = Path(body["roots"][0]["path"])
            return 201, {"id": "project-qualified"}
        if path == "/v1/sessions":
            return 201, {"id": "session-qualified"}
        if path == "/v1/sessions/session-qualified/workflow-runs" and self.workbook:
            assert method == "POST"
            assert body["workflow_id"] == "portable-python-workbook"
            manifest = (self.workspace / ".paintedwolf" / "workflows" / body["workflow_id"] / "workflow.yaml")
            workflow = json.loads(manifest.read_text(encoding="utf-8"))
            assert workflow["coordinator_profile"] == "implement"
            assert workflow["version"] == body["workflow_version"]
            phases = {phase["id"]: phase for phase in workflow["phases"]}
            finish = phases[phases["workbook"]["next"]]
            assert finish["terminal"] and finish["complete_when"] == "orchestration_complete"
            self.workbook_workflow_started = True
            return 201, {"current_phase": "workbook"}
        if path.endswith("/prompts"):
            if self.workbook:
                assert self.workbook_workflow_started
            self.prompt_ids.append(body["operation_id"])
            if len(self.prompt_ids) == 1:
                from qual_wire import ApiRequestError
                raise ApiRequestError(method, path, 409, json.dumps({"code": "session_preparing"}))
            self.write_execution_evidence()
            return 200, {}
        if path.endswith("/checkpoints?status=pending"):
            pending = [self.pending_checkpoint]
            return 200, {"checkpoints": pending if self.session_polls == 1 else []}
        if path.endswith("/bootstrap"):
            pending = [self.pending_checkpoint]
            return 200, {"pending_checkpoints": pending if self.session_polls == 1 else []}
        if path.endswith("/checkpoints/checkpoint"):
            assert method == "POST"
            if body.get("kind") == "tool_approval" and body.get("action") == "approve":
                assert body.get("option_id"), f"missing option_id in checkpoint approval: {body}"
            self.approvals.append(body)
            return 200, {}
        if path.endswith("/messages"):
            return 200, [{"role": "tool", "content": "retained transcript"}]
        if path == "/v1/sessions/session-qualified":
            self.session_polls += 1
            status = "busy" if self.session_polls == 1 or self.workbook else "idle"
            return 200, {"status": status}
        raise AssertionError(f"unexpected request {method} {path}")

    def write_execution_evidence(self):
        assert self.workspace.is_dir()
        assert (self.workspace / ("workbook.py" if self.workbook else "py09_witness.py")).is_file()
        json_file(self.result_path, self.result)
        cfg = Path(self.sidecar_profiles[0])
        json_file(cfg / "executions.jsonl", {**RESULT, "runtime_image_id": IMAGE_ID, "actor": "implement"})
        for receipt in ("admissions.jsonl", "publications.jsonl"):
            json_file(cfg / receipt, {"execution_id": RESULT["execution_id"]})
        if self.workbook:
            write_workbook(self.workspace / "repositories.xlsx")
        else:
            (self.workspace / "py09-den-witness.txt").write_text("published marker\n", encoding="utf-8")
            (cfg / "stdout.txt").write_text(
                "PY09_RETAINED_STDOUT_BEGIN\n" + "w" * 70000 + "\nPY09_RETAINED_STDOUT_END\n",
                encoding="utf-8",
            )

    def run_main(self):
        args = [self.driver.__name__, "--engine-root", str(self.engine_root), "--repo-root", str(REPO_ROOT),
                "--out-dir", str(self.out)]
        if self.macos:
            args.extend(["--sidecar", str(self.binary), "--tauri-bin", str(self.tauri)])
        else:
            args.extend(["--binary", str(self.binary)])
        if self.workbook:
            args.extend(["--label", "staged", "--expected-image-id", IMAGE_ID])
        wait = "wait_for_health" if self.workbook else "wait_for_http"
        subprocess_port = SimpleNamespace(run=self.run, Popen=self.popen, STDOUT=subprocess.STDOUT,
                                          TimeoutExpired=subprocess.TimeoutExpired)
        with (patch.object(sys, "argv", args),
              patch.object(self.driver, "subprocess", subprocess_port),
              patch.object(self.driver, wait, lambda *a, **kw: None),
              patch.object(self.driver, "time", SimpleNamespace(time=lambda: 1000.0, sleep=lambda _: None)),
              patch.object(self.driver, "platform", SimpleNamespace(system=lambda: "Linux", machine=lambda: "x86_64")),
              patch.object(self.driver, "start_deterministic_provider", self.start_provider),
              patch.object(self.driver, "PwClient", self.client),
              patch.dict(self.driver.os.environ, {"PW_PORTABLE_PYTHON_ENGINE_MANIFEST": "foreign.yaml"}),
              contextlib.redirect_stdout(io.StringIO())):
            self.driver.main()


class InstalledQualificationTest(unittest.TestCase):
    def scenario(self, driver, **kwargs):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        return InstalledScenario(Path(tmp.name), load_driver(driver), **kwargs)

    def test_installed_workbook_verifies_current_pin_and_execution(self):
        scenario = self.scenario("verify-build-to-tool")
        scenario.run_main()
        verdict = json.loads((scenario.out / "staged-verdict.json").read_text())
        self.assertEqual(verdict["status"], "PASS")
        self.assertEqual(verdict["staged_engine"]["engine_tag"], ENGINE_TAG)
        self.assertEqual(verdict["tool_invocation"]["execution_id"], RESULT["execution_id"])
        self.assertEqual(verdict["tool_invocation"]["receipt_profile"], "implement")
        self.assertEqual(verdict["workbook_readback"]["split_totals"], {"train": 13, "holdout": 3})
        self.assertEqual(scenario.prompt_ids, [scenario.prompt_ids[0]] * 2)
        self.assertEqual(
            scenario.approvals,
            [{"kind": "tool_approval", "action": "approve", "option_id": "selected"}],
        )
        self.assertTrue(all(proc.stopped for proc in scenario.processes))

    def test_installed_probe_rejects_unresolved_tool_approval_checkpoint(self):
        for label, checkpoint in (
            (
                "no_approve_option",
                {
                    "id": "checkpoint",
                    "kind": "tool_approval",
                    "status": "pending",
                    "tool_approval": {"plan": {"options": [{"decision_action": "deny", "id": "deny-only"}]}},
                },
            ),
            (
                "flattened_plan_shape",
                {
                    "id": "checkpoint",
                    "kind": "tool_approval",
                    "status": "pending",
                    "plan": {"options": [{"decision_action": "approve", "id": "selected"}]},
                },
            ),
        ):
            with self.subTest(case=label):
                scenario = self.scenario("verify-build-to-tool", pending_checkpoint=checkpoint)
                with self.assertRaisesRegex(RuntimeError, "no approve option_id"):
                    scenario.run_main()
                self.assertEqual(scenario.approvals, [])
                self.assertFalse((scenario.out / "staged-verdict.json").exists())

    def test_installed_probe_rejects_failed_pin_check_before_boot(self):
        scenario = self.scenario("verify-build-to-tool", verified=False)
        with self.assertRaises(subprocess.CalledProcessError):
            scenario.run_main()
        self.assertEqual(scenario.processes, [])
        self.assertFalse((scenario.out / "staged-verdict.json").exists())

    def test_installed_probe_rejects_a_different_execution_receipt(self):
        scenario = self.scenario("verify-build-to-tool", result={**RESULT, "execution_id": "wrong-execution"})
        with self.assertRaisesRegex(AssertionError, "different executions"):
            scenario.run_main()
        self.assertFalse((scenario.out / "staged-verdict.json").exists())

    def test_workbook_parser_rejects_wrong_freeze_placement(self):
        scenario = self.scenario("verify-build-to-tool")
        invalid = scenario.engine_root / "bad.xlsx"
        write_workbook(invalid, freeze="C3")
        with self.assertRaisesRegex(AssertionError, "unexpected repositories freeze panes"):
            scenario.driver.verify_workbook_independent(invalid)

    def test_reopen_drivers_preserve_sidecar_and_ui_evidence(self):
        for name, result_file in (("verify-py09-den-reopen", "reopen-witness-summary.json"),
                                  ("verify-py09-macos-tauri-reopen", "native-reopen-summary.json")):
            with self.subTest(driver=name):
                scenario = self.scenario(name)
                scenario.run_main()
                verdict = json.loads((scenario.out / result_file).read_text())
                self.assertEqual(verdict["status"], "PASS")
                self.assertEqual(verdict["execution_id"], RESULT["execution_id"])
                self.assertEqual(scenario.sidecar_profiles, [scenario.sidecar_profiles[0]] * 2)
                self.assertTrue((scenario.out / "receipts/publications.jsonl").is_file())
                self.assertTrue((scenario.out / "api-reopen-messages.json").is_file())
                self.assertEqual(set(verdict["api_scope_artifacts"]),
                                 {path.name for path in scenario.out.glob("api-reopen-*")})
                for blob in verdict["retained_output_blobs"]:
                    raw = (scenario.out / blob["archived_file"]).read_bytes()
                    self.assertGreater(len(raw), 65000)
                    self.assertEqual(len(raw), blob["bytes"])
                    self.assertEqual(hashlib.sha256(raw).hexdigest(), blob["sha256"])
                self.assertTrue(all(proc.stopped for proc in scenario.processes))

    def test_archive_requires_readable_complete_retained_evidence(self):
        runtime = load_driver("verify-py09-den-reopen").qual_runtime
        with tempfile.TemporaryDirectory() as root:
            source, dest = Path(root) / "src", Path(root) / "dest"
            source.mkdir()
            partial = "PY09_RETAINED_STDOUT_BEGIN" + "x" * 65536
            (source / "partial").write_text(partial)
            unreadable = source / "inaccessible"
            unreadable.write_text(partial + "PY09_RETAINED_STDOUT_END")
            read = Path.read_text

            def read_text(path, **kwargs):
                if path == unreadable:
                    raise PermissionError
                return read(path, **kwargs)

            with patch.object(Path, "read_text", read_text):
                with self.assertRaises(PermissionError):
                    runtime.archive_run(source, dest, skip_unreadable=False)
                with self.assertRaises(AssertionError):
                    runtime.archive_run(source, dest, skip_unreadable=True)
                (source / "complete").write_text(partial + "PY09_RETAINED_STDOUT_END")
                evidence = runtime.archive_run(source, dest, skip_unreadable=True)
                self.assertEqual([blob["source_rel"] for blob in evidence], ["complete"])

    def test_native_reopen_rejects_dom_claim_without_live_native_window(self):
        scenario = self.scenario("verify-py09-macos-tauri-reopen", windows=False)
        with self.assertRaises(SystemExit) as stopped:
            scenario.run_main()
        self.assertEqual(stopped.exception.code, 1)
        verdict = json.loads((scenario.out / "native-reopen-summary.json").read_text())
        self.assertEqual(verdict["status"], "PARTIAL")
        self.assertTrue(all(proc.stopped for proc in scenario.processes))

    def test_provider_advertises_and_records_python_tool_result(self):
        for name, script in (("verify-build-to-tool", "workbook.py"),
                             ("verify-py09-den-reopen", "py09_witness.py"),
                             ("verify-py09-macos-tauri-reopen", "py09_witness.py")):
            with self.subTest(driver=name), tempfile.TemporaryDirectory() as temp:
                driver = load_driver(name)
                requests = Path(temp) / "provider.jsonl"
                result = Path(temp) / "result.txt"
                server, port, *_ = driver.start_deterministic_provider(requests, result)
                base = f"http://127.0.0.1:{port}"
                client = driver.PwClient(base, "fixture-token")
                with contextlib.ExitStack() as cleanup:
                    cleanup.callback(server.server_close)
                    cleanup.callback(server.shutdown)
                    wait = getattr(driver, "wait_for_health", None) or driver.wait_for_http
                    wait(base + "/health")
                    self.assertEqual(client.req("GET", "/api/tags")[1]["models"][0]["name"], "qual-deterministic")
                    self.assertEqual(client.req("GET", "/v1/models")[1]["data"][0]["id"], "qual-deterministic")
                    self.assertEqual(client.req("POST", "/api/show", {"model": "qual-deterministic"})[1]["capabilities"],
                                     ["completion", "tools"])
                    bad_json = urllib.request.Request(base + "/api/chat", data=b"{", method="POST")
                    with urllib.request.urlopen(bad_json) as response:
                        call = json.load(response)["message"]["tool_calls"][0]["function"]
                    self.assertEqual(call, {"name": "python", "arguments": {"script": script}})
                    _, completion = client.req("POST", "/api/chat", {"messages": [{"role": "tool", "content": "ok"}]})
                    self.assertTrue(completion["done"])
                    if name == "verify-build-to-tool":
                        self.assertFalse(result.exists())
                        response = json.dumps(RESULT)
                        client.req("POST", "/api/chat", {"messages": [{"role": "tool", "content": response}]})
                        self.assertEqual(json.loads(result.read_text()), RESULT)
                    else:
                        self.assertEqual(result.read_text(), "ok")
                    self.assertEqual(len(requests.read_text().splitlines()), 3 if name == "verify-build-to-tool" else 2)
                    self.assertIn('"status": "ok"', client.req_text("GET", "/health"))
                    with self.assertRaisesRegex(RuntimeError, "HTTP 404"):
                        client.req("POST", "/unknown", {})

    def test_workbook_verifier_rejects_mismatched_repository_rows(self):
        driver = load_driver("verify-build-to-tool")
        with tempfile.TemporaryDirectory() as tmp:
            bad_rows = [
                [f"repo-{n}", "go", "train" if n < 13 else "holdout", "MIT", "abcdef"]
                for n in range(16)
            ]
            xlsx = Path(tmp) / "fake-repos.xlsx"
            write_workbook(xlsx, repo_rows=bad_rows)
            with self.assertRaisesRegex(AssertionError, "do not match repos.yaml"):
                driver.verify_workbook_independent(xlsx)

    def test_workbook_verifier_rejects_wrong_counts_by_split_and_language(self):
        driver = load_driver("verify-build-to-tool")
        with tempfile.TemporaryDirectory() as tmp:
            xlsx = Path(tmp) / "miscounted.xlsx"
            write_workbook(xlsx, pair_counts={("train", "go"): 16})
            with self.assertRaisesRegex(AssertionError, "unexpected split/language counts"):
                driver.verify_workbook_independent(xlsx)

    def test_den_ui_activity_predicate_rejects_prompt_only_and_accepts_finished_activity(self):
        script_url = (HERE / "verify-py09-den-ui.mjs").resolve().as_uri()
        probe = (
            f"import {{ hasReopenedActivity }} from {json.dumps(script_url)};\n"
            "const out = {\n"
            "  prompt_only: hasReopenedActivity('Run py09_witness.py with the python tool to create py09-den-witness.txt and retained stdout.', 'exec-123'),\n"
            "  completed_text: hasReopenedActivity('PY09 witness completed', 'exec-123'),\n"
            "  stdout_marker: hasReopenedActivity('PY09_RETAINED_STDOUT_BEGIN', 'exec-123'),\n"
            "  execution_id: hasReopenedActivity('result exec-123', 'exec-123'),\n"
            "};\n"
            "console.log(JSON.stringify(out));\n"
        )
        proc = subprocess.run(
            ["node", "--input-type=module", "-e", probe],
            capture_output=True,
            text=True,
            check=True,
        )
        observed = json.loads(proc.stdout)
        self.assertEqual(
            observed,
            {"prompt_only": False, "completed_text": True, "stdout_marker": True, "execution_id": True},
        )
