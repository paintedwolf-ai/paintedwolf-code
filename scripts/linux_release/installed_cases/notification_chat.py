"""Witness a real background chat notification and its installed X11 activation."""
from __future__ import annotations

import shutil
import subprocess
import tempfile
import threading
import time
from pathlib import Path

from .desktop_ui import DesktopUI, retry_inventory
from .provider import ProviderFixture
from .records import CaseFailed, CaseUnavailable
from .ui_adapter import GuiToolTurn

_RESULT = 'Installed notification chat completed.'
_X11_TIMESTAMP = """import gi
gi.require_version('Gtk', '3.0')
gi.require_version('Gdk', '3.0')
gi.require_version('GdkX11', '3.0')
from gi.repository import Gdk, GdkX11, Gtk
window = Gtk.Window()
window.add_events(Gdk.EventMask.PROPERTY_CHANGE_MASK)
window.realize()
print(GdkX11.x11_get_server_time(window.get_window()))
window.destroy()
"""


class _HeldCompletion(ProviderFixture):
    def __init__(self):
        super().__init__([{'name': 'command', 'arguments': {'command': '/usr/bin/true'}}])
        self.gui_purpose = True
        self.finished = threading.Event()
        self.release = threading.Event()

    def completion(self, request: dict) -> dict:
        response = super().completion(request)
        message = response['choices'][0]['message']
        if message['content'] == 'Fixture complete.':
            self.finished.set()
            if not self.release.wait(30):
                raise ValueError('notification qualification did not release its owned turn')
            message['content'] = _RESULT
        return response


def _background_owned_window(ui, env: dict, xdotool: str, identity: dict) -> str:
    window = ui._active_x11_window(env, xdotool)
    if not ui._x11_window_is_owned_active(env, xdotool, window, identity):
        raise CaseUnavailable('installed chat window is not the measured active X11 window')
    subprocess.run([xdotool, 'windowminimize', window], env=env, capture_output=True, check=True, timeout=5)
    deadline = time.monotonic() + 5
    while time.monotonic() < deadline:
        if ui._active_x11_window(env, xdotool) != window:
            return window
        time.sleep(0.1)
    raise CaseUnavailable('installed chat window did not enter the background')


def _release_background_completion(provider) -> float:
    # A slow composer may consume the entire interval before Send. Exercise
    # Den's meaningful-run policy only while a real reply is held in background.
    time.sleep(5)
    released_at = time.monotonic()
    provider.release.set()
    return released_at


def _finished_notice(bus, offset: int, baseline: float) -> dict:
    deadline = baseline + 20
    while time.monotonic() < deadline:
        notices = [
            row for row in bus.events()[offset:]
            if row.get('method') == 'Notify' and row.get('summary') == 'Painted Wolf Code'
            and isinstance(row.get('body'), str) and row['body'].startswith('Finished — ')
        ]
        if notices:
            if (len(notices) != 1 or type(notices[0].get('id')) is not int or notices[0]['id'] <= 0
                    or notices[0].get('replaces_id') != 0 or 'default' not in notices[0].get('actions', [])):
                raise CaseFailed('installed chat emitted an invalid or ambiguous notification')
            return notices[0]
        time.sleep(0.1)
    raise CaseFailed('installed background chat did not deliver its finished notification')


def _shows_fixture_reply(ui, node) -> bool:
    if not ui.visible(node):
        return False
    if node.name == _RESULT:
        return True
    text_roles = {ui.api.ROLE_TEXT, ui.api.ROLE_LABEL, ui.api.ROLE_PARAGRAPH, ui.api.ROLE_STATIC}
    if node.getRole() not in text_roles:
        return False
    try:
        text = node.queryText()
        length = text.characterCount
        return type(length) is int and len(_RESULT) <= length <= 512 and text.getText(0, length).strip() == _RESULT
    except NotImplementedError:
        return False


def _await_activated_chat(ui, env: dict, xdotool: str, window: str, identity: dict, observations: dict):
    deadline = time.monotonic() + 20
    observations['owned_window_raised'] = False
    observations['visible_fixture_reply'] = False
    while time.monotonic() < deadline:
        if ui._x11_window_is_owned_active(env, xdotool, window, identity):
            observations['owned_window_raised'] = True
            # Activation re-renders the restored chat, so earlier nodes may vanish mid-scan.
            try:
                for _, frame in ui.windows(deadline):
                    if any(_shows_fixture_reply(ui, node) for node in ui.descendants(frame, deadline)):
                        observations['visible_fixture_reply'] = True
                        return
            except Exception as error:
                if not retry_inventory(ui.app, error):
                    raise
        time.sleep(0.1)
    raise CaseFailed('notification activation did not raise the installed window and restore the completed chat')


def notification_chat(app, bus, observations: dict):
    identity = observations['initial']['interactive_window']['ui_identity']
    with DesktopUI(app) as ui:
        env = ui._x11_session_env()
    xdotool = shutil.which('xdotool')
    if env is None or xdotool is None:
        raise CaseUnavailable('notification chat activation requires the measured X11 desktop')
    with tempfile.TemporaryDirectory(prefix='pw-notification-chat-') as directory, _HeldCompletion() as provider:
        with GuiToolTurn(app, provider, Path(directory).resolve()) as turn:
            offset = len(bus.events())
            turn.submit()
            try:
                if not provider.finished.wait(20):
                    raise CaseUnavailable('installed chat did not reach the held fixture completion')
                with DesktopUI(app) as ui:
                    ui.click('New chat')
                    ui.find(ui.api.ROLE_ENTRY, 'What would you like to work on?')
                    window = _background_owned_window(ui, env, xdotool, identity)
                    observations['background'] = {'original_session_id': turn.session_id, 'alternate_composer': True}
                    released_at = _release_background_completion(provider)
                    notice = _finished_notice(bus, offset, released_at)
                    if ui._active_x11_window(env, xdotool) == window:
                        raise CaseFailed('installed window returned to the foreground before notification activation')
                    observations['notify_event'] = notice
                    observations['activation_timestamp_probe'] = 'started'
                    timestamp = subprocess.run(
                        ['/usr/bin/python3', '-c', _X11_TIMESTAMP], env={**env, 'GDK_BACKEND': 'x11'}, capture_output=True,
                        check=True, timeout=5, text=True,
                    ).stdout.strip()
                    if not timestamp.isdecimal() or not 0 < int(timestamp) <= 0xffffffff:
                        raise CaseUnavailable('X11 server did not provide an activation timestamp')
                    observations['activation_timestamp_probe'] = 'observed'
                    bus.emit_activation_and_action(notice['id'], token=f'pw-qualification_TIME{timestamp}')
                    observations['activation_signals_observed'] = True
                    observations['activated_chat'] = {'session_id': turn.session_id}
                    _await_activated_chat(ui, env, xdotool, window, identity, observations['activated_chat'])
                if provider.errors:
                    raise CaseFailed('installed notification provider recorded a fixture error')
            except subprocess.SubprocessError as error:
                observations['activation_transport_error'] = type(error).__name__
                raise CaseUnavailable('could not observe the owned X11 notification activation') from error
            finally:
                provider.release.set()
