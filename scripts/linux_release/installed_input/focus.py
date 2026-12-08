"""Bind native input to the selected focused entry and its actual owned active frame."""
from __future__ import annotations
import os
import shutil
import time

from ..installed_cases.app import process_identity, session_environment
from ..installed_cases.desktop_ui import owned_process
from ..installed_cases.records import CaseFailed, CaseUnavailable
from ..installed_cases.x11.ownership import activate_x11_window_with_reason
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
        self._ensure_window_active()
        if self.node.queryComponent().grabFocus() is not True:
            raise CaseUnavailable('normal-owned-editor-focus-refused')
        self.observe()

    def _x11_session_env(self) -> dict[str, str] | None:
        session = self.app.observations.get('session')
        if not isinstance(session, dict):
            return None
        if str(session.get('Type', '')).strip().lower() != 'x11':
            return None
        if session.get('WAYLAND_DISPLAY'):
            return None
        if 'id' in session:
            try:
                env = dict(session_environment(session))
            except (CaseUnavailable, KeyError, OSError, ValueError):
                return None
            if (
                str(env.get('XDG_SESSION_TYPE', '')).strip().lower() == 'wayland'
                or env.get('WAYLAND_DISPLAY')
                or not env.get('DISPLAY')
            ):
                return None
            env['LC_ALL'] = 'C'
            return env
        disp = session.get('Display') or session.get('display')
        if not isinstance(disp, str) or not disp.strip():
            return None
        env = dict(os.environ)
        if (
            str(env.get('XDG_SESSION_TYPE', '')).strip().lower() == 'wayland'
            or env.get('WAYLAND_DISPLAY')
        ):
            return None
        env['DISPLAY'] = disp.strip()
        env['LC_ALL'] = 'C'
        return env

    def _ensure_window_active(self) -> None:
        env = self._x11_session_env()
        if env is None:
            return
        xdotool_bin = shutil.which('xdotool')
        if not xdotool_bin:
            return
        if not owned_process(self.launch['pid'], self.app):
            return
        activate_x11_window_with_reason(env, xdotool_bin, pids=[self.launch['pid']])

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
