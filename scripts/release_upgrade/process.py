"""Observe and stop only processes launched from the rehearsal installation."""
from __future__ import annotations

import json
import os
from pathlib import Path
import signal
import shutil
import subprocess
import time
import urllib.request


def wait_for(description, observe, seconds=180):
    deadline = time.monotonic() + seconds
    while True:
        value = observe()
        if value:
            return value
        if time.monotonic() >= deadline:
            raise TimeoutError(description)
        time.sleep(0.25)


def read_json(path: Path):
    try:
        return json.loads(path.read_text())
    except (FileNotFoundError, json.JSONDecodeError):
        return None


def process_identity(pid: int) -> str | None:
    result = subprocess.run(["ps", "-p", str(pid), "-o", "lstart=,comm="], capture_output=True, text=True)
    return result.stdout.strip() if result.returncode == 0 else None


class Installation:
    def __init__(self, app: Path, config: Path):
        import plistlib
        self.app, self.config = app, config
        info = plistlib.loads((app / "Contents/Info.plist").read_bytes())
        self.executable = app / "Contents/MacOS" / info["CFBundleExecutable"]
        self.owned = {}
        self.engine_paths = {}
        self.last_observation = {"state": "not_observed"}
        self.launched_at = time.time()

    def launch(self):
        self.clear_stale_daemon()
        self.launched_at = time.time()
        subprocess.run(["/usr/bin/open", "-n", "-j", "--env", "LYCAON_LLM_MOCK=1",
                        "--stdout", str(self.config / "desktop-launch.log"),
                        "--stderr", str(self.config / "desktop-launch.log"), str(self.app)], check=True, timeout=30)

    def clear_stale_daemon(self):
        """Forget a daemon record whose process has exited, so observation waits for the next engine."""
        record = self.config / "daemon.json"
        daemon = read_json(record)
        pid = daemon.get("pid") if isinstance(daemon, dict) else None
        if type(pid) is int and pid > 1 and process_identity(pid) is None:
            record.unlink(missing_ok=True)

    def app_running(self) -> bool:
        self.capture_owned()
        return any(kind == 1 and process_identity(pid) == identity for pid, (identity, kind) in self.owned.items())

    def capture_owned(self):
        helpers = self.config.glob("updates/installations/*/staging/*/update-helper")
        commands = {str(self.executable): 1, **{str(path): 0 for path in helpers},
                    str(self.app / "Contents/MacOS/pw"): 2,
                    str(self.app / "Contents/Helpers/Painted Wolf Code engine.app/Contents/MacOS/pw"): 2}
        result = subprocess.run(["ps", "-axo", "pid=,ppid=,comm="], check=True, capture_output=True, text=True)
        rows = [row.strip().split(None, 2) for row in result.stdout.splitlines()]
        rows = [(int(row[0]), int(row[1]), row[2]) for row in rows if len(row) == 3 and row[0].isdigit() and row[1].isdigit()]
        for pid, _, executable in rows:
            if executable in commands:
                identity = process_identity(pid)
                if identity:
                    self.owned[pid] = (identity, commands[executable])
                    if commands[executable] == 2:
                        self.engine_paths[pid] = executable
        changed = True
        while changed:
            changed = False
            for pid, parent, _ in rows:
                if pid not in self.owned and parent in self.owned and process_identity(parent) == self.owned[parent][0]:
                    identity = process_identity(pid)
                    if identity:
                        self.owned[pid] = (identity, 3)
                        changed = True

    def observe(self, version: str):
        self.capture_owned()
        self.last_observation = {"state": "daemon_missing", "expected_version": version,
                                 "owned": {pid: {"identity": identity, "kind": kind}
                                           for pid, (identity, kind) in self.owned.items()}}
        daemon = read_json(self.config / "daemon.json")
        if not isinstance(daemon, dict) or type(daemon.get("pid")) is not int or type(daemon.get("port")) is not int:
            return None
        pid, port = daemon["pid"], daemon["port"]
        self.last_observation["live_owned"] = {owned_pid: {"identity": identity, "kind": kind}
            for owned_pid, (identity, kind) in self.owned.items() if process_identity(owned_pid) == identity}
        self.last_observation.update(engine_pid=pid, port=port, state="engine_not_owned")
        if pid <= 1 or not 1 <= port <= 65535:
            raise ValueError("invalid rehearsal daemon identity")
        engine = process_identity(pid)
        if self.owned.get(pid) != (engine, 2):
            return None
        self.last_observation["state"] = "parent_unavailable"
        parent = subprocess.run(["ps", "-p", str(pid), "-o", "ppid="], capture_output=True, text=True)
        if parent.returncode or not parent.stdout.strip().isdigit():
            return None
        app_pid = int(parent.stdout.strip())
        app_identity = process_identity(app_pid)
        self.last_observation.update(app_pid=app_pid, app_identity=app_identity, state="app_not_owned")
        if self.owned.get(app_pid) != (app_identity, 1):
            return None
        self.owned[pid] = (engine, 2)
        self.owned[app_pid] = (app_identity, 1)
        self.last_observation["state"] = "health_unavailable"
        try:
            client = urllib.request.build_opener(urllib.request.ProxyHandler({}))
            with client.open(f"http://127.0.0.1:{port}/health", timeout=2) as response:
                health = json.load(response)
        except (OSError, ValueError) as error:
            self.last_observation["health_error"] = type(error).__name__
            return None
        self.last_observation.update(state="health_mismatch", health=health)
        if not isinstance(health, dict) or health.get("version") != version or health.get("status") != "ok":
            return None
        self.last_observation["state"] = "healthy"
        return {"health": health, "engine_pid": pid, "app_pid": app_pid, "port": port,
                "engine_executable": self.engine_paths[pid]}

    def healthy(self, version: str):
        try:
            return wait_for(f"installed app {version} never reached healthy startup", lambda: self.observe(version))
        except TimeoutError as error:
            raise TimeoutError(f"{error}; last observation: {json.dumps(self.last_observation, sort_keys=True)}") from error

    def retain_crashes(self, evidence):
        paths = {str(self.executable), *(str(path) for path in self.config.glob("updates/installations/*/staging/*/update-helper"))}
        retained = 0
        for root in (Path.home() / "Library/Logs/DiagnosticReports", Path("/Library/Logs/DiagnosticReports")):
            for path in root.glob("*.ips"):
                if retained >= 10:
                    return
                try:
                    stat = path.stat()
                    if path.is_symlink() or stat.st_mtime < self.launched_at or stat.st_size > 8 * 1024 * 1024:
                        continue
                    raw = path.read_text()
                    report = json.loads(raw.split("\n", 1)[1])
                    if report.get("procPath") not in paths:
                        continue
                    shutil.copyfile(path, evidence / f"native-crash-{retained}.ips")
                    retained += 1
                except (OSError, ValueError, IndexError):
                    continue

    def sample_startup(self, evidence):
        """Capture blocked native stacks before retiring only this installation's processes."""
        self.capture_owned()
        for pid, (identity, kind) in list(self.owned.items())[:10]:
            if kind not in (0, 1) or process_identity(pid) != identity:
                continue
            result = subprocess.run(["/usr/bin/sample", str(pid), "1", "1", "-file",
                                     str(evidence / f"startup-process-{pid}.txt")],
                                    capture_output=True, text=True, timeout=15)
            (evidence / f"startup-process-{pid}-status.json").write_text(
                json.dumps({"pid": pid, "identity": identity, "returncode": result.returncode}) + "\n")

    def stop(self, crash_app=False):
        self.capture_owned()
        errors = []
        # Retire helpers and app supervision before stopping captured engines.
        for pid, (identity, kind) in sorted(self.owned.items(), key=lambda item: item[1][1]):
            if process_identity(pid) != identity:
                continue
            try:
                os.kill(pid, signal.SIGKILL if crash_app and kind == 1 else signal.SIGTERM)
            except ProcessLookupError:
                continue
            deadline = time.monotonic() + 10
            while process_identity(pid) == identity and time.monotonic() < deadline:
                time.sleep(0.1)
            if process_identity(pid) == identity:
                try:
                    os.kill(pid, signal.SIGKILL)
                except ProcessLookupError:
                    continue
                try:
                    wait_for(f"captured process {pid} did not exit", lambda: process_identity(pid) != identity, 5)
                except TimeoutError as error:
                    errors.append(str(error))
        if errors:
            raise ValueError("; ".join(errors))
        self.owned.clear()
