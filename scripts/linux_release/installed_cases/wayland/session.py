"""Isolated headless sway (xwayland disable) session controller for pure-Wayland cases."""
from __future__ import annotations

import json
import os
from pathlib import Path
import shutil
import signal
import subprocess
import tempfile
import time
import urllib.request

from .templates import (
    _PEER_WINDOW_PY,
    _SWAY_CONFIG,
    _US_XKB_INPUT,
    _VK_COMBO_C,
    _VK_PROTOCOL_XML,
)
from ..records import CaseFailed, CaseUnavailable

_ONBOARDING_PRIORITY_LABELS = (
    "Files and chat",
    "Skip",
    "Skip for now",
    "Continue without a local model",
    "Continue without configuring a model",
    "Continue",
    "Get started",
    "Start",
    "Done",
)
_OWNED_AT_SPI_APP_NAMES = frozenset({
    "paintedwolf",
    "paintedwolfcode",
    "devpaintedwolfcode",
})
_COMPOSER_NAMES = frozenset({
    "describe your idea",
    "describe your idea…",
    "describe your idea...",
    "what would you like to work on?",
    "message",
    "ask anything",
    "chat input",
})


def _check_tools(required: tuple[str, ...]) -> dict[str, str]:
    found: dict[str, str] = {}
    missing: list[str] = []
    for name in required:
        path = shutil.which(name)
        if not path:
            missing.append(name)
        else:
            found[name] = path
    if missing:
        err = CaseUnavailable("pure-wayland-tooling-unavailable")
        err.observations = {"missing_tools": missing}
        raise err
    return found


def _walk_sway_tree(node: dict, output_name: str | None = None):
    cur_out = node.get("name") if node.get("type") == "output" else output_name
    yield cur_out, node
    for child in node.get("nodes", []) + node.get("floating_nodes", []):
        yield from _walk_sway_tree(child, cur_out)


def _extract_pw_nodes(tree: dict) -> tuple[list[dict], int, int]:
    pw_nodes: list[dict] = []
    xwayland_count = 0
    xdg_shell_count = 0
    for out_name, n in _walk_sway_tree(tree):
        if n.get("shell") == "xwayland":
            xwayland_count += 1
        if n.get("shell") == "xdg_shell":
            xdg_shell_count += 1
        if n.get("app_id") == "dev.paintedwolf.code" or (n.get("name") or "").startswith("Painted Wolf"):
            pw_nodes.append({
                "id": n.get("id"),
                "output": out_name,
                "name": n.get("name"),
                "app_id": n.get("app_id"),
                "shell": n.get("shell"),
                "pid": n.get("pid"),
                "visible": n.get("visible"),
                "focused": n.get("focused"),
                "border": n.get("border"),
                "current_border_width": n.get("current_border_width"),
                "rect": n.get("rect"),
                "deco_rect": n.get("deco_rect"),
                "window_rect": n.get("window_rect"),
            })
    return pw_nodes, xwayland_count, xdg_shell_count


class PureWaylandSession:
    """Isolated headless sway (xwayland disable) session hosting the installed app."""

    def __init__(self, binding: dict, *, need_vk_combo: bool = False, scratch_dir: Path | None = None):
        self.binding = binding
        self.need_vk_combo = need_vk_combo
        self._scratch_dir: Path | None = Path(scratch_dir) if scratch_dir is not None else None
        self.tmpdir: Path | None = None
        self.env: dict[str, str] = {}
        self._procs: list[subprocess.Popen] = []
        self._dbus_proc: subprocess.Popen | None = None
        self._sway_proc: subprocess.Popen | None = None
        self._app_proc: subprocess.Popen | None = None
        self._owned_app_pids: set[int] = set()
        self._prev_dbus_address: str | None = None
        self._prev_atspi_address: str | None = None
        self._dbus_exported = False
        self._app_out_file = None
        self._app_err_file = None
        self.vk_bin: Path | None = None
        self.us_xkb: Path | None = None
        self.app_stdout = b""
        self.app_stderr = b""

    def __enter__(self) -> PureWaylandSession:
        tools = ["sway", "swaymsg", "dbus-daemon"]
        if self.need_vk_combo:
            tools.extend(["gcc", "wayland-scanner", "xkbcomp"])
        _check_tools(tuple(tools))
        bound_launcher = (self.binding.get("launcher") or {}).get("path")
        launcher = Path(bound_launcher) if bound_launcher else Path("/usr/libexec/painted-wolf-code/pw-launch")
        if not launcher.is_file():
            raise CaseUnavailable("installed-pw-launch-unavailable")

        if self._scratch_dir is not None:
            self.tmpdir = self._scratch_dir
            self.tmpdir.mkdir(parents=True, exist_ok=True)
        else:
            self.tmpdir = Path(tempfile.mkdtemp(prefix="pw-wayland-case-", dir="/tmp"))
        try:
            home = self.tmpdir / "home"
            runtime = self.tmpdir / "run"
            home.mkdir(mode=0o700)
            runtime.mkdir(mode=0o700)
            (self.tmpdir / "sway.conf").write_text(_SWAY_CONFIG)

            if self.need_vk_combo:
                self._build_vk_combo()

            # Isolated session D-Bus without DISPLAY
            dbus_sock = runtime / "bus"
            self.env = {
                "PATH": os.environ.get("PATH", "/usr/bin:/bin"),
                "HOME": str(home),
                "XDG_RUNTIME_DIR": str(runtime),
                "XDG_SESSION_TYPE": "wayland",
                "XDG_CURRENT_DESKTOP": "sway",
                "WLR_BACKENDS": "headless",
                "WLR_LIBINPUT_NO_DEVICES": "1",
                "WLR_RENDERER": "pixman",
                "GDK_BACKEND": "wayland",
                "GTK_A11Y": "atspi",
                "ACCESSIBILITY_ENABLED": "1",
                "NO_AT_BRIDGE": "0",
                "DBUS_SESSION_BUS_ADDRESS": f"unix:path={dbus_sock}",
            }
            self._dbus_proc = subprocess.Popen(
                ["dbus-daemon", "--session", f"--address=unix:path={dbus_sock}", "--nofork"],
                stdout=subprocess.DEVNULL,
                stderr=subprocess.DEVNULL,
                env=self.env,
            )
            self._procs.append(self._dbus_proc)
            for _ in range(30):
                if dbus_sock.exists():
                    break
                time.sleep(0.1)
            # Export isolated session bus address to the current process (and clear any outer
            # AT_SPI_BUS_ADDRESS override) so in-process pyatspi/dbind connects to this session's
            # AT-SPI bus rather than aborting or leaking to an outer desktop bus.
            self._prev_dbus_address = os.environ.get("DBUS_SESSION_BUS_ADDRESS")
            self._prev_atspi_address = os.environ.get("AT_SPI_BUS_ADDRESS")
            os.environ["DBUS_SESSION_BUS_ADDRESS"] = self.env["DBUS_SESSION_BUS_ADDRESS"]
            os.environ.pop("AT_SPI_BUS_ADDRESS", None)
            self._dbus_exported = True

            atspi_bin = Path("/usr/libexec/at-spi-bus-launcher")
            if atspi_bin.is_file():
                self._procs.append(
                    subprocess.Popen(
                        [str(atspi_bin), "--launch-immediately"],
                        stdout=subprocess.DEVNULL,
                        stderr=subprocess.DEVNULL,
                        env=self.env,
                    )
                )
                time.sleep(0.4)
                for prop in ("IsEnabled", "ScreenReaderEnabled"):
                    subprocess.run(
                        [
                            "gdbus", "call", "--session", "--dest", "org.a11y.Bus",
                            "--object-path", "/org/a11y/bus",
                            "--method", "org.freedesktop.DBus.Properties.Set",
                            "org.a11y.Status", prop, "<true>",
                        ],
                        stdout=subprocess.DEVNULL,
                        stderr=subprocess.DEVNULL,
                        env=self.env,
                        check=False,
                    )

            self._sway_proc = subprocess.Popen(
                ["sway", "-c", str(self.tmpdir / "sway.conf")],
                stdout=subprocess.DEVNULL,
                stderr=subprocess.DEVNULL,
                env=self.env,
            )
            self._procs.append(self._sway_proc)
            for _ in range(50):
                socks = list(runtime.glob("sway-ipc.*.sock"))
                wls = [p for p in runtime.glob("wayland-*") if not p.name.endswith(".lock")]
                if socks and wls:
                    self.env["SWAYSOCK"] = str(socks[0])
                    self.env["WAYLAND_DISPLAY"] = wls[0].name
                    break
                time.sleep(0.2)
            if "SWAYSOCK" not in self.env or "WAYLAND_DISPLAY" not in self.env:
                raise CaseUnavailable("headless-sway-failed-to-initialize", {
                    "runtime_bytes": len(os.fsencode(runtime)),
                    "sway_socket_bytes": len(os.fsencode(runtime / f"sway-ipc.{os.getuid()}.{self._sway_proc.pid}.sock")),
                    "sway_returncode": self._sway_proc.poll(),
                    "dbus_socket_present": dbus_sock.is_socket(),
                    "runtime_entries": sorted(p.name[:96] for p in runtime.iterdir())[:16],
                })

            subprocess.run(
                [
                    "dbus-update-activation-environment",
                    "WAYLAND_DISPLAY", "XDG_CURRENT_DESKTOP", "XDG_SESSION_TYPE",
                    "GDK_BACKEND", "GTK_A11Y", "ACCESSIBILITY_ENABLED", "NO_AT_BRIDGE",
                ],
                stdout=subprocess.DEVNULL,
                stderr=subprocess.DEVNULL,
                env=self.env,
                check=False,
            )

            self._app_out_file = (self.tmpdir / "app-stdout.bin").open("wb")
            self._app_err_file = (self.tmpdir / "app-stderr.bin").open("wb")
            self._app_proc = subprocess.Popen(
                [str(launcher)],
                stdout=self._app_out_file,
                stderr=self._app_err_file,
                env=self.env,
            )
            self._procs.append(self._app_proc)
            deadline = time.monotonic() + 45.0
            while time.monotonic() < deadline:
                nodes, _, _ = self.pw_nodes()
                if nodes and self.health_status() == 200:
                    self._owned_app_pids = {
                        pid
                        for pid in (
                            getattr(self._app_proc, "pid", None),
                            *(n.get("pid") for n in nodes),
                        )
                        if isinstance(pid, int) and pid > 0
                    }
                    return self
                time.sleep(0.5)
            raise CaseFailed("installed app failed to reach healthy xdg_shell window under pure Wayland")
        except BaseException:
            self.__exit__(None, None, None)
            raise

    def _build_vk_combo(self) -> None:
        assert self.tmpdir is not None
        xkb_in = self.tmpdir / "us.xkb.in"
        self.us_xkb = self.tmpdir / "us.xkb"
        xkb_in.write_text(_US_XKB_INPUT)
        r = subprocess.run(["xkbcomp", "-xkb", str(xkb_in), str(self.us_xkb)], capture_output=True, check=False)
        if r.returncode != 0:
            raise CaseUnavailable("xkbcomp-us-keymap-unavailable")
        xml = self.tmpdir / "virtual-keyboard-unstable-v1.xml"
        hdr = self.tmpdir / "vk-client.h"
        proto = self.tmpdir / "vk-proto.c"
        src = self.tmpdir / "vk_combo.c"
        self.vk_bin = self.tmpdir / "vk_combo"
        xml.write_text(_VK_PROTOCOL_XML)
        src.write_text(_VK_COMBO_C)
        for cmd in (
            ["wayland-scanner", "client-header", str(xml), str(hdr)],
            ["wayland-scanner", "private-code", str(xml), str(proto)],
            ["gcc", "-O2", "-o", str(self.vk_bin), str(src), str(proto), "-lwayland-client"],
        ):
            res = subprocess.run(cmd, capture_output=True, check=False)
            if res.returncode != 0:
                raise CaseUnavailable("wayland-virtual-keyboard-helper-build-unavailable")

    def __exit__(self, exc_type, exc, tb) -> bool:
        if self._dbus_exported:
            if self._prev_dbus_address is None:
                os.environ.pop("DBUS_SESSION_BUS_ADDRESS", None)
            else:
                os.environ["DBUS_SESSION_BUS_ADDRESS"] = self._prev_dbus_address
            if self._prev_atspi_address is None:
                os.environ.pop("AT_SPI_BUS_ADDRESS", None)
            else:
                os.environ["AT_SPI_BUS_ADDRESS"] = self._prev_atspi_address
            self._dbus_exported = False
        for proc in reversed(self._procs):
            try:
                proc.terminate()
            except OSError:
                pass
        if self._procs:
            time.sleep(0.3)
        for proc in reversed(self._procs):
            try:
                proc.kill()
                proc.wait(timeout=2)
            except Exception:
                pass
        self._procs.clear()
        for attr in ("_app_out_file", "_app_err_file"):
            f = getattr(self, attr, None)
            if f is not None:
                try:
                    f.close()
                except OSError:
                    pass
                setattr(self, attr, None)
        if self.tmpdir is not None:
            for attr, fname in (("app_stdout", "app-stdout.bin"), ("app_stderr", "app-stderr.bin")):
                p = self.tmpdir / fname
                if p.is_file():
                    setattr(self, attr, p.read_bytes()[: 1 << 20])
            doc_mount = self.tmpdir / "run" / "doc"
            for umount in ("fusermount3", "fusermount"):
                if shutil.which(umount):
                    subprocess.run([umount, "-u", str(doc_mount)], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, check=False)
                    break
            shutil.rmtree(self.tmpdir, ignore_errors=True)
            self.tmpdir = None
        return False

    def run(self, cmd: list[str], *, timeout: float = 10.0) -> tuple[int, str, str]:
        p = subprocess.run(cmd, stdout=subprocess.PIPE, stderr=subprocess.PIPE, env=self.env, timeout=timeout, check=False)
        return p.returncode, p.stdout.decode("utf-8", "replace"), p.stderr.decode("utf-8", "replace")

    def swaymsg_json(self, kind: str):
        rc, out, err = self.run(["swaymsg", "-t", kind])
        if rc != 0:
            raise CaseFailed(f"swaymsg -t {kind} failed: rc={rc} err={err.strip()}")
        return json.loads(out)

    def swaymsg_cmd(self, command: str) -> dict:
        rc, out, err = self.run(["swaymsg", command])
        return {"rc": rc, "stdout": out.strip(), "stderr": err.strip()}

    def pw_nodes(self) -> tuple[list[dict], int, int]:
        return _extract_pw_nodes(self.swaymsg_json("get_tree"))

    def health_status(self) -> int | None:
        if self.tmpdir is None:
            return None
        for root in (self.tmpdir / "home", self.tmpdir / "run"):
            for c in root.rglob("daemon.json"):
                try:
                    d = json.loads(c.read_text())
                    with urllib.request.urlopen(f"http://{d.get('host', '127.0.0.1')}:{d['port']}/health", timeout=3) as r:
                        return r.status
                except Exception:
                    continue
        return None

    def xwayland_processes(self, proc_root: Path = Path("/proc")) -> tuple[int, str]:
        sway_pid = getattr(self._sway_proc, "pid", None)
        if not isinstance(sway_pid, int) or sway_pid <= 0:
            return 1, ""
        children: dict[int, list[tuple[int, str]]] = {}
        try:
            entries = list(proc_root.iterdir())
        except OSError:
            return 1, ""
        for entry in entries:
            if not entry.name.isdigit():
                continue
            try:
                stat = (entry / "stat").read_text(encoding="utf-8", errors="replace")
                lparen = stat.find("(")
                rparen = stat.rfind(")")
                if lparen < 0 or rparen <= lparen:
                    continue
                comm = stat[lparen + 1 : rparen]
                fields = stat[rparen + 2 :].split()
                if len(fields) < 2:
                    continue
                children.setdefault(int(fields[1]), []).append((int(entry.name), comm))
            except (OSError, ValueError):
                continue
        matches: list[str] = []
        queue = [sway_pid]
        seen = {sway_pid}
        while queue:
            cur = queue.pop(0)
            for child_pid, comm in children.get(cur, ()):
                if child_pid in seen:
                    continue
                seen.add(child_pid)
                if comm == "Xwayland":
                    matches.append(f"{child_pid} {comm}")
                queue.append(child_pid)
        if matches:
            return 0, "\n".join(matches)
        return 1, ""

    def send_vk_combos(self, *combos: str) -> tuple[int, str]:
        if self.vk_bin is None or self.us_xkb is None:
            raise CaseUnavailable("wayland-virtual-keyboard-helper-not-built")
        rc, _, err = self.run([str(self.vk_bin), str(self.us_xkb), *combos])
        return rc, err.strip()

    def type_text(self, text: str) -> tuple[int, str]:
        rc, _, err = self.run(["wtype", "-s", "200", "-d", "25", text, "-s", "150"])
        return rc, err.strip()

    def start_wl_copy(self, text: str) -> subprocess.Popen:
        proc = subprocess.Popen(
            ["wl-copy", "--foreground", "--type", "text/plain;charset=utf-8"],
            stdin=subprocess.PIPE,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.PIPE,
            env=self.env,
        )
        assert proc.stdin is not None
        proc.stdin.write(text.encode("utf-8"))
        proc.stdin.close()
        time.sleep(0.4)
        return proc

    def read_wl_paste(self) -> tuple[int, str, str]:
        return self.run(["wl-paste", "--no-newline"])

    def spawn_peer_window(self) -> subprocess.Popen:
        assert self.tmpdir is not None
        peer = self.tmpdir / "peer_window.py"
        peer.write_text(_PEER_WINDOW_PY)
        return subprocess.Popen(["python3", str(peer)], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, env=self.env)

    def focus_and_get_composer(self):
        try:
            import pyatspi
        except ImportError:
            raise CaseUnavailable("pyatspi-unavailable") from None

        def _owned_pids() -> set[int]:
            pids = set(self._owned_app_pids)
            app_pid = getattr(self._app_proc, "pid", None)
            if isinstance(app_pid, int) and app_pid > 0:
                pids.add(app_pid)
            return pids

        def pw_apps():
            desktop = pyatspi.Registry.getDesktop(0)
            owned_pids = _owned_pids()
            apps = []
            for i in range(desktop.childCount):
                child = desktop.getChildAtIndex(i)
                if child is None:
                    continue
                norm = "".join(ch for ch in (child.name or "").lower() if ch.isalnum())
                if norm not in _OWNED_AT_SPI_APP_NAMES:
                    continue
                if owned_pids:
                    get_pid = getattr(child, "get_process_id", None)
                    if not callable(get_pid):
                        continue
                    try:
                        child_pid = get_pid()
                    except Exception:
                        continue
                    if child_pid not in owned_pids:
                        continue
                apps.append(child)
            return apps

        def iter_desc(node, limit=4000):
            stack, seen = [node], 0
            while stack and seen < limit:
                cur = stack.pop()
                if cur is None:
                    continue
                seen += 1
                yield cur
                try:
                    for i in range(cur.childCount - 1, -1, -1):
                        stack.append(cur.getChildAtIndex(i))
                except Exception:
                    pass

        def find_once():
            roles = {pyatspi.ROLE_ENTRY, pyatspi.ROLE_TEXT, pyatspi.ROLE_DOCUMENT_TEXT, pyatspi.ROLE_PARAGRAPH}
            for app in pw_apps():
                for n in iter_desc(app):
                    try:
                        st = n.getState()
                        if n.getRole() in roles and st.contains(pyatspi.STATE_EDITABLE) and st.contains(pyatspi.STATE_SHOWING):
                            nm = (n.name or "").strip().lower()
                            if nm in _COMPOSER_NAMES:
                                text_iface = n.queryText()
                                if text_iface is None:
                                    continue
                                length = text_iface.characterCount
                                if type(length) is not int or length < 0 or not callable(getattr(text_iface, "getText", None)):
                                    continue
                                return n
                    except Exception:
                        pass
            return None

        # Dismiss first-launch onboarding if present.
        # Radio choices like "Files and chat" stay visible alongside "Continue", so click each
        # radio choice at most once before advancing with "Continue" / "Skip".
        one_shot_labels = {"Files and chat"}
        clicked_one_shot: set[str] = set()
        for _ in range(12):
            if find_once() is not None:
                break
            onboarding_buttons = {}
            for app in pw_apps():
                for n in iter_desc(app):
                    try:
                        st = n.getState()
                        if not (st.contains(pyatspi.STATE_SHOWING) and st.contains(pyatspi.STATE_SENSITIVE)):
                            continue
                        nm = (n.name or "").strip()
                        if not nm:
                            continue
                        role = n.getRole()
                        is_btn = role == pyatspi.ROLE_PUSH_BUTTON
                        for lbl in _ONBOARDING_PRIORITY_LABELS:
                            if lbl in clicked_one_shot:
                                continue
                            matches_onboarding = nm == lbl or (
                                lbl == "Files and chat"
                                and nm.startswith(lbl)
                                and not nm[len(lbl)].isalnum()
                            )
                            if matches_onboarding:
                                if lbl not in onboarding_buttons or is_btn:
                                    onboarding_buttons[lbl] = n
                                break
                    except Exception:
                        pass
            chosen_lbl = next((lbl for lbl in _ONBOARDING_PRIORITY_LABELS if lbl in onboarding_buttons), None)
            chosen = onboarding_buttons[chosen_lbl] if chosen_lbl is not None else None
            if chosen is None:
                break
            try:
                action = chosen.queryAction()
                did_act = bool(action is not None and action.nActions > 0 and action.doAction(0) is not False)
            except Exception:
                break
            if did_act and chosen_lbl in one_shot_labels:
                clicked_one_shot.add(chosen_lbl)
            time.sleep(0.8)

        for _ in range(15):
            comp = find_once()
            if comp is not None:
                self.swaymsg_cmd('[app_id="dev.paintedwolf.code"] focus')
                try:
                    comp_iface = comp.queryComponent()
                    focused = bool(comp_iface is not None and comp_iface.grabFocus())
                except (NotImplementedError, AttributeError):
                    focused = False
                if not focused:
                    raise CaseFailed("installed app composer refused AT-SPI grabFocus() under pure Wayland")
                return comp
            time.sleep(0.3)
        raise CaseFailed("installed app composer not found via AT-SPI under pure Wayland")

    def focus_and_get_clipboard_target(self) -> tuple[object, dict[str, str]]:
        """Return a focused editable target and honest metadata for clipboard/no-xwayland.

        Prefers the real named chat composer via focus_and_get_composer(). Only when the
        settled welcome shell does not mount the chat composer, navigates on the owned app
        (Settings -> AI providers -> Add AI provider, never toggle-closing Settings and
        never saving provider configuration) to the exact 'Provider name' entry and records
        that target explicitly in observations.
        """
        try:
            comp = self.focus_and_get_composer()
            return comp, {
                "target_surface": "chat-composer",
                "target_field": (getattr(comp, "name", None) or "").strip(),
            }
        except CaseFailed:
            pass

        try:
            import pyatspi
        except ImportError:
            raise CaseUnavailable("pyatspi-unavailable") from None

        def _owned_pids() -> set[int]:
            pids = set(self._owned_app_pids)
            app_pid = getattr(self._app_proc, "pid", None)
            if isinstance(app_pid, int) and app_pid > 0:
                pids.add(app_pid)
            return pids

        def pw_apps():
            desktop = pyatspi.Registry.getDesktop(0)
            owned_pids = _owned_pids()
            apps = []
            for i in range(desktop.childCount):
                child = desktop.getChildAtIndex(i)
                if child is None:
                    continue
                norm = "".join(ch for ch in (child.name or "").lower() if ch.isalnum())
                if norm not in _OWNED_AT_SPI_APP_NAMES:
                    continue
                if owned_pids:
                    get_pid = getattr(child, "get_process_id", None)
                    if not callable(get_pid):
                        continue
                    try:
                        child_pid = get_pid()
                    except Exception:
                        continue
                    if child_pid not in owned_pids:
                        continue
                apps.append(child)
            return apps

        def iter_desc(node, limit=4000):
            stack, seen = [node], 0
            while stack and seen < limit:
                cur = stack.pop()
                if cur is None:
                    continue
                seen += 1
                yield cur
                try:
                    for i in range(cur.childCount - 1, -1, -1):
                        stack.append(cur.getChildAtIndex(i))
                except Exception:
                    pass

        def find_provider_name_entry():
            roles = {pyatspi.ROLE_ENTRY, pyatspi.ROLE_TEXT, pyatspi.ROLE_DOCUMENT_TEXT, pyatspi.ROLE_PARAGRAPH}
            for app in pw_apps():
                for n in iter_desc(app):
                    try:
                        st = n.getState()
                        if n.getRole() in roles and st.contains(pyatspi.STATE_EDITABLE) and st.contains(pyatspi.STATE_SHOWING):
                            nm = (n.name or "").strip().lower()
                            if nm == "provider name":
                                text_iface = n.queryText()
                                if text_iface is None:
                                    continue
                                length = text_iface.characterCount
                                if type(length) is not int or length < 0 or not callable(getattr(text_iface, "getText", None)):
                                    continue
                                return n
                    except Exception:
                        pass
            return None

        nav_roles = {
            pyatspi.ROLE_PUSH_BUTTON,
            getattr(pyatspi, "ROLE_PAGE_TAB", 37),
            getattr(pyatspi, "ROLE_LIST_ITEM", 33),
        }
        settings_clicked = False
        for _ in range(8):
            if find_provider_name_entry() is not None:
                break
            welcome_nav = {}
            for app in pw_apps():
                for n in iter_desc(app):
                    try:
                        st = n.getState()
                        if not (st.contains(pyatspi.STATE_SHOWING) and st.contains(pyatspi.STATE_SENSITIVE)):
                            continue
                        nm = (n.name or "").strip()
                        role = n.getRole()
                        if role in nav_roles and nm in ("Add AI provider", "AI providers", "Settings"):
                            is_btn = role == pyatspi.ROLE_PUSH_BUTTON
                            if nm not in welcome_nav or is_btn:
                                welcome_nav[nm] = n
                    except Exception:
                        pass
            chosen = None
            chosen_is_settings = False
            for lbl in ("Add AI provider", "AI providers"):
                if lbl in welcome_nav:
                    chosen = welcome_nav[lbl]
                    break
            if chosen is None and not settings_clicked and "Settings" in welcome_nav:
                chosen = welcome_nav["Settings"]
                chosen_is_settings = True
            if chosen is None:
                time.sleep(0.5)
                continue
            try:
                action = chosen.queryAction()
                did_act = bool(action is not None and action.nActions > 0 and action.doAction(0) is not False)
            except Exception:
                break
            if did_act and chosen_is_settings:
                settings_clicked = True
            time.sleep(0.8)

        for _ in range(15):
            entry = find_provider_name_entry()
            if entry is not None:
                self.swaymsg_cmd('[app_id="dev.paintedwolf.code"] focus')
                try:
                    comp_iface = entry.queryComponent()
                    focused = bool(comp_iface is not None and comp_iface.grabFocus())
                except (NotImplementedError, AttributeError):
                    focused = False
                if not focused:
                    raise CaseFailed("installed app clipboard target refused AT-SPI grabFocus() under pure Wayland")
                return entry, {
                    "target_surface": "add-ai-provider-dialog",
                    "target_field": "Provider name",
                }
            time.sleep(0.3)
        raise CaseFailed("installed app composer and clipboard fallback entry not found via AT-SPI under pure Wayland")

    def read_composer_text(self, composer) -> str:
        t = composer.queryText()
        length = t.characterCount
        if type(length) is not int or length < 0:
            raise CaseFailed("installed app composer returned invalid AT-SPI text length")
        return t.getText(0, min(length, 65536)) if length > 0 else ""

    def send_compositor_physical_keys(self, keycodes: tuple[int, ...], altgr_pair: tuple[int, int]) -> None:
        """Deliver real physical evdev keycodes through a compositor-governed keyboard.

        Per Decision 087, wtype's ad-hoc virtual keyboard keymap bypasses compositor
        XKB layout translation and MUST NOT be used to verify physical layout switching.
        Headless sway with WLR_LIBINPUT_NO_DEVICES=1 has no physical evdev keyboard;
        raise CaseUnavailable until a compositor-governed device (e.g. QEMU virtio-keyboard)
        is attached.
        """
        raise CaseUnavailable("non-us-layout-requires-compositor-governed-physical-keyboard")

    def clear_composer(self, composer) -> None:
        self.send_vk_combos("ctrl+a", "backspace")
        time.sleep(0.2)

    def streams(self) -> dict[str, bytes]:
        return {"stdout": self.app_stdout, "stderr": self.app_stderr}


