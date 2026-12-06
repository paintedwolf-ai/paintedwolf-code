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
from .desktop_wayland_session import (
    PureWaylandSession,
    _COMPOSER_NAMES,
    _ONBOARDING_PRIORITY_LABELS,
    _OWNED_AT_SPI_APP_NAMES,
    _check_tools,
    _extract_pw_nodes,
    _walk_sway_tree,
)
from .desktop_wayland_templates import (
    _PEER_WINDOW_PY,
    _SWAY_CONFIG,
    _US_XKB_INPUT,
    _VK_COMBO_C,
    _VK_PROTOCOL_XML,
)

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
