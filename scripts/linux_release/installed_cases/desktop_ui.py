"""Bound normal desktop actions to the captured installed application's live windows."""
from __future__ import annotations

import os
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
            pending.extend((node[index], depth + 1) for index in range(count))

    def _dialog_roots(self, window, dialog_name: str, deadline: float):
        for node in self.descendants(window, deadline):
            if (
                node.getRole() == self.api.ROLE_DIALOG
                and node.name == dialog_name
                and self.visible(node, require_showing=True)
            ):
                yield node

    def find(self, role: int, name: str, *, require_showing: bool = True, dialog_name: str | None = None):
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
                return node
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

    def click(self, name: str, *, require_showing: bool = True, dialog_name: str | None = None):
        node = self.find(self.api.ROLE_PUSH_BUTTON, name, require_showing=require_showing, dialog_name=dialog_name)
        try:
            action = node.queryAction()
            if action.nActions != 1 or action.doAction(0) is not True:
                raise ValueError('normal native button refused its action')
        except Exception:
            raise CaseUnavailable('normal-native-button-action-unavailable') from None

    def _fill_via_keyboard_fallback(self, node, value: str) -> str | None:
        xdotool_bin = shutil.which('xdotool')
        if not xdotool_bin:
            return 'xdotool-unavailable'
        focused = False
        try:
            comp = node.queryComponent()
            focused = bool(comp.grabFocus())
        except Exception:
            comp = None
        env = dict(os.environ)
        session = getattr(self.app, 'observations', {}).get('session', {})
        if isinstance(session, dict) and 'id' in session and 'Type' in session:
            env.update(session_environment(session))
        env['LC_ALL'] = 'C'
        if not focused and comp is not None:
            try:
                coord_type = getattr(self.api, 'DESKTOP_COORDS', 0)
                ext = comp.getExtents(coord_type)
                if ext.width > 0 and ext.height > 0:
                    cx, cy = int(ext.x + ext.width // 2), int(ext.y + ext.height // 2)
                    click_res = subprocess.run(
                        [xdotool_bin, 'mousemove', '--sync', str(cx), str(cy), 'click', '1'],
                        stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.PIPE,
                        env=env, timeout=5, check=False,
                    )
                    focused = click_res.returncode == 0
            except Exception:
                pass
        if not focused:
            return 'focus-failed'
        commands = [
            [xdotool_bin, 'key', '--clearmodifiers', 'ctrl+a'],
            [xdotool_bin, 'key', '--clearmodifiers', 'BackSpace'],
        ]
        if value:
            commands.append([xdotool_bin, 'type', '--clearmodifiers', '--delay', '5', '--', value])
        for cmd in commands:
            res = subprocess.run(
                cmd, stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.PIPE,
                env=env, timeout=10, check=False,
            )
            if res.returncode != 0:
                return f'xdotool-{cmd[1]}-rc-{res.returncode}'
        return None

    def fill(self, role: int, name: str, value: str, *, require_showing: bool = True, dialog_name: str | None = None):
        node = self.find(role, name, require_showing=require_showing, dialog_name=dialog_name)
        if not isinstance(value, str) or len(value.encode()) > 65536:
            raise ValueError('normal native editable input exceeds its fixture bound')
        phase = 'editable-interface'
        primary_error: Exception | None = None
        try:
            editable = node.queryEditableText()
            phase = 'set-fixed-content'
            try:
                if editable.setTextContents(value) is True:
                    return
                phase = 'set-fixed-content-refused'
                primary_error = ValueError('normal native editable input refused its content')
            except Exception as set_err:
                primary_error = set_err
            # Fallback 1: AT-SPI deleteText + insertText for WebKitGTK entries where setTextContents is unsupported.
            phase = 'insert-fixed-content'
            try:
                current_len = 0
                try:
                    current_len = int(node.queryText().characterCount)
                except Exception:
                    current_len = 0
                if current_len > 0:
                    editable.deleteText(0, current_len)
                if editable.insertText(0, value, len(value)) is True:
                    return
            except Exception as ins_err:
                primary_error = ins_err
        except Exception as error:
            primary_error = error
        # Fallback 2: focus + xdotool select-all/replace for WebKitGTK ROLE_ENTRY lacking EditableText.
        fallback_error = self._fill_via_keyboard_fallback(node, value)
        if fallback_error is None:
            return
        refusal = CaseUnavailable('normal-native-editable-action-unavailable')
        mutation_obs = {
            'phase': phase,
            'exception_type': type(primary_error).__name__ if primary_error is not None else 'Unknown',
            'fallback_error': fallback_error,
            'role': int(role),
            'name': name,
        }
        if dialog_name is not None:
            mutation_obs['dialog_name'] = dialog_name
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
