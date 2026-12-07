"""Own one final installed desktop process and its actual engine connection."""
from __future__ import annotations

import json
import os
from pathlib import Path
import stat
import re
import subprocess
import threading
import time
import urllib.parse

from .app_api import EngineAPI
from .products import require_owned_guest
from .records import CaseUnavailable, CaseFailed
from ..campaign.environment import graphical_session
from ..campaign.runtime import SETUID_LAUNCHER, file_identity
from scripts.harness.supervise import stop_stack

LIMIT = 8 << 20
LAUNCH_POLICY = Path("/etc/paintedwolf/launch.json")


def process_identity(pid: int) -> dict:
    row = Path(f"/proc/{pid}/stat").read_text().rpartition(") ")[2].split()
    if len(row) < 20:
        raise ValueError("installed process identity is unavailable")
    return {"pid": pid, "parent_pid": int(row[1]), "start_time_ticks": int(row[19])}



def engine_image(pid: int) -> tuple:
    before = process_identity(pid)
    try:
        observed = Path(f"/proc/{pid}/exe").stat()
        identity = observed.st_dev, observed.st_ino, observed.st_size
    except PermissionError:
        # Nondumpable engines can hide proc-exe even from the actual launcher UID.
        try:
            result = subprocess.run(["/usr/bin/sudo", "-n", "/usr/bin/stat", "-L", "-c", "%d:%i:%s", f"/proc/{pid}/exe"],
                                    capture_output=True, timeout=10, check=False,
                                    env={"PATH": "/usr/bin:/bin", "LC_ALL": "C"})
        except (OSError, subprocess.SubprocessError) as error:
            raise CaseUnavailable("selected engine image observer is unavailable") from error
        if result.returncode:
            raise CaseUnavailable("selected engine image observer is unavailable")
        if not re.fullmatch(rb"[0-9]+:[0-9]+:[0-9]+\n", result.stdout):
            raise ValueError("selected engine image observer returned malformed identity")
        identity = tuple(int(value) for value in result.stdout.strip().split(b":"))
    if process_identity(pid) != before:
        raise ValueError("selected engine changed during image observation")
    return identity


def private_json(path: Path) -> dict:
    descriptor = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    with os.fdopen(descriptor, "rb") as stream:
        info = os.fstat(stream.fileno())
        if (not stat.S_ISREG(info.st_mode) or info.st_uid != os.getuid()
                or stat.S_IMODE(info.st_mode) & 0o077 or info.st_size > 4096):
            raise ValueError("installed process record is not a private owned regular file")
        raw = stream.read(4097)
        if len(raw) != info.st_size:
            raise ValueError("installed process record changed while reading")
        return json.loads(raw)


def desktop_display(session: dict) -> str:
    value = session.get("Display")
    if not value:
        owner = session.get("DesktopOwner", {})
        pid = owner.get("pid")
        if type(pid) is not int or pid <= 1:
            raise CaseUnavailable("native X11 session has no captured desktop owner")
        before = process_identity(pid)
        if before["start_time_ticks"] != owner.get("start_time_ticks"):
            raise ValueError("native X11 desktop owner changed before display observation")
        with Path(f"/proc/{pid}/environ").open("rb") as stream:
            raw = stream.read((256 << 10) + 1)
        if len(raw) > 256 << 10 or process_identity(pid) != before:
            raise ValueError("native X11 desktop environment changed or exceeded its bound")
        displays = [field[len(b"DISPLAY="):] for field in raw.split(b"\0") if field.startswith(b"DISPLAY=")]
        if len(displays) != 1:
            raise CaseUnavailable("native X11 desktop owner has no unique display")
        value = displays[0].decode("ascii")
    if not isinstance(value, str) or re.fullmatch(r":[0-9]{1,5}(?:\.[0-9]{1,2})?", value) is None:
        raise ValueError("native X11 display is not a local session display")
    return value


def session_environment(session: dict) -> dict:
    home, runtime = Path.home(), Path(f"/run/user/{os.getuid()}")
    info = runtime.stat()
    bus = runtime / "bus"
    if info.st_uid != os.getuid() or not stat.S_ISSOCK(bus.stat().st_mode):
        raise CaseUnavailable("native graphical session bus is unavailable")
    data_dirs = ":".join((
        str(home / ".local/share/flatpak/exports/share"),
        "/var/lib/flatpak/exports/share",
        "/usr/local/share",
        "/usr/share",
    ))
    result = {"HOME": str(home), "USER": home.name, "LOGNAME": home.name,
              "PATH": "/run/current-system/sw/bin:/usr/bin:/bin", "LC_ALL": "C.UTF-8",
              "XDG_RUNTIME_DIR": str(runtime), "DBUS_SESSION_BUS_ADDRESS": "unix:path=" + str(bus),
              "XDG_SESSION_ID": session["id"], "XDG_SESSION_TYPE": session["Type"],
              "XDG_CURRENT_DESKTOP": session["Desktop"],
              "XDG_DATA_DIRS": data_dirs}
    if session["Type"] == "wayland":
        sockets = [path for path in runtime.glob("wayland-*") if stat.S_ISSOCK(path.lstat().st_mode)
                   and path.lstat().st_uid == os.getuid()]
        if len(sockets) != 1:
            raise CaseUnavailable("native Wayland display socket is not uniquely selected")
        result["WAYLAND_DISPLAY"] = sockets[0].name
    else:
        result["DISPLAY"] = desktop_display(session)
        authority = home / ".Xauthority"
        if authority.is_file():
            result["XAUTHORITY"] = str(authority)
    return result


class InstalledApp:
    def __init__(
        self,
        binding: dict,
        *,
        arguments: list[str] | None = None,
        timeout: float = 60,
        dbus_session_bus_address: str | None = None,
        at_spi_bus_address: str | None = None,
        performance_capture: Path | None = None,
    ):
        self.binding, self.arguments, self.timeout = binding, arguments or [], timeout
        self.dbus_session_bus_address = dbus_session_bus_address
        self.at_spi_bus_address = at_spi_bus_address
        self.performance_capture = performance_capture
        if not 0 < timeout <= 300:
            raise ValueError("installed launcher readiness timeout exceeds its bound")
        for value in self.arguments:
            if not isinstance(value, str) or "\0" in value:
                raise ValueError("installed launcher arguments must be literal fixture paths")
            parsed = urllib.parse.urlsplit(value)
            path = Path(urllib.parse.unquote(parsed.path)) if parsed.scheme == "file" and not parsed.netloc else Path(value)
            if not path.is_absolute() or not path.exists() or parsed.scheme not in {"", "file"}:
                raise ValueError("installed launcher argument is not an existing absolute fixture path")
        self.process = None
        self.api = None
        self.observations = {"artifact": binding["artifact"], "source_commit": binding["source_commit"]}
        self._streams = {"app-stdout": bytearray(), "app-stderr": bytearray()}
        self._readers = []
        self._overflow = threading.Event()

    def __enter__(self):
        return self.start()

    def __exit__(self, kind, value, traceback):
        self.stop()

    def start(self):
        from .onboarding import onboard
        self.launch()
        try:
            onboard(self)
            return self.wait_ready()
        except BaseException as error:
            self.stop()
            if isinstance(error, (CaseUnavailable, CaseFailed)):
                error.observations, error.streams = self.observations, self.streams()
            raise

    def launch(self):
        if self.process is not None:
            raise ValueError("installed application was already launched")
        require_owned_guest(self.binding)
        session = graphical_session()
        environment = session_environment(session)
        if self.performance_capture is not None:
            environment['LYCAON_PERF_DEBUG'] = '1'
            environment['LYCAON_PERF_DEBUG_FILE'] = str(self.performance_capture)
        if self.dbus_session_bus_address is not None:
            prefix = "unix:path="
            if not self.dbus_session_bus_address.startswith(prefix):
                raise ValueError("isolated session bus address must use unix:path=")
            bus_path = Path(self.dbus_session_bus_address[len(prefix):])
            bus_info = bus_path.stat()
            if bus_info.st_uid != os.getuid() or not stat.S_ISSOCK(bus_info.st_mode):
                raise CaseUnavailable("isolated session bus socket is unavailable")
            environment["DBUS_SESSION_BUS_ADDRESS"] = self.dbus_session_bus_address
        if self.at_spi_bus_address is not None:
            if (
                not isinstance(self.at_spi_bus_address, str)
                or not self.at_spi_bus_address.startswith("unix:")
                or "\0" in self.at_spi_bus_address
            ):
                raise ValueError("AT-SPI bus address must use unix: transport")
            environment["AT_SPI_BUS_ADDRESS"] = self.at_spi_bus_address
        config = Path.home() / ".config/paintedwolf"
        daemon = config / "daemon.json"
        if daemon.exists():
            previous = private_json(daemon)
            pid = previous.get("pid")
            if type(pid) is int and pid > 1 and Path(f"/proc/{pid}").exists():
                raise CaseUnavailable("guest already has a running engine; preserving its owner")
        launcher = dict(self.binding["launcher"])
        path = Path(launcher.pop("path"))
        current = file_identity(path)
        current.pop("header")
        if current != launcher:
            raise ValueError("installed application launcher changed since final artifact binding")
        self.process = subprocess.Popen([str(path), *self.arguments], env=environment,
            stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.PIPE, start_new_session=True)
        self.observations.update({"launcher": self.binding["launcher"], "session": session,
                                  "launch_identity": process_identity(self.process.pid)})

        def capture(name, stream):
            with stream:
                while block := stream.read(64 << 10):
                    if len(self._streams[name]) + len(block) > LIMIT:
                        self._overflow.set()
                        return
                    self._streams[name].extend(block)

        self._readers = [threading.Thread(target=capture, args=(name, getattr(self.process, stream)), daemon=True)
                         for name, stream in (("app-stdout", "stdout"), ("app-stderr", "stderr"))]
        for reader in self._readers:
            reader.start()
        return self

    def wait_ready(self):
        if self.process is None:
            raise ValueError("installed application must be launched before readiness capture")
        deadline = time.monotonic() + self.timeout
        try:
            while time.monotonic() < deadline:
                if self.try_ready():
                    return self
                time.sleep(0.1)
            self.require_running()
            raise CaseUnavailable("installed application did not reach an owned engine API; onboarding or a native interaction driver may be required")
        except BaseException as error:
            self.stop()
            if isinstance(error, (CaseUnavailable, CaseFailed)):
                error.observations, error.streams = self.observations, self.streams()
            raise

    def require_running(self):
        if self.process is None:
            raise ValueError('installed application has no captured launch process')
        code = self.process.poll()
        if code is not None:
            self.observations['exit_code'] = code
            error = CaseFailed('selected installed application exited before its required interaction; exit code ' + str(code))
        elif self._overflow.is_set():
            error = CaseFailed('selected installed application exceeded its bounded startup output')
        else:
            return
        error.observations, error.streams = self.observations, self.streams()
        raise error

    def try_ready(self) -> bool:
        if self.process is None:
            return False
        self.require_running()
        self.require_engine()
        config = Path.home() / ".config/paintedwolf"
        try:
            return self._bind_engine(private_json(config / "daemon.json"), config)
        except (FileNotFoundError, ProcessLookupError):
            return False

    def _selected_generation(self, policy_path: Path | None = None) -> tuple[str, Path] | None:
        policy_path = LAUNCH_POLICY if policy_path is None else policy_path
        root = Path(self.binding["install_root"])
        generations = root / "generations"
        try:
            policy_info = policy_path.lstat()
        except FileNotFoundError:
            if generations.exists():
                raise ValueError("installed generations exist without an administrator launch policy") from None
            return None
        parent_info = policy_path.parent.lstat()
        if (not stat.S_ISDIR(parent_info.st_mode) or parent_info.st_uid != 0
                or stat.S_IMODE(parent_info.st_mode) & 0o022
                or not stat.S_ISREG(policy_info.st_mode) or policy_info.st_uid != 0
                or stat.S_IMODE(policy_info.st_mode) & 0o022 or policy_info.st_size > 65536):
            raise ValueError("administrator launch policy is not a bounded root-owned file")
        descriptor = os.open(policy_path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
        with os.fdopen(descriptor, "rb") as stream:
            raw = stream.read(65537)
        if len(raw) != policy_info.st_size:
            raise ValueError("administrator launch policy changed while reading")
        policy = json.loads(raw)
        if not isinstance(policy, dict) or type(policy.get("version")) is not int or policy["version"] != 1:
            raise ValueError("administrator launch policy has an unsupported version")
        gen_id = policy.get("manifest_sha256")
        if (not isinstance(gen_id, str) or re.fullmatch(r"[0-9a-f]{64}", gen_id) is None
                or policy.get("logical_install_root") != str(root)):
            raise ValueError("administrator launch policy differs from the selected installation root")
        gen_dir = generations / gen_id
        if policy.get("generation_root") != str(gen_dir):
            raise ValueError("administrator launch policy generation root differs from its manifest digest")
        for directory in (generations, gen_dir):
            dir_info = directory.lstat()
            if (not stat.S_ISDIR(dir_info.st_mode) or dir_info.st_uid != 0
                    or stat.S_IMODE(dir_info.st_mode) & 0o022):
                raise ValueError("selected generation directory is not root-owned and immutable")
        # Bind the selected generation cryptographically to the current candidate manifest.
        if (file_identity(root / "manifest.json")["sha256"] != gen_id
                or file_identity(gen_dir / "manifest.json")["sha256"] != gen_id):
            raise ValueError("selected generation manifest differs from the current candidate manifest")
        return gen_id, gen_dir

    def _expected_image_identity(self, rel_path: str, selected_generation: tuple[str, Path] | None) -> tuple[int, int, int] | None:
        root = Path(self.binding["install_root"])
        expected = self.binding["images"].get(str(root / rel_path))
        if expected is None:
            return None
        if selected_generation is None:
            return (expected["device"], expected["inode"], expected["bytes"])
        _, gen_dir = selected_generation
        candidate = file_identity(gen_dir / rel_path)
        if (candidate["sha256"] != expected["sha256"]
                or candidate["bytes"] != expected["bytes"]
                or candidate["mode"] != expected["mode"]):
            raise ValueError("selected generation executable differs from the sealed candidate image")
        return (candidate["device"], candidate["inode"], candidate["bytes"])

    def _verify_engine_lineage(self, engine: dict, selected_generation: tuple[str, Path] | None) -> None:
        launcher_path = self.binding.get("launcher", {}).get("path")
        if launcher_path != str(SETUID_LAUNCHER):
            if engine["parent_pid"] != self.process.pid:
                raise ValueError("installed engine is not the captured application's child")
            return
        try:
            shell = process_identity(engine["parent_pid"])
        except (FileNotFoundError, ProcessLookupError):
            raise ValueError("installed engine is not the captured application's child") from None
        expected_shell = self._expected_image_identity("bin/painted-wolf-code", selected_generation)
        if (expected_shell is None
                or engine_image(shell["pid"]) != expected_shell
                or process_identity(shell["pid"]) != shell):
            raise ValueError("installed engine parent differs from the selected final application image")
        if shell["parent_pid"] == self.process.pid:
            self.observations["shell_identity"] = shell
            return
        try:
            guardian = process_identity(shell["parent_pid"])
        except (FileNotFoundError, ProcessLookupError):
            raise ValueError("installed engine is not the captured application's child") from None
        expected_guardian = self._expected_image_identity("bin/pw-launch-entry", selected_generation)
        if (guardian["parent_pid"] != self.process.pid
                or expected_guardian is None
                or engine_image(guardian["pid"]) != expected_guardian
                or process_identity(guardian["pid"]) != guardian):
            raise ValueError("installed engine is not the captured application's child")
        self.observations["shell_identity"] = shell
        self.observations["guardian_identity"] = guardian

    def _bind_engine(self, record: dict, config: Path) -> bool:
        pid, port = record.get("pid"), record.get("port")
        if type(pid) is not int or pid <= 1 or record.get("host") not in {"127.0.0.1", "localhost"}:
            raise ValueError("installed engine record names a foreign endpoint")
        try:
            engine = process_identity(pid)
        except FileNotFoundError:
            return False
        selected_generation = None
        if self.binding.get("launcher", {}).get("path") == str(SETUID_LAUNCHER):
            selected_generation = self._selected_generation()
            if selected_generation is not None:
                self.observations["selected_generation_id"] = selected_generation[0]
        self._verify_engine_lineage(engine, selected_generation)
        expected_engine = self._expected_image_identity("bin/pw", selected_generation)
        if expected_engine is None or engine_image(pid) != expected_engine:
            raise ValueError("running engine differs from the selected final installed image")
        self.observations["engine_identity"] = engine
        api = EngineAPI(port)
        try:
            health = api.request("GET", "/health")
        except (OSError, ValueError):
            self.require_engine()
            return False
        self.require_engine()
        if health["status"] != 200:
            return False
        if process_identity(pid) != engine:
            raise ValueError("installed engine changed during readiness capture")
        # GUI launches keep their bearer in native memory. Public health proves
        # readiness; a pre-existing standalone token must independently authenticate.
        token_path = config / "api.token"
        try:
            descriptor = os.open(token_path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
        except FileNotFoundError:
            descriptor = None
        private_available = False
        if descriptor is not None:
            with os.fdopen(descriptor, "rb") as stream:
                info = os.fstat(stream.fileno())
                if not stat.S_ISREG(info.st_mode) or info.st_uid != os.getuid() or stat.S_IMODE(info.st_mode) & 0o077 or info.st_size > 4096:
                    raise ValueError("installed API token is not a private owned file")
                token = stream.read(4097).decode().strip()
            candidate = EngineAPI(port, token)
            try:
                private_available = candidate.request("GET", "/v1/providers")["status"] == 200
            except (OSError, ValueError):
                private_available = False
            if private_available:
                api = candidate
        if process_identity(pid) != engine:
            raise ValueError("installed engine changed during private API observation")
        self.observations["private_api_available"] = private_available
        self.api = api
        self.observations.update({"engine_identity": engine, "engine_port": port, "health": health})
        return True

    def require_engine(self):
        expected = self.observations.get("engine_identity")
        if expected is None:
            return
        try:
            actual = process_identity(expected["pid"])
        except (FileNotFoundError, ProcessLookupError):
            actual = None
        if actual != expected:
            error = CaseFailed("captured installed engine exited or changed during its required interaction")
            error.observations, error.streams = self.observations, self.streams()
            raise error

    def request(self, method: str, path: str, payload=None) -> dict:
        if self.api is None:
            raise CaseUnavailable("installed application has no captured ready engine")
        self.require_engine()
        return self.api.request(method, path, payload)

    def stop(self):
        if self.process is None:
            return
        stop_stack(self.process)
        for reader in self._readers:
            reader.join(timeout=3)
        self.observations.update({"exit_code": self.process.poll(), "output_limit": self._overflow.is_set(),
                                  "capture_complete": not any(reader.is_alive() for reader in self._readers)})
        self.api = None

    def streams(self) -> dict[str, bytes]:
        return {name: bytes(raw) for name, raw in self._streams.items()}
