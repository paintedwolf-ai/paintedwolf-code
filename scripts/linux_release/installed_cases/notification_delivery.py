"""Verify two successive messages update the installed desktop's unread notification."""
from __future__ import annotations

import shutil
import subprocess
import tempfile
import time
from pathlib import Path

from .desktop_ui import DesktopUI
from .notification_chat import _HeldCompletion, _background_owned_window, _finished_notice
from .records import CaseFailed, CaseUnavailable
from .ui_adapter import GuiToolTurn


def _wait_withdrawal(bus, offset: int, notification_id: int):
    deadline = time.monotonic() + 15
    while time.monotonic() < deadline:
        if any(row.get('method') == 'CloseNotification' and row.get('id') == notification_id
               for row in bus.events()[offset:]):
            return
        time.sleep(0.1)
    raise CaseFailed('reading the installed chat did not withdraw its exact notification')


def _background_turn(ui, env: dict, xdotool: str, identity: dict, provider, turn, bus) -> tuple[str, dict]:
    provider.finished.clear()
    provider.release.clear()
    offset = len(bus.events())
    turn.submit()
    try:
        if not provider.finished.wait(20):
            raise CaseUnavailable('installed chat did not reach the held fixture completion')
        window = _background_owned_window(ui, env, xdotool, identity)
        # Composer readiness and first-run checks can delay Send. Hold a real
        # in-flight turn beyond Den's four-second finished-notification floor.
        time.sleep(5)
        released_at = time.monotonic()
        provider.release.set()
        receipt = _finished_notice(bus, offset, released_at)
        if ui._active_x11_window(env, xdotool) == window:
            raise CaseFailed('installed app entered the foreground before background delivery was proved')
        return window, receipt
    finally:
        provider.release.set()


def notification_delivery(app, bus, observations: dict):
    identity = observations['initial']['interactive_window']['ui_identity']
    with DesktopUI(app) as ui:
        env = ui._x11_session_env()
    xdotool = shutil.which('xdotool')
    if env is None or xdotool is None:
        raise CaseUnavailable('installed notification delivery requires a measured X11 desktop')
    with tempfile.TemporaryDirectory(prefix='pw-notification-delivery-') as directory, _HeldCompletion() as provider:
        with GuiToolTurn(app, provider, Path(directory).resolve()) as turn, DesktopUI(app) as ui:
            observations['session_id'] = turn.session_id
            try:
                for phase in ('first', 'second'):
                    window, notice = _background_turn(ui, env, xdotool, identity, provider, turn, bus)
                    observations[f'{phase}_delivery'] = notice
                    if phase == 'second' and notice['id'] == observations['first_delivery']['id']:
                        raise CaseFailed('installed app reused a withdrawn native notification')
                    offset = len(bus.events())
                    pids = ui._descendant_pids([identity['pid']])
                    activated = ui._activate_x11_window(env, xdotool, window_id=window, pids=pids)
                    if activated != window or not ui._x11_window_is_owned_active(env, xdotool, window, identity):
                        raise CaseUnavailable('the measured installed chat could not be brought to the foreground')
                    _wait_withdrawal(bus, offset, notice['id'])
                    observations[f'{phase}_withdrawal'] = notice['id']
            except subprocess.SubprocessError as error:
                raise CaseUnavailable('installed notification delivery could not observe its X11 window') from error
            if provider.errors:
                raise CaseFailed('installed notification delivery recorded a fixture provider error')
