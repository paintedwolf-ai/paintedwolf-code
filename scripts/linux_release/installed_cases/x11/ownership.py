"""Authoritative XRes host-PID ownership verification and X11 window helpers."""
from __future__ import annotations

from pathlib import Path
import subprocess
import sys

APP_X11_SEARCH_ARGS = (
    ('--class', 'dev.paintedwolf.code'),
    ('--name', 'Painted Wolf Code'),
    ('--class', 'painted-wolf-code'),
)

XRES_LOCAL_PID_HELPER = (
    'import ctypes, ctypes.util, os, sys\n'
    'wid = int(sys.argv[1], 0)\n'
    'def _load(soname, name):\n'
    '    try:\n'
    '        return ctypes.CDLL(soname)\n'
    '    except OSError:\n'
    '        found = ctypes.util.find_library(name)\n'
    '        return ctypes.CDLL(found) if found else None\n'
    'x11 = _load("libX11.so.6", "X11")\n'
    'xres = _load("libXRes.so.1", "XRes")\n'
    'if not x11 or not xres:\n'
    '    raise SystemExit(1)\n'
    'class Spec(ctypes.Structure):\n'
    '    _fields_ = [("client", ctypes.c_ulong), ("mask", ctypes.c_uint)]\n'
    'class Val(ctypes.Structure):\n'
    '    _fields_ = [("spec", Spec), ("length", ctypes.c_long), ("value", ctypes.c_void_p)]\n'
    'x11.XOpenDisplay.argtypes = [ctypes.c_char_p]\n'
    'x11.XOpenDisplay.restype = ctypes.c_void_p\n'
    'x11.XCloseDisplay.argtypes = [ctypes.c_void_p]\n'
    'xres.XResQueryExtension.argtypes = [ctypes.c_void_p, ctypes.POINTER(ctypes.c_int), ctypes.POINTER(ctypes.c_int)]\n'
    'xres.XResQueryExtension.restype = ctypes.c_int\n'
    'xres.XResQueryClientIds.argtypes = [ctypes.c_void_p, ctypes.c_long, ctypes.POINTER(Spec), ctypes.POINTER(ctypes.c_long), ctypes.POINTER(ctypes.POINTER(Val))]\n'
    'xres.XResQueryClientIds.restype = ctypes.c_int\n'
    'xres.XResGetClientPid.argtypes = [ctypes.POINTER(Val)]\n'
    'xres.XResGetClientPid.restype = ctypes.c_int32\n'
    'xres.XResClientIdsDestroy.argtypes = [ctypes.c_long, ctypes.POINTER(Val)]\n'
    'disp = os.environ.get("DISPLAY", "").encode("utf-8")\n'
    'dpy = x11.XOpenDisplay(disp)\n'
    'if not dpy:\n'
    '    raise SystemExit(1)\n'
    'try:\n'
    '    ev, err = ctypes.c_int(), ctypes.c_int()\n'
    '    if not xres.XResQueryExtension(dpy, ctypes.byref(ev), ctypes.byref(err)):\n'
    '        raise SystemExit(1)\n'
    '    spec = Spec(wid, 2)\n'
    '    num = ctypes.c_long(0)\n'
    '    vals = ctypes.POINTER(Val)()\n'
    '    if xres.XResQueryClientIds(dpy, 1, ctypes.byref(spec), ctypes.byref(num), ctypes.byref(vals)) != 0:\n'
    '        raise SystemExit(1)\n'
    '    try:\n'
    '        for i in range(num.value):\n'
    '            pid = int(xres.XResGetClientPid(ctypes.byref(vals[i])))\n'
    '            if pid > 0:\n'
    '                print(pid)\n'
    '                raise SystemExit(0)\n'
    '    finally:\n'
    '        xres.XResClientIdsDestroy(num.value, vals)\n'
    'finally:\n'
    '    x11.XCloseDisplay(dpy)\n'
    'raise SystemExit(1)\n'
)


def descendant_pids(root_pids: list[int], proc_root: Path = Path('/proc')) -> list[int]:
    """Return host PIDs in breadth-first order starting from root_pids."""
    children: dict[int, list[int]] = {}
    try:
        entries = list(proc_root.iterdir())
    except OSError:
        entries = []
    for entry in entries:
        if not entry.name.isdigit():
            continue
        try:
            stat = (entry / 'stat').read_text(encoding='utf-8', errors='replace')
            rparen = stat.rfind(')')
            if rparen < 0:
                continue
            fields = stat[rparen + 2:].split()
            if len(fields) < 2:
                continue
            children.setdefault(int(fields[1]), []).append(int(entry.name))
        except (OSError, ValueError):
            continue
    ordered: list[int] = []
    seen: set[int] = set()
    queue = [pid for pid in root_pids if isinstance(pid, int) and pid > 0]
    while queue:
        pid = queue.pop(0)
        if pid in seen:
            continue
        seen.add(pid)
        ordered.append(pid)
        for child in sorted(children.get(pid, ())):
            if child not in seen:
                queue.append(child)
    return ordered


def decode_stdout(res) -> str:
    raw_out = getattr(res, 'stdout', b'') or b''
    return raw_out.decode('utf-8', errors='replace') if isinstance(raw_out, bytes) else str(raw_out)


def active_x11_window(env: dict[str, str], xdotool_bin: str, *, run=subprocess.run) -> str | None:
    for subcmd in ('getactivewindow', 'getwindowfocus'):
        try:
            res = run(
                [xdotool_bin, subcmd],
                stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
                env=env, timeout=5, check=False,
            )
        except (OSError, subprocess.SubprocessError):
            continue
        if res.returncode == 0:
            wid = decode_stdout(res).strip()
            if wid and wid != '0':
                return wid
    return None


def x11_window_local_client_pid(env: dict[str, str], wid: str, *, run=subprocess.run) -> int | None:
    """Query the X server's XRes SO_PEERCRED host PID for an X11 window ID."""
    if not wid or wid == '0' or not env.get('DISPLAY'):
        return None
    try:
        int(wid, 0)
    except ValueError:
        return None
    try:
        res = run(
            [sys.executable, '-c', XRES_LOCAL_PID_HELPER, wid],
            stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
            env=env, timeout=5, check=False,
        )
    except (OSError, subprocess.SubprocessError):
        return None
    if res.returncode != 0:
        return None
    raw = decode_stdout(res).strip()
    if raw.isdigit() and int(raw) > 0:
        return int(raw)
    return None


def x11_window_ownership_status(
    env: dict[str, str],
    wid: str,
    pinned_wids: set[str],
    owned_pids: set[int],
    *,
    local_pid_fn=x11_window_local_client_pid,
) -> str:
    """Authoritatively verify X11 window ownership via XRes host PID (or pinned WID if no PIDs)."""
    if not wid or wid == '0':
        return 'unowned'
    if owned_pids:
        # When owned process evidence is available, XRes SO_PEERCRED host PID is ALWAYS
        # authoritative even for explicit window_ids; never trust _NET_WM_PID or WM_CLASS.
        local_pid = local_pid_fn(env, wid)
        if local_pid is None:
            return 'xres-unavailable'
        return 'owned' if local_pid in owned_pids else 'foreign'
    if wid in pinned_wids:
        return 'owned'
    return 'unowned'


def find_x11_class_window_ids(
    env: dict[str, str],
    xdotool_bin: str,
    *,
    exclude: set[str] | None = None,
    run=subprocess.run,
) -> list[str]:
    """Bounded class/title candidate discovery (discovery-only, never proves ownership)."""
    candidate_wids: list[str] = []
    excluded = exclude or set()
    for flag, pattern in APP_X11_SEARCH_ARGS:
        try:
            res = run(
                [xdotool_bin, 'search', '--onlyvisible', flag, pattern],
                stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
                env=env, timeout=5, check=False,
            )
        except (OSError, subprocess.SubprocessError):
            continue
        if res.returncode == 0:
            for line in decode_stdout(res).splitlines():
                wid = line.strip()
                if wid and wid != '0' and wid not in excluded and wid not in candidate_wids:
                    candidate_wids.append(wid)
        if candidate_wids:
            break
    return candidate_wids


def find_x11_window_ids(
    env: dict[str, str],
    xdotool_bin: str,
    *,
    window_id: str | None = None,
    pids: list[int] | None = None,
    descendants_fn=descendant_pids,
    run=subprocess.run,
) -> tuple[list[str], set[str], set[int]]:
    """Discover candidate X11 window IDs and return (candidates, pinned_wids, owned_pids)."""
    candidate_wids: list[str] = []
    pinned_wids: set[str] = set()
    owned_pids: set[int] = set(descendants_fn(pids)) if pids else set()
    if isinstance(window_id, str) and window_id.strip() and window_id.strip() != '0':
        wid = window_id.strip()
        candidate_wids.append(wid)
        pinned_wids.add(wid)
        return candidate_wids, pinned_wids, owned_pids
    # Both --pid (_NET_WM_PID) and --class/--name searches are discovery-only and NEVER
    # add to pinned_wids; every discovered candidate must pass authoritative XRes proof.
    for pid in sorted(owned_pids):
        try:
            res = run(
                [xdotool_bin, 'search', '--onlyvisible', '--pid', str(pid)],
                stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
                env=env, timeout=5, check=False,
            )
        except (OSError, subprocess.SubprocessError):
            continue
        if res.returncode == 0:
            for line in decode_stdout(res).splitlines():
                wid = line.strip()
                if wid and wid != '0' and wid not in candidate_wids:
                    candidate_wids.append(wid)
    if not candidate_wids:
        candidate_wids = find_x11_class_window_ids(env, xdotool_bin, run=run)
    return candidate_wids, pinned_wids, owned_pids


def x11_point_in_window(
    env: dict[str, str],
    xdotool_bin: str,
    window_id: str,
    x: int,
    y: int,
    *,
    run=subprocess.run,
) -> bool:
    try:
        res = run(
            [xdotool_bin, 'getwindowgeometry', '--shell', window_id],
            stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
            env=env, timeout=5, check=False,
        )
    except (OSError, subprocess.SubprocessError):
        return False
    if res.returncode != 0:
        return False
    geom: dict[str, str] = {}
    for line in decode_stdout(res).splitlines():
        key, sep, val = line.partition('=')
        if sep:
            geom[key.strip()] = val.strip()
    if 'WINDOW' in geom and geom['WINDOW'] != window_id:
        return False
    try:
        wx = int(geom['X'])
        wy = int(geom['Y'])
        ww = int(geom['WIDTH'])
        wh = int(geom['HEIGHT'])
    except (KeyError, ValueError):
        return False
    return ww > 0 and wh > 0 and wx <= x < wx + ww and wy <= y < wy + wh


def dismiss_gnome_shell_overview(env: dict[str, str], *, run=subprocess.run) -> dict:
    """Best-effort read + dismiss of GNOME Shell Activities Overview via session D-Bus."""
    info: dict[str, object] = {'overview_before': None, 'overview_set_rc': None}
    try:
        get_res = run(
            ['gdbus', 'call', '--session', '--dest', 'org.gnome.Shell',
             '--object-path', '/org/gnome/Shell',
             '--method', 'org.freedesktop.DBus.Properties.Get',
             'org.gnome.Shell', 'OverviewActive'],
            stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
            env=env, timeout=5, check=False,
        )
        info['overview_before'] = decode_stdout(get_res).strip()[:80] if get_res.returncode == 0 else f'rc={get_res.returncode}'
    except (OSError, subprocess.SubprocessError):
        info['overview_before'] = 'unavailable'
    try:
        set_res = run(
            ['gdbus', 'call', '--session', '--dest', 'org.gnome.Shell',
             '--object-path', '/org/gnome/Shell',
             '--method', 'org.freedesktop.DBus.Properties.Set',
             'org.gnome.Shell', 'OverviewActive', '<false>'],
            stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.PIPE,
            env=env, timeout=5, check=False,
        )
        info['overview_set_rc'] = set_res.returncode
    except (OSError, subprocess.SubprocessError):
        info['overview_set_rc'] = -1
    return info


def x11_focus_loss_diag(env: dict[str, str], xdotool_bin: str, owned_wid: str, *, run=subprocess.run) -> dict:
    """Capture nonsecret active window, XRes PID, and GNOME OverviewActive state on focus loss."""
    active_wid = active_x11_window(env, xdotool_bin, run=run)
    active_xres_pid = x11_window_local_client_pid(env, active_wid, run=run) if active_wid else None
    overview = None
    try:
        res = run(
            ['gdbus', 'call', '--session', '--dest', 'org.gnome.Shell',
             '--object-path', '/org/gnome/Shell',
             '--method', 'org.freedesktop.DBus.Properties.Get',
             'org.gnome.Shell', 'OverviewActive'],
            stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
            env=env, timeout=5, check=False,
        )
        overview = decode_stdout(res).strip()[:80] if res.returncode == 0 else f'rc={res.returncode}'
    except (OSError, subprocess.SubprocessError):
        overview = 'unavailable'
    return {
        'owned_wid': owned_wid,
        'active_wid': active_wid,
        'active_wid_xres_pid': active_xres_pid,
        'overview_active': overview,
    }


def activate_x11_window_with_reason(
    env: dict[str, str],
    xdotool_bin: str,
    *,
    window_id: str | None = None,
    pids: list[int] | None = None,
    find_fn=find_x11_window_ids,
    class_find_fn=find_x11_class_window_ids,
    ownership_fn=x11_window_ownership_status,
    active_fn=active_x11_window,
    run=subprocess.run,
    diag: dict | None = None,
) -> tuple[str | None, str | None]:
    candidate_wids, pinned_wids, owned_pids = find_fn(
        env, xdotool_bin, window_id=window_id, pids=pids,
    )
    overview_info = dismiss_gnome_shell_overview(env, run=run)
    if diag is not None:
        diag.update({
            'candidate_wids': list(candidate_wids[:8]),
            'active_wid': None,
            'windowactivate_rc': None,
            'display_set': bool(env.get('DISPLAY')),
            'gnome_overview': overview_info,
        })
    if not candidate_wids:
        if diag is not None:
            diag['active_wid'] = active_fn(env, xdotool_bin)
        return None, 'x11-window-activation-failed'
    saw_xres_unavailable = False
    saw_owned_candidate = False
    tried_wids: set[str] = set()

    def _try_candidates(wids: list[str]) -> str | None:
        nonlocal saw_xres_unavailable, saw_owned_candidate
        for target_wid in wids:
            tried_wids.add(target_wid)
            status = ownership_fn(env, target_wid, pinned_wids, owned_pids)
            if status != 'owned':
                if status == 'xres-unavailable':
                    saw_xres_unavailable = True
                continue
            saw_owned_candidate = True
            try:
                act = run(
                    [xdotool_bin, 'windowactivate', '--sync', target_wid],
                    stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.PIPE,
                    env=env, timeout=5, check=False,
                )
                if diag is not None:
                    diag['windowactivate_rc'] = act.returncode
                if act.returncode == 0:
                    active_wid = active_fn(env, xdotool_bin)
                    if diag is not None:
                        diag['active_wid'] = active_wid
                    if active_wid == target_wid:
                        return target_wid
                # Fall back to windowfocus --sync both when windowactivate fails AND when
                # windowactivate exits 0 without actually moving focus (e.g. _NET_ACTIVE_WINDOW unset).
                foc = run(
                    [xdotool_bin, 'windowfocus', '--sync', target_wid],
                    stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.PIPE,
                    env=env, timeout=5, check=False,
                )
                if diag is not None:
                    diag['windowfocus_rc'] = foc.returncode
                if foc.returncode != 0:
                    continue
                active_wid = active_fn(env, xdotool_bin)
                if diag is not None:
                    diag['active_wid'] = active_wid
                if active_wid == target_wid:
                    return target_wid
            except (OSError, subprocess.SubprocessError):
                continue
        return None

    activated_wid = _try_candidates(candidate_wids)
    if activated_wid is not None:
        return activated_wid, None
    # If all PID-discovered candidates failed authoritative XRes verification (e.g. a foreign
    # window spoofed _NET_WM_PID), still try bounded class/title candidates under XRes.
    if not pinned_wids and not saw_owned_candidate:
        fallback_wids = class_find_fn(env, xdotool_bin, exclude=tried_wids)
        if fallback_wids:
            if diag is not None:
                diag['candidate_wids'] = list((candidate_wids + fallback_wids)[:8])
            activated_wid = _try_candidates(fallback_wids)
            if activated_wid is not None:
                return activated_wid, None
    if diag is not None and diag.get('active_wid') is None:
        diag['active_wid'] = active_fn(env, xdotool_bin)
    if saw_xres_unavailable and not saw_owned_candidate:
        return None, 'x11-xres-unavailable'
    return None, 'x11-window-activation-failed'
