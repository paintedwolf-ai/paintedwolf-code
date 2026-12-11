"""Bind native input to the selected focused entry and its actual owned active frame."""
from __future__ import annotations
import shutil
import time

from ..installed_cases.app import process_identity
from ..installed_cases.desktop_ui import owned_process
from ..installed_cases.records import CaseFailed, CaseUnavailable
from .protocol import focus, process_identity as validate_process_identity


class _FocusUnavailable(CaseUnavailable):
    pass


class EntryFocus:
    def __init__(self, app, ui, label: str, *, password: bool = False):
        if type(password) is not bool:
            raise ValueError('native input entry kind must be fixed')
        self.role = ui.api.ROLE_PASSWORD_TEXT if password else ui.api.ROLE_ENTRY
        self.app, self.ui, self.label = app, ui, label
        self.deadline = time.monotonic() + 90
        self.node = ui.find(self.role, label)
        self.entry = process_identity(self.node.get_process_id())
        self.root_launch = dict(validate_process_identity(app.observations['launch_identity']))
        shell = app.observations.get('shell_identity')
        self.launch = dict(validate_process_identity(shell)) if shell is not None else self.root_launch
        guardian = app.observations.get('guardian_identity')
        self.guardian = dict(validate_process_identity(guardian)) if guardian is not None else None
        self.x11_frame = self._activate_x11_frame()
        if self.node.queryComponent().grabFocus() is not True:
            raise CaseUnavailable('normal-owned-editor-focus-refused')
        self.observe()

    def _activate_x11_frame(self) -> tuple[dict[str, str], str, str] | None:
        session = self.app.observations.get('session')
        if not isinstance(session, dict) or session.get('Type') != 'x11':
            return None
        env = self.ui._x11_session_env()
        tool = shutil.which('xdotool')
        if env is None or tool is None:
            raise CaseUnavailable('normal-owned-editor-x11-activation-unavailable')
        self.app.require_running()
        self._stable(self.launch)
        if not owned_process(self.launch['pid'], self.app):
            raise CaseUnavailable('normal-owned-editor-x11-launch-unowned')
        window = self.ui._activate_x11_window(env, tool, pids=[self.launch['pid']])
        if not window or not self.ui._x11_window_is_owned_active(env, tool, window, self.launch):
            raise CaseUnavailable('normal-owned-editor-x11-activation-refused')
        return env, tool, window

    def _native_frame_active(self, node, frame, identity: dict) -> bool:
        if self.x11_frame is None:
            return bool(frame.getState().contains(self.ui.api.STATE_ACTIVE))
        # WebKit's accessible frame can omit ACTIVE while the X window actually has focus.
        env, tool, window = self.x11_frame
        ext = node.queryComponent().getExtents(getattr(self.ui.api, 'DESKTOP_COORDS', 0))
        return (ext.width > 0 and ext.height > 0
                and self.ui._x11_window_local_client_pid(env, window) == identity['pid']
                and self.ui._x11_point_in_window(
                    env, tool, window, ext.x + ext.width // 2, ext.y + ext.height // 2)
                and self.ui._x11_window_is_owned_active(env, tool, window, identity))

    def _stable(self, expected: dict):
        try:
            actual = process_identity(expected['pid'])
        except (FileNotFoundError, ProcessLookupError):
            error = CaseFailed('selected native input process disappeared before its required interaction')
            error.observations = {'native_input_process': expected, 'process_present': False}
            raise error from None
        if actual != expected:
            raise CaseFailed('selected native input process identity changed before its required interaction')

    def _stable_identities(self) -> None:
        checked: list[dict] = []
        for expected in (
            getattr(self, 'root_launch', self.launch),
            getattr(self, 'guardian', None),
            self.launch,
            self.entry,
        ):
            if expected is not None and expected not in checked:
                self._stable(expected)
                checked.append(expected)

    def observe(self) -> dict:
        now = time.monotonic()
        if now >= self.deadline:
            raise CaseUnavailable('fixed native input exceeded its operation observation deadline')
        deadline = min(self.deadline, now + 2)
        while True:
            try:
                return self._observe_once()
            except _FocusUnavailable:
                if time.monotonic() >= deadline:
                    raise
                time.sleep(0.05)

    def _observe_once(self) -> dict:
        self.app.require_running()
        self._stable_identities()
        node, ui = self.node, self.ui
        visible = bool(ui.visible(node))
        focused = bool(node.getState().contains(ui.api.STATE_FOCUSED))
        if not visible or not focused:
            # WebKit can replace the accessible entry during a normal editor render.
            # Re-observe the exact owned label; never refocus or replay delivered input.
            replacement = ui.find(self.role, self.label)
            replacement_identity = process_identity(replacement.get_process_id())
            if replacement_identity == self.entry:
                node = replacement
                self.node = replacement
                visible = bool(ui.visible(node))
                focused = bool(node.getState().contains(ui.api.STATE_FOCUSED))
        if not owned_process(self.entry['pid'], self.app) or not visible or not focused:
            error = _FocusUnavailable('normal-owned-editor-focus-unavailable')
            error.observations = {'native_input_focus': {'entry_identity': self.entry,
                'entry_visible': visible, 'entry_focused': focused}}
            raise error
        parent, seen, frame = node, set(), None
        for _ in range(64):
            parent = parent.get_parent()
            if parent is None:
                break
            marker = hash(parent)
            if marker in seen:
                raise ValueError('native input accessible parent chain cycles')
            seen.add(marker)
            if parent.getRole() in {ui.api.ROLE_FRAME, ui.api.ROLE_DIALOG}:
                frame = parent
                break
        if frame is None:
            raise _FocusUnavailable('normal-owned-editor-container-unavailable')
        frame_identity = process_identity(frame.get_process_id())
        visible = bool(ui.visible(frame))
        active = (frame_identity == self.launch and owned_process(frame_identity['pid'], self.app)
                  and visible and self._native_frame_active(node, frame, frame_identity))
        if not active:
            refusal = _FocusUnavailable('normal-owned-editor-active-frame-unavailable')
            refusal.observations = {'editor_focus': {'entry_identity': self.entry,
                'entry_focused': True, 'container_identity': frame_identity, 'container_active': bool(active)}}
            raise refusal
        self._stable_identities()
        return focus({'launch': self.launch, 'entry': self.entry, 'frame': frame_identity,
                      'entry_focused': True, 'frame_active': True, 'frame_visible': True})
