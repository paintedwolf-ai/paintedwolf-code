"""Drive a pinned Den window for GB08 and keep the API and screenshots together."""
from __future__ import annotations

import argparse
from contextlib import contextmanager
import hashlib
from html import unescape
import json
import os
from pathlib import Path
import plistlib
import signal
import subprocess
import sys
import time
from typing import Callable

from grounding.sidecar_driver import IsolatedSidecarProcess

from .full_runner import _init_git_workspace
from .native_cases import NATIVE_CASES, opened_documents, read_opened_observation, run_native_case


ACTIONABLE_ROLES = ("push button", "link", "radio button")
PROBE_DIGEST = "7afa3bdd21643a0d2622e9e54c5e95da8b80198d11f7b06fed899c12839b33de"
PROBE = Path("/Applications/Grounding Keyboard Probe.app")


def _command(*argv: str) -> str:
    return subprocess.run(argv, check=True, capture_output=True, text=True).stdout.strip()


def _check_executable(path: Path, expected: str) -> None:
    with path.open("rb") as stream:
        digest = hashlib.sha256()
        for chunk in iter(lambda: stream.read(1 << 20), b""):
            digest.update(chunk)
    if digest.hexdigest() != expected:
        raise RuntimeError(f"Executable digest mismatch for {path}")


def _json(path: Path, value: dict) -> None:
    path.write_text(json.dumps(value, indent=2, sort_keys=True) + "\n", encoding="utf-8")


def _wait(read: Callable, description: str, seconds: float = 25):
    deadline = time.monotonic() + seconds
    while time.monotonic() < deadline:
        value = read()
        if value:
            return value
        time.sleep(0.1)
    raise TimeoutError(f"Did not observe {description}")


def _app_processes(binary: Path) -> dict[int, str]:
    rows = _command("/bin/ps", "-ax", "-o", "pid=,comm=").splitlines()
    pids = [int(pid) for row in rows for pid, _, command in [row.strip().partition(" ")]
            if command.strip() == str(binary)]
    return {pid: _command("/bin/ps", "-p", str(pid), "-o", "lstart=") for pid in pids}


def _gui_open(bundle: Path, directory: Path, *, env: dict | None = None, args=()) -> None:
    uid, user = str(os.getuid()), _command("/usr/bin/id", "-un")
    command = [
        "/usr/bin/sudo", "-n", "/bin/launchctl", "asuser", uid,
        "/usr/bin/sudo", "-n", "-u", user, "/usr/bin/open", "-n", "-a", str(bundle),
        "--stdout", str(directory / "gui.stdout.log"), "--stderr", str(directory / "gui.stderr.log"),
    ]
    for key, value in (env or {}).items():
        command.extend(["--env", f"{key}={value}"])
    if args:
        command.extend(["--args", *map(str, args)])
    # Keep the isolated fixture bearer out of any CalledProcessError command echo.
    result = subprocess.run(command, capture_output=True, text=True, check=False, timeout=15)
    if result.returncode:
        raise RuntimeError(f"GUI launch failed for {bundle.name} (exit {result.returncode})")


def _mac_boot(bundle: Path, binary: Path, root: Path, env: dict):
    if _app_processes(binary):
        raise RuntimeError("The selected Den bundle is already running.")
    _check_executable(PROBE / "Contents/MacOS/GroundingKeyboardProbe", PROBE_DIGEST)
    status = root / "gui-permissions.json"
    _gui_open(PROBE, root, args=("--status", status))
    _wait(status.is_file, "probe permission status")
    if json.loads(status.read_text()) != {"accessibility": True, "screenRecording": True}:
        raise RuntimeError("The installed keyboard probe lacks a required grant.")
    _gui_open(bundle, root, env=env)
    processes = _wait(lambda: _app_processes(binary), "the launched Den PID")
    if len(processes) != 1:
        raise RuntimeError("Expected one process for the selected Den executable.")
    (pid, start), = processes.items()

    def stop():
        if _app_processes(binary).get(pid) == start:
            os.kill(pid, signal.SIGTERM)
            _wait(lambda: _app_processes(binary).get(pid) != start, "owned Den exit")

    return MacWindow(bundle, pid), stop


class MacWindow:
    def __init__(self, bundle: Path, pid: int):
        self.bundle = bundle
        self.pid = pid

    def drive(self, directory: Path, name: str | None = None) -> dict:
        directory.mkdir()
        target = {"role": "AXButton", "name": name}
        steps = (
            [{"key": "Tab", "untilFocus": target, "maxPresses": 24},
             {"key": "Return", "requireFocus": target}]
            if name else [{"key": "Tab"}]
        )
        sequence = directory / "key-sequence.json"
        sequence.write_text(json.dumps(steps), encoding="utf-8")
        _gui_open(PROBE, directory, args=(self.pid, self.bundle, directory, sequence))
        receipt = directory / "native-keyboard-result.json"
        error = directory / "native-keyboard-error.log"

        def read():
            if error.is_file():
                raise RuntimeError(error.read_text(encoding="utf-8"))
            return json.loads(receipt.read_text(encoding="utf-8")) if receipt.is_file() else None

        data = _wait(read, "keyboard and screenshot receipt", 40)
        if data["appPID"] != self.pid or data["key"] != "Sequence":
            raise RuntimeError("Probe returned a receipt for a different desktop run.")
        if not (directory / "native-den-macos.png").is_file():
            raise RuntimeError("The reported probe action has no screenshot.")
        return data


@contextmanager
def _desktop(app: Path, binary: Path, root: Path, sidecar: IsolatedSidecarProcess):
    env = {
        "LYCAON_ATTACH_ONLY": "1",
        "LYCAON_DEV": "1",
        "LYCAON_CONFIG_DIR": str(sidecar.config_dir),
        "LYCAON_API_TOKEN": sidecar.token,
    }
    if sys.platform == "darwin":
        window, stop = _mac_boot(app, binary, root, env)
    else:
        from .native_linux import boot
        window, stop = boot(binary, root, env)
    try:
        yield window
    finally:
        stop()


def _native_linux_presentation(state: str, nodes: list[dict], refusal: str | None) -> dict:
    """Check rendered labels and controls after the API has classified the message."""
    controls = {
        row["name"] for row in nodes if row["role"] in ACTIONABLE_ROLES
    }
    rendered = "\n".join(f"{row['name']} {row['text']}" for row in nodes)
    checks = {
        "grounded": {"grounding_badge": "Grounded" in controls, "fixture_link": "app.go:3" in controls},
        "exempt": {"grounding_badge_absent": not ({"Grounded", "Partial"} & controls)},
        "host_added": {"host_label": "Host-added (observed)" in rendered},
        "refused": {"refusal_code": bool(refusal and refusal in rendered),
                    "invalid_link_absent": not any("read#99" in name for name in controls)},
        "withheld_note": {"withheld_fixture_absent": "Mid-turn note citing fabricated" not in rendered},
        "empty": {"empty_label_visible": "nowhere" in rendered,
                  "empty_link_absent": "nowhere" not in controls,
                  "valid_link_visible": "app.go:3" in controls},
    }[state]
    return {"checks": checks, "passed": all(checks.values())}


def _view_ready(content: str):
    # A literal fixture marker is used only to wait for the rendered row.
    marker = unescape(content.split("[", 1)[0]).split("<", 1)[0].rstrip()
    if not marker:
        raise ValueError("A visible closeout fixture has no non-link marker.")
    return lambda nodes: any(marker in row["name"] or marker in row["text"] for row in nodes)


def _refused_transcript_active_links(nodes: list[dict[str, str]]) -> list[str]:
    """Return actionable citation link names exposed on a refused transcript before detail view."""
    return [
        row["name"]
        for row in nodes
        if row.get("role") in ACTIONABLE_ROLES and "read#99" in (row.get("name") or "")
    ]


def _run(args) -> dict:
    case = next(case for case in NATIVE_CASES if case.selector == args.selector)
    root = args.output.resolve()
    root.mkdir(parents=True, mode=0o700)
    if _command("git", "-C", str(args.product_root), "rev-parse", "HEAD") != args.product_commit:
        raise RuntimeError("Native runner product checkout does not match the requested commit.")
    if args.app.is_dir():
        with (args.app / "Contents/Info.plist").open("rb") as stream:
            binary = args.app / "Contents/MacOS" / plistlib.load(stream)["CFBundleExecutable"]
    else:
        binary = args.app
    binary = binary.resolve(strict=True)
    _check_executable(binary, args.desktop_sha256)
    workspace = root / "GB08 desktop fixture"
    _init_git_workspace(workspace)
    sidecar = IsolatedSidecarProcess(
        args.engine, product_root=args.product_root, config_dir=root / "engine",
        workspace_dir=workspace, expected_sha256=args.engine_sha256, trace_friction=True,
    )
    with sidecar as client:
        project_id = client.create_project(workspace)["id"]
        provenance = sidecar.build_run_manifest()
        result = run_native_case(
            case, client, sidecar=sidecar, project_id=project_id, workspace=workspace,
            manifest=provenance, trace_log=root / "engine" / "sidecar.log",
        )
        result["desktop_sha256"] = args.desktop_sha256
        result["run_manifest"] = provenance.to_dict()
        _json(root / "api.json", result)
        if result["headless_divergences"] or not result["typed_api"]["passed"]:
            raise RuntimeError("The real engine did not produce the expected typed transcript.")
        with _desktop(args.app, binary, root, sidecar) as window:
            window.drive(root / "project", f"Open {workspace.name}")
            window.drive(root / "open-transcript", case.selector)
            typed = result["typed_api"]
            if sys.platform == "darwin":
                window.drive(root / "transcript")
            else:
                receipt = window.observe(root / "transcript", _view_ready(typed["closeout_content"]))
                result["desktop"] = _native_linux_presentation(
                    case.state, receipt["nodes"], typed["grounding"].get("hint_code"),
                )
            if case.state in {"grounded", "empty", "host_added"}:
                if case.state == "host_added":
                    window.drive(root / "open-host-added", "Grounded")
                    if sys.platform != "darwin":
                        details = window.observe(root / "host-added", lambda nodes: any(
                            "Host-added (observed)" in row["name"] or "Host-added (observed)" in row["text"]
                            for row in nodes
                        ))
                        result["desktop"] = _native_linux_presentation(case.state, details["nodes"], None)
                before = opened_documents(sidecar.store_db_path, project_id)
                citation = result["typed_api"]["supported_fixture_targets"][0]
                label = citation["path"]
                if line := citation.get("line"):
                    label += f":{line}"
                window.drive(root / "open-citation", label)
                result["opened_observation"] = _wait(
                    lambda: read_opened_observation(
                        client, project_id, before, opened_documents(sidecar.store_db_path, project_id),
                        citation, workspace / citation["path"],
                    ),
                    "opened fixture document and exact file digest",
                )
            if case.state == "refused":
                if sys.platform != "darwin":
                    active_links = _refused_transcript_active_links(receipt["nodes"])
                    result["desktop_transcript"] = {**result["desktop"], "active_links": active_links}
                    if active_links:
                        raise RuntimeError("Refused transcript exposed an active citation link before detail view.")
                window.drive(root / "open-typed-refusal", "Partial")
                if sys.platform != "darwin":
                    code = typed["grounding"]["hint_code"]
                    details = window.observe(root / "typed-refusal", lambda nodes: any(
                        code in row["name"] or code in row["text"] for row in nodes
                    ))
                    result["desktop"] = _native_linux_presentation(case.state, details["nodes"], code)
            window.drive(root / "final")
    return result


def main() -> None:
    cli = argparse.ArgumentParser(description=__doc__)
    cli.add_argument("--selector", required=True, choices=[case.selector for case in NATIVE_CASES])
    for name in ("app", "product-root", "engine", "output"):
        cli.add_argument(f"--{name}", type=Path, required=True)
    for name in ("desktop-sha256", "engine-sha256", "product-commit"):
        cli.add_argument(f"--{name}", required=True)
    args = cli.parse_args()
    result = _run(args)
    result["screenshot_review"] = "pending_lead_review"
    _json(args.output / "native-result.json", result)


if __name__ == "__main__":
    main()
