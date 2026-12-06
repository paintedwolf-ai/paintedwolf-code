"""Bound normal desktop actions to the captured installed application's live windows."""
from __future__ import annotations

import os
from pathlib import Path
import shutil
import subprocess
import time

from scripts.harness import atspi_client
from .app import process_identity, session_environment
from .records import CaseFailed, CaseUnavailable


class _InventoryChanged(Exception):
    pass


def retry_inventory(app, error) -> bool:
    domain, code = getattr(error, 'domain', None), getattr(error, 'code', None)
    native = (isinstance(domain, str) and domain in {'atspi_error', 'g-dbus-error-quark', 'g-io-error-quark'}
              and type(code) is int and 0 <= code < 1 << 31)
    if not isinstance(error, (IndexError, _InventoryChanged)) and not native:
        return False
    expected = app.observations['launch_identity']
    try:
        actual = process_identity(expected['pid'])
    except (FileNotFoundError, ProcessLookupError):
        raise CaseFailed('captured installed desktop disappeared during native observation') from None
    if actual != expected:
        raise CaseFailed('captured installed desktop identity changed during native observation')
    app.observations['desktop_inventory_retry'] = {'exception_type': type(error).__name__,
        **({'domain': domain, 'code': code} if native else {})}
    return True


def owned_process(pid: int, app) -> bool:
    if type(pid) is not int or pid <= 1:
        return False
    root, seen = app.observations['launch_identity'], set()
    try:
        while pid > 1 and pid not in seen and len(seen) < 32:
            seen.add(pid)
            row = process_identity(pid)
            if pid == root['pid']:
                return row == root
            pid = row['parent_pid']
    except (FileNotFoundError, ProcessLookupError):
        pass
    return False


def accessibility_bus(session):
    return atspi_client.session_bus(session_environment(session))


def load_api():
    try:
        atspi_client.load_atspi(1000, 5000)
        import pyatspi
        return pyatspi
    except (ImportError, AttributeError):
        raise CaseUnavailable('normal-native-accessibility-client-unavailable') from None


class DesktopUI:
    def __init__(self, app, api=None):
        self.app, self.api = app, api
        self.environment = accessibility_bus(app.observations['session'])

    def __enter__(self):
        self.environment.__enter__()
        try:
            self.api = self.api or load_api()
            return self
        except BaseException:
            self.environment.__exit__(None, None, None)
            raise

    def __exit__(self, kind, value, traceback):
        return self.environment.__exit__(kind, value, traceback)

    def visible(self, node, *, require_showing: bool = True) -> bool:
        state = node.getState()
        visibility = (
            state.contains(self.api.STATE_SHOWING)
            if require_showing
            else (
                state.contains(self.api.STATE_SHOWING)
                or (hasattr(self.api, 'STATE_VISIBLE') and state.contains(self.api.STATE_VISIBLE))
            )
        )
        return (not state.contains(self.api.STATE_DEFUNCT) and visibility
                and state.contains(self.api.STATE_SENSITIVE) and state.contains(self.api.STATE_ENABLED))

    def windows(self, deadline=None):
        deadline = time.monotonic() + 15 if deadline is None else deadline
        desktop = self.api.Registry.getDesktop(0)
        if not 0 <= desktop.childCount <= 256:
            raise ValueError('native accessibility application inventory exceeds its bound')
        for index in range(desktop.childCount):
            if time.monotonic() >= deadline:
                raise CaseUnavailable('normal-native-window-observation-deadline')
            application = desktop[index]
            if application is None:
                raise _InventoryChanged()
            pid = application.get_process_id()
            if not owned_process(pid, self.app):
                continue
            identity = process_identity(pid)
            if not 0 <= application.childCount <= 64:
                raise ValueError('installed window inventory exceeds its bound')
            for offset in range(application.childCount):
                if time.monotonic() >= deadline:
                    raise CaseUnavailable('normal-native-window-observation-deadline')
                window = application[offset]
                if window is None:
                    raise _InventoryChanged()
                if window.getRole() in {self.api.ROLE_FRAME, self.api.ROLE_DIALOG} and self.visible(window):
                    yield identity, window
            if process_identity(pid) != identity or not owned_process(pid, self.app):
                raise ValueError('installed desktop owner changed during window observation')

    def descendants(self, window, deadline=None):
        deadline = time.monotonic() + 15 if deadline is None else deadline
        pending, visited = [(window, 0)], 0
        while pending:
            if time.monotonic() >= deadline:
                raise CaseUnavailable('normal-native-control-observation-deadline')
            node, depth = pending.pop()
            visited += 1
            if node is None:
                raise _InventoryChanged()
            count = node.childCount
            if type(count) is int and count == -1:
                raise _InventoryChanged()
            if type(count) is not int or visited > 4096 or depth > 64 or not 0 <= count <= 1024:
                error = CaseUnavailable('installed accessible window exceeds its fixed observer traversal bound')
                error.observations = {'desktop_inventory_bound': {'visited': visited, 'depth': depth,
                    'child_count': count if type(count) is int else None,
                    'limits': {'visited': 4096, 'depth': 64, 'child_count': 1024}}}
                raise error
            yield node
            for index in range(count):
                try:
                    pending.append((node[index], depth + 1))
                except (IndexError, Exception):
                    continue

    def _dialog_roots(self, window, dialog_name: str, deadline: float):
        for node in self.descendants(window, deadline):
            if (
                node.getRole() == self.api.ROLE_DIALOG
                and node.name == dialog_name
                and self.visible(node, require_showing=True)
            ):
                yield node

    def _find_owned(self, role: int, name: str, *, require_showing: bool = True, dialog_name: str | None = None):
        if not isinstance(name, str) or not 0 < len(name) <= 256:
            raise ValueError('desktop action requires an exact bounded control name')
        matches, observed_roles, deadline = [], set(), time.monotonic() + 15
        while self.app.process.poll() is None and time.monotonic() < deadline:
            matches = []
            try:
                for identity, window in self.windows(deadline):
                    roots = (
                        self._dialog_roots(window, dialog_name, deadline)
                        if dialog_name is not None
                        else (window,)
                    )
                    for root in roots:
                        for node in self.descendants(root, deadline):
                            node_role = node.getRole()
                            if self.visible(node, require_showing=require_showing) and node.name == name:
                                observed_roles.add(int(node_role))
                                if node_role == role:
                                    matches.append((identity, node))
            except CaseUnavailable as error:
                control_obs = {
                    'role': int(role), 'name': name, 'match_count': len(matches),
                    'inventory_complete': False, 'observed_roles': sorted(observed_roles)}
                if dialog_name is not None:
                    control_obs['dialog_name'] = dialog_name
                error.observations = {**getattr(error, 'observations', {}), 'desktop_control': control_obs}
                raise
            except (ValueError, TypeError):
                raise
            except Exception as error:
                if retry_inventory(self.app, error):
                    time.sleep(0.05)
                    continue
                refusal = CaseUnavailable('normal-native-control-inventory-unavailable')
                control_obs = {'role': int(role), 'name': name}
                if dialog_name is not None:
                    control_obs['dialog_name'] = dialog_name
                refusal.observations = {'desktop_control': control_obs, 'exception_type': type(error).__name__}
                raise refusal from None
            if len(matches) > 1:
                break
            if len(matches) == 1:
                identity, node = matches[0]
                if process_identity(identity['pid']) != identity or not owned_process(identity['pid'], self.app):
                    raise ValueError('installed control owner changed before its normal action')
                return identity, node
            time.sleep(0.05)
        code = self.app.process.poll()
        if code is not None:
            error = CaseFailed('selected installed desktop exited before its required control')
            error.observations = {'launcher_exit_code': code}
            raise error
        error = CaseUnavailable('normal-native-control-is-missing-or-ambiguous')
        control_obs = {'role': int(role), 'name': name, 'match_count': len(matches),
                       'observed_roles': sorted(observed_roles)}
        if dialog_name is not None:
            control_obs['dialog_name'] = dialog_name
        error.observations = {'desktop_control': control_obs}
        raise error

    def find(self, role: int, name: str, *, require_showing: bool = True, dialog_name: str | None = None):
        _, node = self._find_owned(role, name, require_showing=require_showing, dialog_name=dialog_name)
        return node

    def click(self, name: str, *, require_showing: bool = True, dialog_name: str | None = None):
        node = self.find(self.api.ROLE_PUSH_BUTTON, name, require_showing=require_showing, dialog_name=dialog_name)
        try:
            action = node.queryAction()
            if action.nActions != 1 or action.doAction(0) is not True:
                raise ValueError('normal native button refused its action')
        except Exception:
            raise CaseUnavailable('normal-native-button-action-unavailable') from None

    def _entry_has_focus(
        self,
        role: int,
        name: str,
        identity: dict,
        *,
        require_showing: bool,
        dialog_name: str | None,
        deadline: float,
        node=None,
    ) -> bool:
        state_focused = getattr(self.api, 'STATE_FOCUSED', None)
        if state_focused is None or self.app.process.poll() is not None:
            return False
        try:
            if process_identity(identity['pid']) != identity or not owned_process(identity['pid'], self.app):
                return False
            matches = []
            for win_identity, window in self.windows(deadline):
                if win_identity != identity:
                    continue
                roots = self._dialog_roots(window, dialog_name, deadline) if dialog_name is not None else [window]
                for root in roots:
                    for candidate in self.descendants(root, deadline):
                        if (
                            candidate.getRole() == role
                            and candidate.name == name
                            and self.visible(candidate, require_showing=require_showing)
                        ):
                            matches.append(candidate)
            target = matches[0] if len(matches) == 1 else None
            if target is None and node is not None:
                # WebKitGTK recomputes entry accessible names from label + value/placeholder
                # when BackSpace clears a pre-filled value (e.g. "Endpoint URL http://..." -> "Endpoint URL https://…").
                if node.getRole() == role and self.visible(node, require_showing=require_showing):
                    target = node
            if target is None or not target.getState().contains(state_focused):
                return False
            return process_identity(identity['pid']) == identity and owned_process(identity['pid'], self.app)
        except Exception:
            return False

    def _wait_for_entry_focus(
        self,
        role: int,
        name: str,
        identity: dict,
        *,
        require_showing: bool,
        dialog_name: str,
        timeout: float = 0.5,
    ) -> bool:
        deadline = time.monotonic() + timeout
        scan_deadline = deadline + 2.0
        while True:
            if self._entry_has_focus(
                role,
                name,
                identity,
                require_showing=require_showing,
                dialog_name=dialog_name,
                deadline=scan_deadline,
            ):
                return True
            if time.monotonic() >= deadline:
                return False
            time.sleep(0.05)

    @staticmethod
    def _descendant_pids(root_pids: list[int], proc_root: Path = Path('/proc')) -> list[int]:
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

    @staticmethod
    def _decode_stdout(res) -> str:
        raw_out = getattr(res, 'stdout', b'') or b''
        return raw_out.decode('utf-8', errors='replace') if isinstance(raw_out, bytes) else str(raw_out)

    def _x11_session_env(self) -> dict[str, str] | None:
        session = getattr(self.app, 'observations', {}).get('session', {})
        if isinstance(session, dict) and 'Type' in session:
            if str(session.get('Type', '')).strip().lower() != 'x11':
                return None
        if isinstance(session, dict) and 'id' in session and 'Type' in session:
            env = dict(session_environment(session))
            if (
                str(env.get('XDG_SESSION_TYPE', '')).strip().lower() == 'wayland'
                or env.get('WAYLAND_DISPLAY')
                or not env.get('DISPLAY')
            ):
                return None
            env['LC_ALL'] = 'C'
            return env
        if isinstance(session, dict) and session.get('WAYLAND_DISPLAY'):
            return None
        if (
            os.environ.get('XDG_SESSION_TYPE', '').strip().lower() == 'wayland'
            or os.environ.get('WAYLAND_DISPLAY')
        ):
            return None
        env = dict(os.environ)
        if not env.get('DISPLAY') and isinstance(session, dict):
            disp = session.get('Display') or session.get('display')
            if isinstance(disp, str) and disp.strip():
                env['DISPLAY'] = disp.strip()
        if not env.get('DISPLAY'):
            return None
        env['LC_ALL'] = 'C'
        return env

    @classmethod
    def _active_x11_window(cls, env: dict[str, str], xdotool_bin: str) -> str | None:
        for subcmd in ('getactivewindow', 'getwindowfocus'):
            try:
                res = subprocess.run(
                    [xdotool_bin, subcmd],
                    stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
                    env=env, timeout=5, check=False,
                )
            except (OSError, subprocess.SubprocessError):
                continue
            if res.returncode == 0:
                wid = cls._decode_stdout(res).strip()
                if wid and wid != '0':
                    return wid
        return None

    _APP_WM_CLASS_MARKERS = ('dev.paintedwolf.code', 'painted-wolf-code', 'paintedwolf-code', 'painted wolf code')
    _APP_X11_SEARCH_ARGS = (
        ('--class', 'dev.paintedwolf.code'),
        ('--name', 'Painted Wolf Code'),
        ('--class', 'painted-wolf-code'),
    )

    @classmethod
    def _x11_window_matches_app_class(cls, env: dict[str, str], wid: str, xdotool_bin: str | None = None) -> bool:
        if not wid or wid == '0':
            return False
        if xdotool_bin:
            for flag, pattern in cls._APP_X11_SEARCH_ARGS[:2]:
                try:
                    res = subprocess.run([xdotool_bin, 'search', '--onlyvisible', flag, pattern],
                                         stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
                                         env=env, timeout=5, check=False)
                    if res.returncode == 0 and wid in {l.strip() for l in cls._decode_stdout(res).splitlines()}:
                        return True
                except (OSError, subprocess.SubprocessError):
                    continue
            try:
                res = subprocess.run([xdotool_bin, 'getwindowname', wid],
                                     stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
                                     env=env, timeout=5, check=False)
                if res.returncode == 0 and any(m in cls._decode_stdout(res).lower() for m in cls._APP_WM_CLASS_MARKERS):
                    return True
            except (OSError, subprocess.SubprocessError):
                pass
        xprop_bin = shutil.which('xprop')
        if not xprop_bin:
            return False
        try:
            res = subprocess.run([xprop_bin, '-id', wid, 'WM_CLASS'],
                                 stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
                                 env=env, timeout=5, check=False)
            return res.returncode == 0 and any(m in cls._decode_stdout(res).lower() for m in cls._APP_WM_CLASS_MARKERS)
        except (OSError, subprocess.SubprocessError):
            return False

    @classmethod
    def _x11_window_is_owned_wid(
        cls,
        env: dict[str, str],
        xdotool_bin: str,
        wid: str,
        allowed_wids: set[str],
        owned_pids: set[int],
    ) -> bool:
        if not wid or wid == '0':
            return False
        if wid in allowed_wids:
            return True
        if owned_pids:
            try:
                res = subprocess.run(
                    [xdotool_bin, 'getwindowpid', wid],
                    stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
                    env=env, timeout=5, check=False,
                )
                if res.returncode == 0:
                    raw = cls._decode_stdout(res).strip()
                    if raw.isdigit() and int(raw) in owned_pids:
                        return True
            except (OSError, subprocess.SubprocessError):
                pass
        return cls._x11_window_matches_app_class(env, wid, xdotool_bin=xdotool_bin)

    @classmethod
    def _find_x11_window_ids(
        cls,
        env: dict[str, str],
        xdotool_bin: str,
        *,
        window_id: str | None = None,
        pids: list[int] | None = None,
    ) -> tuple[list[str], set[int]]:
        candidate_wids: list[str] = []
        owned_pids: set[int] = set(cls._descendant_pids(pids)) if pids else set()
        if isinstance(window_id, str) and window_id.strip() and window_id.strip() != '0':
            candidate_wids.append(window_id.strip())
            return candidate_wids, owned_pids
        for pid in sorted(owned_pids):
            try:
                res = subprocess.run(
                    [xdotool_bin, 'search', '--onlyvisible', '--pid', str(pid)],
                    stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
                    env=env, timeout=5, check=False,
                )
            except (OSError, subprocess.SubprocessError):
                continue
            if res.returncode == 0:
                for line in cls._decode_stdout(res).splitlines():
                    wid = line.strip()
                    if wid and wid != '0' and wid not in candidate_wids:
                        candidate_wids.append(wid)
        # pw-launch runs Painted Wolf Code inside a separate PID namespace, so GTK3 writes
        # the inner-namespace PID (e.g. 2/3) into _NET_WM_PID rather than the host PID.
        # Fall back to WM_CLASS / title search when host-PID search finds no window.
        if not candidate_wids:
            for flag, pattern in cls._APP_X11_SEARCH_ARGS:
                try:
                    res = subprocess.run(
                        [xdotool_bin, 'search', '--onlyvisible', flag, pattern],
                        stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
                        env=env, timeout=5, check=False,
                    )
                except (OSError, subprocess.SubprocessError):
                    continue
                if res.returncode == 0:
                    for line in cls._decode_stdout(res).splitlines():
                        wid = line.strip()
                        if wid and wid != '0' and wid not in candidate_wids:
                            candidate_wids.append(wid)
                if candidate_wids:
                    break
        return candidate_wids, owned_pids

    def _x11_window_is_owned_active(
        self,
        env: dict[str, str],
        xdotool_bin: str,
        expected_wid: str,
        identity: dict,
    ) -> bool:
        if not expected_wid or expected_wid == '0' or self.app.process.poll() is not None:
            return False
        try:
            if process_identity(identity['pid']) != identity or not owned_process(identity['pid'], self.app):
                return False
            active_wid = self._active_x11_window(env, xdotool_bin)
            if not active_wid:
                return False
            if active_wid != expected_wid:
                candidate_pids = [
                    pid for pid in (
                        identity.get('pid'),
                        getattr(getattr(self.app, 'process', None), 'pid', None),
                    )
                    if isinstance(pid, int) and pid > 0
                ]
                owned_pids = set(self._descendant_pids(candidate_pids)) if candidate_pids else set()
                if not self._x11_window_is_owned_wid(env, xdotool_bin, active_wid, {expected_wid}, owned_pids):
                    return False
            return process_identity(identity['pid']) == identity and owned_process(identity['pid'], self.app)
        except Exception:
            return False

    @classmethod
    def _x11_point_in_window(
        cls,
        env: dict[str, str],
        xdotool_bin: str,
        window_id: str,
        x: int,
        y: int,
    ) -> bool:
        try:
            res = subprocess.run(
                [xdotool_bin, 'getwindowgeometry', '--shell', window_id],
                stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
                env=env, timeout=5, check=False,
            )
        except (OSError, subprocess.SubprocessError):
            return False
        if res.returncode != 0:
            return False
        geom: dict[str, str] = {}
        for line in cls._decode_stdout(res).splitlines():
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

    @classmethod
    def _activate_x11_window(
        cls,
        env: dict[str, str],
        xdotool_bin: str,
        *,
        window_id: str | None = None,
        pids: list[int] | None = None,
    ) -> str | None:
        candidate_wids, owned_pids = cls._find_x11_window_ids(
            env, xdotool_bin, window_id=window_id, pids=pids,
        )
        if not candidate_wids:
            return None
        for target_wid in candidate_wids:
            activated = False
            try:
                act = subprocess.run(
                    [xdotool_bin, 'windowactivate', '--sync', target_wid],
                    stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.PIPE,
                    env=env, timeout=5, check=False,
                )
                if act.returncode == 0:
                    activated = True
                else:
                    foc = subprocess.run(
                        [xdotool_bin, 'windowfocus', '--sync', target_wid],
                        stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.PIPE,
                        env=env, timeout=5, check=False,
                    )
                    activated = foc.returncode == 0
            except (OSError, subprocess.SubprocessError):
                continue
            if not activated:
                continue
            active_wid = cls._active_x11_window(env, xdotool_bin)
            if active_wid == target_wid:
                return target_wid
        return None

    def _fill_via_keyboard_fallback(
        self,
        node,
        value: str,
        *,
        role: int,
        name: str,
        identity: dict,
        require_showing: bool,
        dialog_name: str,
    ) -> str | None:
        if getattr(self.api, 'STATE_FOCUSED', None) is None:
            return 'focus-state-unavailable'
        xdotool_bin = shutil.which('xdotool')
        if not xdotool_bin:
            return 'xdotool-unavailable'
        env = self._x11_session_env()
        if env is None:
            return 'x11-session-required'
        # Activate and verify the owned X11 window BEFORE grabFocus(), geometry click, or typing.
        candidate_pids = [
            pid for pid in (
                identity.get('pid'),
                getattr(getattr(self.app, 'process', None), 'pid', None),
            )
            if isinstance(pid, int) and pid > 0
        ]
        owned_wid = self._activate_x11_window(
            env, xdotool_bin,
            window_id=identity.get('window_id'),
            pids=candidate_pids,
        )
        if not owned_wid or not self._x11_window_is_owned_active(env, xdotool_bin, owned_wid, identity):
            return 'x11-window-activation-failed'
        try:
            comp = node.queryComponent()
        except Exception:
            comp = None
        if comp is not None:
            try:
                comp.grabFocus()
            except Exception:
                pass
        focused = self._wait_for_entry_focus(
            role, name, identity, require_showing=require_showing, dialog_name=dialog_name,
        )
        if not focused and comp is not None:
            try:
                coord_type = getattr(self.api, 'DESKTOP_COORDS', 0)
                ext = comp.getExtents(coord_type)
                if ext.width > 0 and ext.height > 0:
                    cx, cy = int(ext.x + ext.width // 2), int(ext.y + ext.height // 2)
                    if (
                        self._x11_window_is_owned_active(env, xdotool_bin, owned_wid, identity)
                        and self._x11_point_in_window(env, xdotool_bin, owned_wid, cx, cy)
                    ):
                        # Never pass --sync to mousemove: X11/Xvfb hangs if pointer is already at (cx, cy).
                        click_res = subprocess.run(
                            [xdotool_bin, 'mousemove', str(cx), str(cy), 'click', '1'],
                            stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.PIPE,
                            env=env, timeout=5, check=False,
                        )
                        if click_res.returncode == 0:
                            focused = self._wait_for_entry_focus(
                                role, name, identity, require_showing=require_showing, dialog_name=dialog_name,
                            )
            except Exception:
                pass
        if not focused:
            return 'focus-not-confirmed'
        commands = [
            ('key', [xdotool_bin, 'key', '--clearmodifiers', 'ctrl+a']),
            ('key', [xdotool_bin, 'key', '--clearmodifiers', 'BackSpace']),
        ]
        if value:
            commands.append(('type', [xdotool_bin, 'type', '--clearmodifiers', '--delay', '5', '--', value]))
        for op, cmd in commands:
            if not self._x11_window_is_owned_active(env, xdotool_bin, owned_wid, identity):
                return f'x11-window-lost-before-{op}'
            if not self._entry_has_focus(
                role,
                name,
                identity,
                require_showing=require_showing,
                dialog_name=dialog_name,
                deadline=time.monotonic() + 2.0,
                node=node,
            ):
                return f'focus-lost-before-{op}'
            try:
                res = subprocess.run(
                    cmd, stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.PIPE,
                    env=env, timeout=10, check=False,
                )
            except subprocess.TimeoutExpired:
                return f'xdotool-{op}-timeout'
            except Exception:
                return f'xdotool-{op}-error'
            if res.returncode != 0:
                return f'xdotool-{op}-rc-{res.returncode}'
        return None

    def fill(
        self,
        role: int,
        name: str,
        value: str,
        *,
        require_showing: bool = True,
        dialog_name: str | None = None,
        allow_keyboard_fallback: bool = False,
        prefer_keyboard: bool = False,
    ):
        if type(allow_keyboard_fallback) is not bool:
            raise ValueError('desktop fill keyboard fallback flag must be explicit')
        if type(prefer_keyboard) is not bool:
            raise ValueError('desktop fill prefer_keyboard flag must be explicit')
        allowed_kb_roles = {self.api.ROLE_ENTRY, getattr(self.api, 'ROLE_PASSWORD_TEXT', self.api.ROLE_ENTRY)}
        if (allow_keyboard_fallback or prefer_keyboard) and role not in allowed_kb_roles:
            raise ValueError('keyboard fallback requires an explicit editable entry fixture')
        if allow_keyboard_fallback and not prefer_keyboard and dialog_name is None:
            raise ValueError('keyboard fallback requires an explicit dialog-scoped entry fixture')
        identity, node = self._find_owned(role, name, require_showing=require_showing, dialog_name=dialog_name)
        if not isinstance(value, str) or len(value.encode()) > 65536:
            raise ValueError('normal native editable input exceeds its fixture bound')
        if prefer_keyboard:
            node_state = node.getState()
            read_only = hasattr(self.api, 'STATE_READ_ONLY') and node_state.contains(self.api.STATE_READ_ONLY)
            non_editable = hasattr(self.api, 'STATE_EDITABLE') and not node_state.contains(self.api.STATE_EDITABLE)
            if read_only or non_editable:
                refusal = CaseUnavailable('normal-native-editable-action-unavailable')
                refusal.observations = {
                    'desktop_mutation': {
                        'phase': 'editable-state-refused',
                        'exception_type': 'ValueError',
                        'role': int(role),
                        'name': name,
                        'dialog_name': dialog_name,
                    }
                }
                raise refusal from None
            kb_error = self._fill_via_keyboard_fallback(
                node,
                value,
                role=role,
                name=name,
                identity=identity,
                require_showing=require_showing,
                dialog_name=dialog_name,
            )
            if kb_error is None:
                # Best-effort AT-SPI text readback (never fails if WebKitGTK omits Text).
                try:
                    text_iface = node.queryText()
                    raw_len = getattr(text_iface, 'characterCount', None)
                    if type(raw_len) is int and raw_len > 0:
                        text_iface.getText(0, min(raw_len, 65536))
                except Exception:
                    pass
                return
            refusal = CaseUnavailable('normal-native-editable-action-unavailable')
            refusal.observations = {
                'desktop_mutation': {
                    'phase': 'keyboard-input',
                    'exception_type': 'KeyboardFallbackError',
                    'fallback_error': kb_error,
                    'role': int(role),
                    'name': name,
                    'dialog_name': dialog_name,
                }
            }
            raise refusal from None
        phase = 'editable-interface'
        primary_error: Exception | None = None
        unsupported_interface = False
        try:
            editable = node.queryEditableText()
        except NotImplementedError as error:
            primary_error = error
            unsupported_interface = True
        except Exception as error:
            primary_error = error
        else:
            phase = 'set-fixed-content'
            try:
                if editable.setTextContents(value) is True:
                    return
                phase = 'set-fixed-content-refused'
                primary_error = ValueError('normal native editable input refused its content')
            except NotImplementedError as set_err:
                primary_error = set_err
                # Fallback 1: AT-SPI deleteText + insertText when setTextContents is unsupported.
                # Require a trustworthy text length (int >= 0) so fill always replaces rather than
                # inserting into unreadable existing content.
                phase = 'read-text-length'
                try:
                    text_iface = node.queryText()
                    raw_len = getattr(text_iface, 'characterCount', None)
                    if type(raw_len) is not int or raw_len < 0:
                        primary_error = ValueError('normal native editable text length is unreadable')
                    else:
                        phase = 'insert-fixed-content'
                        if raw_len > 0 and editable.deleteText(0, raw_len) is not True:
                            phase = 'delete-fixed-content-refused'
                            primary_error = ValueError('normal native editable input refused clearing its content')
                        elif editable.insertText(0, value, len(value)) is True:
                            return
                        else:
                            phase = 'insert-fixed-content-refused'
                            primary_error = ValueError('normal native editable input refused inserting its content')
                except NotImplementedError as ins_err:
                    primary_error = ins_err
                    unsupported_interface = True
                except Exception as ins_err:
                    primary_error = ins_err
            except Exception as set_err:
                primary_error = set_err
        fallback_error: str | None = None
        if unsupported_interface and allow_keyboard_fallback and dialog_name is not None:
            fallback_error = self._fill_via_keyboard_fallback(
                node,
                value,
                role=role,
                name=name,
                identity=identity,
                require_showing=require_showing,
                dialog_name=dialog_name,
            )
            if fallback_error is None:
                return
        refusal = CaseUnavailable('normal-native-editable-action-unavailable')
        mutation_obs = {
            'phase': phase,
            'exception_type': type(primary_error).__name__ if primary_error is not None else 'Unknown',
            'role': int(role),
            'name': name,
        }
        if dialog_name is not None:
            mutation_obs['dialog_name'] = dialog_name
        if fallback_error is not None:
            mutation_obs['fallback_error'] = fallback_error
        refusal.observations = {'desktop_mutation': mutation_obs}
        raise refusal from None

    def interactive(self, deadline=None) -> dict | None:
        controls = {self.api.ROLE_PUSH_BUTTON, self.api.ROLE_ENTRY, self.api.ROLE_PASSWORD_TEXT}
        decoration = {'Close', 'Minimize', 'Maximize', 'Restore'}
        deadline = time.monotonic() + 15 if deadline is None else deadline
        for identity, window in self.windows(deadline):
            if window.getRole() != self.api.ROLE_FRAME:
                continue
            for node in self.descendants(window, deadline):
                role = node.getRole()
                if role in controls and self.visible(node) and node.name and node.name not in decoration:
                    if role == self.api.ROLE_PUSH_BUTTON and node.queryAction().nActions != 1:
                        continue
                    if process_identity(identity['pid']) != identity:
                        raise ValueError('interactive desktop owner changed during observation')
                    return {'ui_identity': identity, 'frame_role': int(window.getRole()),
                            'control_role': int(role), 'visible': True, 'sensitive': True,
                            'defunct': False, 'normal_actionable_control': True}
        return None


def interactive_window(app, timeout=30) -> dict:
    if type(timeout) not in {int, float} or not 0 < timeout <= 60:
        raise ValueError('interactive desktop observation requires a bounded timeout')
    deadline = time.monotonic() + timeout
    try:
        with DesktopUI(app) as ui:
            while app.process.poll() is None and time.monotonic() < deadline:
                try:
                    witness = ui.interactive(deadline)
                except (ValueError, CaseUnavailable):
                    raise
                except Exception as error:
                    if retry_inventory(app, error):
                        time.sleep(0.05)
                        continue
                    raise
                if witness is not None:
                    return witness
                time.sleep(0.05)
    except (ValueError, CaseUnavailable):
        raise
    except Exception:
        raise CaseUnavailable('normal-interactive-desktop-observation-unavailable') from None
    code = app.process.poll()
    if code is not None:
        failure = CaseFailed('selected installed desktop exited before interactive readiness')
        failure.observations = {'launcher_exit_code': code, 'interactive_window_ready': False}
        raise failure
    raise CaseUnavailable('installed-desktop-did-not-become-interactive')
