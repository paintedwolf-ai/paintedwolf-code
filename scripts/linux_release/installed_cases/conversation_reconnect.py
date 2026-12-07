"""Observe new streamed text after returning to the same live desktop conversation."""
from pathlib import Path
import threading
import time
import uuid

from .desktop_ui import DesktopUI
from .profile_observer import sessions_for_project
from .provider import ProviderFixture
from .records import CaseFailed, CaseUnavailable
from .ui_adapter import GuiToolTurn


class ReconnectProvider(ProviderFixture):
    def __init__(self):
        super().__init__([{'name': 'command', 'arguments': {'command': '/usr/bin/true'}}])
        self.gui_purpose = True
        nonce = uuid.uuid4().hex
        self.before = 'First stream marker ' + nonce
        self.after = ' Second stream marker ' + nonce
        self.reconnected = threading.Event()
        self.observed = threading.Event()

    def stream_choices(self, choice):
        if choice['finish_reason'] != 'stop':
            yield from super().stream_choices(choice)
            return
        yield {'index': 0, 'delta': {'role': 'assistant', 'content': self.before}, 'finish_reason': None}
        if not self.reconnected.wait(90):
            return
        yield {'index': 0, 'delta': {'content': self.after}, 'finish_reason': None}
        if self.observed.wait(60):
            yield {'index': 0, 'delta': {}, 'finish_reason': 'stop'}


def displayed_marker(ui, marker):
    deadline = time.monotonic() + 30
    while time.monotonic() < deadline:
        for _, window in ui.windows(deadline):
            for node in ui.descendants(window, deadline):
                if not ui.visible(node) or node.getRole() not in {
                        ui.api.ROLE_PARAGRAPH, ui.api.ROLE_STATIC, ui.api.ROLE_LABEL, ui.api.ROLE_TEXT}:
                    continue
                if node.name == marker:
                    return
                try:
                    text = node.queryText()
                except NotImplementedError:
                    continue
                if 0 < text.characterCount <= 256 and text.getText(0, text.characterCount) == marker:
                    return
        time.sleep(.1)
    raise CaseUnavailable('the owned desktop did not display the exact live assistant marker')


def current_project(ui, project):
    frames = [node for _, node in ui.windows() if node.getRole() == ui.api.ROLE_FRAME]
    if len(frames) != 1:
        raise CaseUnavailable('live reconnect requires one visible installed desktop frame')
    ui.find(ui.api.ROLE_PUSH_BUTTON, 'Switch project — ' + project.name)


def reconnect_during_turn(turn, provider, other_project: Path):
    project_id, session_id = turn.observations['project_id'], turn.session_id
    try:
        with DesktopUI(turn.app) as ui:
            current_project(ui, turn.project)
            displayed_marker(ui, provider.before)
            other = GuiToolTurn(turn.app, provider, other_project).open_project()
            if other.observations['project_id'] == project_id:
                raise CaseFailed('the native project switch kept the original project')
            current_project(ui, other_project)
            turn.open_project()
            if (turn.observations['project_id'], turn.session_id) != (project_id, session_id):
                raise CaseFailed('the desktop did not return to the original live session')
            current_project(ui, turn.project)
            if not any(row['id'] == session_id and row['status'] == 'busy'
                       for row in sessions_for_project(turn.app, project_id)):
                raise CaseFailed('the original turn was no longer busy during reconnect')
            provider.reconnected.set()
            displayed_marker(ui, provider.before + provider.after)
            return {'via': 'native_project_switch', 'other_project_id': other.observations['project_id'],
                    'same_busy_session': True, 'displayed_new_delta_before_completion': True}
    finally:
        provider.reconnected.set()
        provider.observed.set()
