"""Real installed-product pure-Wayland drivers inside isolated headless sway (xwayland disable).

Covers the 5 live-proven pure-Wayland installed cases:
1. clipboard/no-xwayland
2. windowing/tiling-and-multi-window
3. windowing/mixed-scale-monitors
4. windowing/client-and-server-decorations
5. input/non-us-layout
"""
from __future__ import annotations

import json
import os
from pathlib import Path
import secrets
import shutil
import signal
import subprocess
import sys
import tempfile
import time
import urllib.request

from .records import CaseFailed, CaseUnavailable, retain

PURE_WAYLAND_CASES = frozenset({
    ("clipboard", "no-xwayland"),
    ("windowing", "tiling-and-multi-window"),
    ("windowing", "mixed-scale-monitors"),
    ("windowing", "client-and-server-decorations"),
    ("input", "non-us-layout"),
})

NON_US_PHYSICAL_KEYCODES = (21, 44, 39)  # evdev KEY_Y, KEY_Z, KEY_SEMICOLON
NON_US_ALTGR_KEYCODE = (100, 18)  # evdev KEY_RIGHTALT + KEY_E -> '€' under de
NON_US_EXPECTED_US_PREFIX = "yz;"
NON_US_EXPECTED_DE = "zyö€"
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

_SWAY_CONFIG = """\
xwayland disable
output HEADLESS-1 mode 1280x800@60Hz scale 1 pos 0 0
input * xkb_layout "de"
default_border normal 2
"""

_US_XKB_INPUT = """\
xkb_keymap {
  xkb_keycodes  { include "evdev+aliases(qwerty)" };
  xkb_types     { include "complete" };
  xkb_compat    { include "complete" };
  xkb_symbols   { include "pc+us+inet(evdev)" };
};
"""

_VK_PROTOCOL_XML = """\
<?xml version="1.0" encoding="UTF-8"?>
<protocol name="virtual_keyboard_unstable_v1">
  <interface name="zwp_virtual_keyboard_v1" version="1">
    <request name="keymap">
      <arg name="format" type="uint"/>
      <arg name="fd" type="fd"/>
      <arg name="size" type="uint"/>
    </request>
    <request name="key">
      <arg name="time" type="uint"/>
      <arg name="key" type="uint"/>
      <arg name="state" type="uint"/>
    </request>
    <request name="modifiers">
      <arg name="mods_depressed" type="uint"/>
      <arg name="mods_latched" type="uint"/>
      <arg name="mods_locked" type="uint"/>
      <arg name="group" type="uint"/>
    </request>
    <request name="destroy" type="destructor"/>
  </interface>
  <interface name="zwp_virtual_keyboard_manager_v1" version="1">
    <request name="create_virtual_keyboard">
      <arg name="seat" type="object" interface="wl_seat"/>
      <arg name="id" type="new_id" interface="zwp_virtual_keyboard_v1"/>
    </request>
  </interface>
</protocol>
"""

_VK_COMBO_C = """\
#define _GNU_SOURCE
#include <fcntl.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mman.h>
#include <sys/stat.h>
#include <unistd.h>
#include <wayland-client.h>
#include "vk-client.h"

static struct wl_seat *seat = NULL;
static struct zwp_virtual_keyboard_manager_v1 *vk_mgr = NULL;

static void reg_global(void *data, struct wl_registry *reg, uint32_t name, const char *iface, uint32_t ver) {
    (void)data; (void)ver;
    if (strcmp(iface, wl_seat_interface.name) == 0) {
        seat = wl_registry_bind(reg, name, &wl_seat_interface, 1);
    } else if (strcmp(iface, zwp_virtual_keyboard_manager_v1_interface.name) == 0) {
        vk_mgr = wl_registry_bind(reg, name, &zwp_virtual_keyboard_manager_v1_interface, 1);
    }
}
static void reg_remove(void *data, struct wl_registry *reg, uint32_t name) { (void)data; (void)reg; (void)name; }
static const struct wl_registry_listener reg_listener = { reg_global, reg_remove };

static void send_key(struct wl_display *d, struct zwp_virtual_keyboard_v1 *vk, uint32_t code, uint32_t state) {
    zwp_virtual_keyboard_v1_key(vk, 100, code, state);
    wl_display_flush(d);
    usleep(30000);
}

int main(int argc, char **argv) {
    if (argc < 3) return 2;
    int kfd = open(argv[1], O_RDONLY);
    if (kfd < 0) return 1;
    struct stat st;
    if (fstat(kfd, &st) < 0) { close(kfd); return 1; }
    size_t sz = (size_t)st.st_size + 1;
    char *buf = calloc(1, sz);
    if (!buf || read(kfd, buf, (size_t)st.st_size) != st.st_size) { close(kfd); free(buf); return 1; }
    close(kfd);
    int mfd = memfd_create("xkb", MFD_CLOEXEC);
    if (mfd < 0 || write(mfd, buf, sz) != (ssize_t)sz) { free(buf); return 1; }
    lseek(mfd, 0, SEEK_SET);
    free(buf);
    struct wl_display *d = wl_display_connect(NULL);
    if (!d) return 1;
    struct wl_registry *reg = wl_display_get_registry(d);
    wl_registry_add_listener(reg, &reg_listener, NULL);
    wl_display_roundtrip(d);
    if (!seat || !vk_mgr) return 1;
    struct zwp_virtual_keyboard_v1 *vk = zwp_virtual_keyboard_manager_v1_create_virtual_keyboard(vk_mgr, seat);
    zwp_virtual_keyboard_v1_keymap(vk, WL_KEYBOARD_KEYMAP_FORMAT_XKB_V1, mfd, (uint32_t)sz);
    wl_display_roundtrip(d);
    close(mfd);
    usleep(150000);
    for (int i = 2; i < argc; i++) {
        const char *cmd = argv[i];
        uint32_t code = 0;
        int ctrl = 0;
        if (strcmp(cmd, "ctrl+v") == 0) { ctrl = 1; code = 47; }
        else if (strcmp(cmd, "ctrl+c") == 0) { ctrl = 1; code = 46; }
        else if (strcmp(cmd, "ctrl+a") == 0) { ctrl = 1; code = 30; }
        else if (strcmp(cmd, "backspace") == 0) { ctrl = 0; code = 14; }
        else continue;
        if (ctrl) {
            send_key(d, vk, 29, 1);
            zwp_virtual_keyboard_v1_modifiers(vk, 4, 0, 0, 0); wl_display_flush(d); usleep(30000);
        }
        send_key(d, vk, code, 1);
        send_key(d, vk, code, 0);
        if (ctrl) {
            zwp_virtual_keyboard_v1_modifiers(vk, 0, 0, 0, 0); wl_display_flush(d); usleep(30000);
            send_key(d, vk, 29, 0);
        }
        usleep(120000);
    }
    usleep(300000);
    zwp_virtual_keyboard_v1_destroy(vk);
    wl_display_roundtrip(d);
    wl_display_disconnect(d);
    return 0;
}
"""

_PEER_WINDOW_PY = """\
import gi
gi.require_version("Gtk", "3.0")
from gi.repository import Gtk
w = Gtk.Window(title="pw-wayland-tiling-peer")
w.set_default_size(400, 400)
w.show_all()
Gtk.main()
"""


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
            self.tmpdir = Path(tempfile.mkdtemp(prefix="pw-wayland-case-"))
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
                raise CaseUnavailable("headless-sway-failed-to-initialize")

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


def _assert_pure_wayland(session: PureWaylandSession) -> dict:
    display = session.env.get("DISPLAY")
    xw_rc, xw_procs = session.xwayland_processes()
    nodes, xw_nodes, xdg_nodes = session.pw_nodes()
    proof = {
        "display_env": display,
        "xwayland_pgrep_rc": xw_rc,
        "xwayland_procs": xw_procs,
        "xwayland_nodes_count": xw_nodes,
        "xdg_shell_nodes_count": xdg_nodes,
    }
    if display is not None or xw_rc == 0 or xw_nodes > 0:
        raise CaseFailed(f"pure Wayland precondition violated: XWayland detected ({proof})")
    if not nodes or xdg_nodes < 1:
        raise CaseFailed("installed app did not expose an xdg_shell window under pure Wayland")
    return proof


def _run_clipboard_no_xwayland(session: PureWaylandSession, obs: dict) -> None:
    _check_tools(("wl-copy", "wl-paste", "wtype"))
    obs["pure_wayland_pre"] = _assert_pure_wayland(session)
    if hasattr(session, "focus_and_get_clipboard_target"):
        composer, target_meta = session.focus_and_get_clipboard_target()
        obs.update(target_meta)
    else:
        composer = session.focus_and_get_composer()

    # 1. Paste-in: wl-copy -> standard-XKB Ctrl+V -> AT-SPI queryText()
    marker_in = f"pw-wayland-in-{secrets.token_hex(6)}"
    wl = session.start_wl_copy(marker_in)
    try:
        vk_rc, vk_err = session.send_vk_combos("ctrl+v")
        obs["paste_in_vk_rc"] = vk_rc
        if vk_rc != 0:
            raise CaseFailed(f"standard-XKB virtual keyboard Ctrl+V failed: rc={vk_rc} err={vk_err}")
        observed_in = ""
        matched_in = False
        for _ in range(20):
            observed_in = session.read_composer_text(composer)
            if marker_in in observed_in:
                matched_in = True
                break
            time.sleep(0.15)
    finally:
        wl.terminate()
        try:
            wl.wait(timeout=2)
        except Exception:
            wl.kill()
    obs["paste_in_matched"] = matched_in
    obs["paste_in_length"] = len(observed_in)
    if not matched_in:
        raise CaseFailed("installed app composer did not receive pasted Wayland clipboard marker")

    # 2. Copy-out: clear -> type marker_out -> Ctrl+A + Ctrl+C -> wl-paste
    session.send_vk_combos("ctrl+a", "backspace")
    marker_out = f"pw-wayland-out-{secrets.token_hex(6)}"
    wt_rc, wt_err = session.type_text(marker_out)
    if wt_rc != 0:
        raise CaseFailed(f"wtype failed typing marker_out: rc={wt_rc} err={wt_err}")
    vk_rc2, vk_err2 = session.send_vk_combos("ctrl+a", "ctrl+c")
    if vk_rc2 != 0:
        raise CaseFailed(f"standard-XKB virtual keyboard Ctrl+A/Ctrl+C failed: rc={vk_rc2} err={vk_err2}")
    time.sleep(0.3)
    wp_rc, wp_out, wp_err = session.read_wl_paste()
    obs["copy_out_wl_paste_rc"] = wp_rc
    obs["copy_out_matched"] = (wp_rc == 0 and marker_out in wp_out)
    if not obs["copy_out_matched"]:
        raise CaseFailed(f"installed app Ctrl+C did not publish marker to Wayland clipboard: rc={wp_rc} err={wp_err}")

    obs["pure_wayland_post"] = _assert_pure_wayland(session)
    if session.health_status() != 200:
        raise CaseFailed("installed app engine became unhealthy during clipboard/no-xwayland")


def _run_tiling_and_multi_window(session: PureWaylandSession, obs: dict) -> None:
    obs["pure_wayland_pre"] = _assert_pure_wayland(session)
    pw0, _, _ = session.pw_nodes()
    initial_rect, initial_pid = pw0[0]["rect"], pw0[0]["pid"]
    obs["initial_rect"] = initial_rect
    obs["initial_pid"] = initial_pid

    session.swaymsg_cmd('[app_id="dev.paintedwolf.code"] focus')
    session.swaymsg_cmd("split h")
    peer = session.spawn_peer_window()
    try:
        split_rect = None
        for _ in range(20):
            nodes, _, _ = session.pw_nodes()
            if nodes and nodes[0]["rect"]["width"] < initial_rect["width"]:
                split_rect = nodes[0]["rect"]
                break
            time.sleep(0.2)
        obs["after_split_h_rect"] = split_rect
        if not split_rect or split_rect["width"] >= initial_rect["width"]:
            raise CaseFailed("installed app did not shrink on horizontal split with peer window")

        session.swaymsg_cmd("layout tabbed")
        time.sleep(0.3)
        tabbed_nodes, _, _ = session.pw_nodes()
        obs["after_tabbed_rect"] = tabbed_nodes[0]["rect"] if tabbed_nodes else None

        session.swaymsg_cmd("layout splith")
        time.sleep(0.3)
        session.swaymsg_cmd('[app_id="dev.paintedwolf.code"] resize set width 500 px')
        time.sleep(0.3)
        resized_nodes, _, _ = session.pw_nodes()
        resized_rect = resized_nodes[0]["rect"] if resized_nodes else None
        obs["after_resize_rect"] = resized_rect
        if not resized_rect or resized_rect["width"] != 500:
            raise CaseFailed(f"installed app did not honor resize to 500px: {resized_rect}")
    finally:
        peer.terminate()
        try:
            peer.wait(timeout=3)
        except Exception:
            peer.kill()

    time.sleep(0.4)
    restored_nodes, _, _ = session.pw_nodes()
    if not restored_nodes:
        raise CaseFailed("installed app disappeared after peer window closed")
    obs["after_restore_rect"] = restored_nodes[0]["rect"]
    obs["pid_after"] = restored_nodes[0]["pid"]
    obs["health_after"] = session.health_status()
    if restored_nodes[0]["pid"] != initial_pid:
        raise CaseFailed("installed app PID changed during tiling operations")
    if restored_nodes[0]["rect"]["width"] != initial_rect["width"]:
        raise CaseFailed("installed app width did not restore after peer window closed")
    if obs["health_after"] != 200:
        raise CaseFailed(f"installed app engine unhealthy after tiling: {obs['health_after']}")


def _run_mixed_scale_monitors(session: PureWaylandSession, obs: dict) -> None:
    obs["pure_wayland_pre"] = _assert_pure_wayland(session)
    session.swaymsg_cmd("create_output")
    time.sleep(0.3)
    session.swaymsg_cmd("output HEADLESS-2 mode 1280x800@60Hz scale 2 pos 1280 0")
    time.sleep(0.3)
    outputs = session.swaymsg_json("get_outputs")
    obs["outputs"] = [{"name": o["name"], "scale": o.get("scale"), "rect": o.get("rect")} for o in outputs]
    h1_scale = next((o.get("scale") for o in outputs if o["name"] == "HEADLESS-1"), None)
    h2_scale = next((o.get("scale") for o in outputs if o["name"] == "HEADLESS-2"), None)
    if h1_scale != 1.0 or h2_scale != 2.0:
        raise CaseFailed(f"mixed-scale outputs not configured cleanly: H1={h1_scale} H2={h2_scale}")

    session.swaymsg_cmd('[app_id="dev.paintedwolf.code"] move container to output HEADLESS-2')
    session.swaymsg_cmd("focus output HEADLESS-2")
    time.sleep(0.4)
    h2_nodes, _, _ = session.pw_nodes()
    if not h2_nodes:
        raise CaseFailed("installed app disappeared when moved to scale-2 output HEADLESS-2")
    obs["on_headless_2"] = {"output": h2_nodes[0]["output"], "rect": h2_nodes[0]["rect"]}
    obs["health_on_h2"] = session.health_status()
    if h2_nodes[0]["output"] != "HEADLESS-2" or h2_nodes[0]["rect"]["width"] != 640:
        raise CaseFailed(f"installed app did not rescale logically on HEADLESS-2 (scale 2): {obs['on_headless_2']}")
    if obs["health_on_h2"] != 200:
        raise CaseFailed(f"installed app engine unhealthy on HEADLESS-2: {obs['health_on_h2']}")

    session.swaymsg_cmd('[app_id="dev.paintedwolf.code"] move container to output HEADLESS-1')
    session.swaymsg_cmd("focus output HEADLESS-1")
    time.sleep(0.4)
    h1_nodes, _, _ = session.pw_nodes()
    if not h1_nodes:
        raise CaseFailed("installed app disappeared when moved back to scale-1 output HEADLESS-1")
    obs["back_on_headless_1"] = {"output": h1_nodes[0]["output"], "rect": h1_nodes[0]["rect"]}
    obs["health_back_h1"] = session.health_status()
    if h1_nodes[0]["output"] != "HEADLESS-1" or h1_nodes[0]["rect"]["width"] != 1280:
        raise CaseFailed(f"installed app did not restore logical width on HEADLESS-1: {obs['back_on_headless_1']}")
    if obs["health_back_h1"] != 200:
        raise CaseFailed(f"installed app engine unhealthy back on HEADLESS-1: {obs['health_back_h1']}")


def _run_client_and_server_decorations(session: PureWaylandSession, obs: dict) -> None:
    obs["pure_wayland_pre"] = _assert_pure_wayland(session)
    session.swaymsg_cmd('[app_id="dev.paintedwolf.code"] focus')
    ssd_nodes, _, _ = session.pw_nodes()
    ssd = {k: ssd_nodes[0][k] for k in ("border", "current_border_width", "deco_rect", "rect", "window_rect")}
    obs["default_ssd"] = ssd
    if ssd["border"] != "normal" or ssd["deco_rect"]["height"] <= 0:
        raise CaseFailed(f"installed app SSD state missing decoration rect: {ssd}")

    session.swaymsg_cmd('[app_id="dev.paintedwolf.code"] border none')
    time.sleep(0.3)
    csd_nodes, _, _ = session.pw_nodes()
    if not csd_nodes:
        raise CaseFailed("installed app disappeared after switching to border none")
    csd = {k: csd_nodes[0][k] for k in ("border", "current_border_width", "deco_rect", "rect", "window_rect")}
    obs["border_none_csd"] = csd
    if csd["border"] != "none" or csd["deco_rect"]["height"] != 0:
        raise CaseFailed(f"installed app CSD border none did not clear deco_rect: {csd}")
    if csd["rect"]["height"] <= ssd["rect"]["height"]:
        raise CaseFailed(f"installed app rect did not expand cleanly under border none: ssd={ssd['rect']} csd={csd['rect']}")

    session.swaymsg_cmd('[app_id="dev.paintedwolf.code"] border normal 2')
    time.sleep(0.3)
    ssd2_nodes, _, _ = session.pw_nodes()
    if not ssd2_nodes:
        raise CaseFailed("installed app disappeared after restoring border normal 2")
    ssd2 = {k: ssd2_nodes[0][k] for k in ("border", "current_border_width", "deco_rect", "rect", "window_rect")}
    obs["restored_ssd"] = ssd2
    obs["health_after"] = session.health_status()
    if ssd2["border"] != "normal" or ssd2["deco_rect"]["height"] <= 0:
        raise CaseFailed(f"installed app failed to restore SSD deco_rect: {ssd2}")
    if obs["health_after"] != 200:
        raise CaseFailed(f"installed app engine unhealthy after decoration toggle: {obs['health_after']}")


def _run_non_us_layout(session: PureWaylandSession, obs: dict) -> None:
    """Verify compositor-governed physical-key discrimination between US and German layouts.

    Per Decision 087:
    - Never credits wtype Unicode injection as a pass (wtype uploads its own keymap and
      only proves Unicode text entry, not compositor XKB physical-key translation).
    - Requires a compositor-governed physical keyboard sending identical evdev keycodes
      (KEY_Y=21, KEY_Z=44, KEY_SEMICOLON=39, AltGr+KEY_E=100+18) under both 'us' and 'de'
      layouts and asserting distinct, layout-accurate app text ('yz;' vs 'zyö€').
    """
    obs["pure_wayland_pre"] = _assert_pure_wayland(session)
    composer = session.focus_and_get_composer()

    # Phase 1: US layout baseline using physical evdev keycodes
    session.swaymsg_cmd('input type:keyboard xkb_layout "us"')
    time.sleep(0.2)
    session.clear_composer(composer)
    session.send_compositor_physical_keys(NON_US_PHYSICAL_KEYCODES, NON_US_ALTGR_KEYCODE)
    time.sleep(0.3)
    observed_us = session.read_composer_text(composer)
    obs["us_observed"] = observed_us

    # Phase 2: German ('de') layout using the EXACT SAME physical evdev keycodes
    session.swaymsg_cmd('input type:keyboard xkb_layout "de"')
    time.sleep(0.2)
    session.clear_composer(composer)
    session.send_compositor_physical_keys(NON_US_PHYSICAL_KEYCODES, NON_US_ALTGR_KEYCODE)
    time.sleep(0.3)
    observed_de = session.read_composer_text(composer)
    obs["de_observed"] = observed_de

    obs["layouts_discriminated"] = (observed_de != observed_us)
    obs["us_matched"] = observed_us.startswith(NON_US_EXPECTED_US_PREFIX)
    obs["de_matched"] = (NON_US_EXPECTED_DE in observed_de)

    if not obs["layouts_discriminated"]:
        raise CaseFailed(
            f"physical keys produced identical text under us and de layouts: us={observed_us!r} de={observed_de!r}"
        )
    if not obs["us_matched"] or not obs["de_matched"]:
        raise CaseFailed(
            f"physical-key layout translation mismatch: us={observed_us!r} (want prefix {NON_US_EXPECTED_US_PREFIX!r}), "
            f"de={observed_de!r} (want {NON_US_EXPECTED_DE!r})"
        )
    obs["health_after"] = session.health_status()
    if obs["health_after"] != 200:
        raise CaseFailed(f"installed app engine unhealthy after non-US layout switch: {obs['health_after']}")


_HANDLERS = {
    ("clipboard", "no-xwayland"): (_run_clipboard_no_xwayland, True),
    ("windowing", "tiling-and-multi-window"): (_run_tiling_and_multi_window, False),
    ("windowing", "mixed-scale-monitors"): (_run_mixed_scale_monitors, False),
    ("windowing", "client-and-server-decorations"): (_run_client_and_server_decorations, False),
    ("input", "non-us-layout"): (_run_non_us_layout, False),
}


_PURE_WAYLAND_SESSION_CLASS = PureWaylandSession


def _execute_pure_wayland_case_inprocess(
    binding: dict,
    capability: str,
    case: str,
    root: Path,
    *,
    scratch_dir: Path | None = None,
) -> dict:
    """Execute one pure-Wayland case in the current Python process."""
    entry = _HANDLERS.get((capability, case))
    if entry is None:
        return retain(binding, capability, case, root, "unverified", {"reason": "unknown-pure-wayland-case"})
    handler, need_vk = entry
    observations: dict = {}
    streams: dict[str, bytes] = {}
    status = "failed"
    session = PureWaylandSession(binding, need_vk_combo=need_vk, scratch_dir=scratch_dir)
    try:
        with session:
            handler(session, observations)
        status = "passed"
    except CaseUnavailable as error:
        observations["error_type"], observations["reason"] = type(error).__name__, str(error)
        observations["failure_observations"] = getattr(error, "observations", {})
        status = "unverified"
    except (CaseFailed, OSError, ValueError) as error:
        observations["error_type"], observations["reason"] = type(error).__name__, str(error)
        observations["failure_observations"] = getattr(error, "observations", {})
        status = "failed"
    finally:
        streams = session.streams()
    return retain(binding, capability, case, root, status, observations, streams)


def execute_pure_wayland_case(
    binding: dict,
    capability: str,
    case: str,
    root: Path,
    *,
    subprocess_timeout: float = 180.0,
) -> dict:
    """Execute one of the 5 pure-Wayland cases inside an isolated headless sway session.

    Spawns a fresh per-case Python subprocess in its own process group with a
    parent-owned scratch directory so libatspi's process-global cached accessibility
    bus pointer cannot contaminate sequential pure-Wayland cases and so timeout or
    interruption always reaps the entire child process group and removes the scratch dir.
    """
    entry = _HANDLERS.get((capability, case))
    if entry is None:
        return retain(binding, capability, case, root, "unverified", {"reason": "unknown-pure-wayland-case"})
    if PureWaylandSession is not _PURE_WAYLAND_SESSION_CLASS:
        return _execute_pure_wayland_case_inprocess(binding, capability, case, root)

    _, need_vk = entry
    tools = ["sway", "swaymsg", "dbus-daemon"]
    if need_vk:
        tools.extend(["gcc", "wayland-scanner", "xkbcomp"])
    try:
        _check_tools(tuple(tools))
    except CaseUnavailable as error:
        return retain(
            binding,
            capability,
            case,
            root,
            "unverified",
            {
                "error_type": type(error).__name__,
                "reason": str(error),
                "failure_observations": getattr(error, "observations", {}),
            },
        )

    scripts_root = str(Path(__file__).resolve().parents[2])
    child_env = dict(os.environ)
    existing_pp = child_env.get("PYTHONPATH", "")
    child_env["PYTHONPATH"] = f"{scripts_root}:{existing_pp}" if existing_pp else scripts_root
    payload = json.dumps({
        "binding": binding,
        "capability": capability,
        "case": case,
        "root": str(root),
    }).encode("utf-8")

    scratch_dir = Path(tempfile.mkdtemp(prefix="pw-wayland-case-"))
    proc: subprocess.Popen | None = None
    try:
        proc = subprocess.Popen(
            [
                sys.executable,
                "-m",
                "linux_release.installed_cases.desktop_wayland",
                "--run-case",
                "--scratch-dir",
                str(scratch_dir),
            ],
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            env=child_env,
            start_new_session=True,
        )
        stdout, stderr = proc.communicate(input=payload, timeout=subprocess_timeout)
        rc = proc.returncode
    except subprocess.TimeoutExpired:
        return retain(
            binding,
            capability,
            case,
            root,
            "failed",
            {
                "error_type": "TimeoutExpired",
                "reason": f"pure-wayland-subprocess-timeout: {subprocess_timeout}s",
            },
        )
    except (OSError, subprocess.SubprocessError) as error:
        return retain(
            binding,
            capability,
            case,
            root,
            "failed",
            {"error_type": type(error).__name__, "reason": f"pure-wayland-subprocess-error: {error}"},
        )
    finally:
        if proc is not None:
            pgid = getattr(proc, "pid", None)
            if isinstance(pgid, int) and pgid > 0:
                try:
                    os.killpg(pgid, signal.SIGTERM)
                except (ProcessLookupError, PermissionError, OSError):
                    pass
                try:
                    proc.wait(timeout=2.0)
                except subprocess.TimeoutExpired:
                    pass
                except Exception:
                    pass
                try:
                    os.killpg(pgid, signal.SIGKILL)
                except (ProcessLookupError, PermissionError, OSError):
                    pass
                try:
                    proc.wait(timeout=2.0)
                except Exception:
                    pass
            for stream in (getattr(proc, "stdin", None), getattr(proc, "stdout", None), getattr(proc, "stderr", None)):
                if stream is not None:
                    try:
                        stream.close()
                    except OSError:
                        pass
        doc_mount = scratch_dir / "run" / "doc"
        if doc_mount.exists():
            for umount in ("fusermount3", "fusermount"):
                if shutil.which(umount):
                    subprocess.run([umount, "-u", str(doc_mount)], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, check=False)
                    break
        shutil.rmtree(scratch_dir, ignore_errors=True)

    if rc != 0:
        return retain(
            binding,
            capability,
            case,
            root,
            "failed",
            {
                "error_type": "SubprocessFailed",
                "reason": f"pure-wayland-subprocess-rc={rc}",
                "stderr_tail": stderr.decode("utf-8", "replace")[-1000:],
            },
        )
    try:
        return json.loads(stdout.decode("utf-8"))
    except (UnicodeDecodeError, json.JSONDecodeError) as error:
        return retain(
            binding,
            capability,
            case,
            root,
            "failed",
            {
                "error_type": type(error).__name__,
                "reason": "pure-wayland-subprocess-invalid-json",
                "stderr_tail": stderr.decode("utf-8", "replace")[-1000:],
            },
        )


def _main(argv: list[str]) -> int:
    if not argv or argv[0] != "--run-case":
        return 2
    scratch_dir: Path | None = None
    if len(argv) == 3 and argv[1] == "--scratch-dir":
        scratch_dir = Path(argv[2])
    elif len(argv) != 1:
        return 2
    req = json.loads(sys.stdin.buffer.read().decode("utf-8"))
    result = _execute_pure_wayland_case_inprocess(
        req["binding"],
        req["capability"],
        req["case"],
        Path(req["root"]),
        scratch_dir=scratch_dir,
    )
    sys.stdout.write(json.dumps(result))
    sys.stdout.flush()
    return 0


if __name__ == "__main__":
    raise SystemExit(_main(sys.argv[1:]))
