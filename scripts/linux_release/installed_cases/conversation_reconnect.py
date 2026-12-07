"""Observe new streamed text after returning to the same live desktop conversation."""
from pathlib import Path
import threading
import time
import uuid

from .desktop_ui import DesktopUI, retry_inventory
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
        self.first_flushed = threading.Event()
        self.second_flushed = threading.Event()
        self.reconnected = threading.Event()
        self.observed = threading.Event()

    def stream_choices(self, choice):
        if choice['finish_reason'] != 'stop':
            yield from super().stream_choices(choice)
            return
        yield {'index': 0, 'delta': {'role': 'assistant', 'content': self.before}, 'finish_reason': None}
        # The HTTP handler resumes iteration after flushing each chunk.
        self.first_flushed.set()
        if not self.reconnected.wait(90):
            return
        yield {'index': 0, 'delta': {'content': self.after}, 'finish_reason': None}
        self.second_flushed.set()
        if self.observed.wait(60):
            yield {'index': 0, 'delta': {}, 'finish_reason': 'stop'}


def marker_in_frame(ui, window, marker, deadline, seen):
    roles = {ui.api.ROLE_PARAGRAPH, getattr(ui.api, 'ROLE_STATIC', None), ui.api.ROLE_LABEL, ui.api.ROLE_TEXT}
    for node in ui.descendants(window, deadline):
        role = node.getRole()
        seen['visited'] += 1
        if role not in roles:
            continue
        value = node.name
        if value != marker:
            try:
                text = node.queryText()
            except NotImplementedError:
                continue
            length = text.characterCount
            value = text.getText(0, length) if 0 < length <= 256 else ''
        if not isinstance(value, str) or marker not in value:
            continue
        seen['containing'] += 1
        if value == marker:
            seen['exact'] += 1
            state = node.getState()
            if state.contains(ui.api.STATE_SHOWING) and not state.contains(ui.api.STATE_DEFUNCT):
                return True
    return False


def displayed_marker(ui, marker):
    deadline = time.monotonic() + 30
    seen = {'visited': 0, 'containing': 0, 'exact': 0}
    while time.monotonic() < deadline:
        try:
            for _, window in ui.windows(deadline):
                if marker_in_frame(ui, window, marker, deadline, seen):
                    return
        except Exception as error:
            if isinstance(error, CaseUnavailable) and time.monotonic() >= deadline:
                break
            if not retry_inventory(ui.app, error):
                raise
        time.sleep(.1)
    raise CaseUnavailable(f'the owned desktop did not display the exact live assistant marker: {seen}')


def current_project(ui, project):
    ui.find(ui.api.ROLE_PUSH_BUTTON, 'Switch project — ' + project.name)
    deadline = time.monotonic() + 15
    while time.monotonic() < deadline:
        try:
            frames = [node for _, node in ui.windows(deadline) if node.getRole() == ui.api.ROLE_FRAME]
        except Exception as error:
            if not retry_inventory(ui.app, error):
                raise
            time.sleep(.1)
            continue
        if len(frames) == 1:
            return
        break
    raise CaseUnavailable('live reconnect requires one visible installed desktop frame')


def reconnect_during_turn(turn, provider, other_project: Path):
    project_id, session_id = turn.observations['project_id'], turn.session_id
    stage = 'initial project'
    try:
        with DesktopUI(turn.app) as ui:
            current_project(ui, turn.project)
            stage = 'first live assistant delta'
            displayed_marker(ui, provider.before)
            stage = 'other project'
            other = GuiToolTurn(turn.app, provider, other_project).open_project()
            if other.observations['project_id'] == project_id:
                raise CaseFailed('the native project switch kept the original project')
            current_project(ui, other_project)
            stage = 'return to original project'
            turn.open_project()
            if (turn.observations['project_id'], turn.session_id) != (project_id, session_id):
                raise CaseFailed('the desktop did not return to the original live session')
            current_project(ui, turn.project)
            if not any(row['id'] == session_id and row['status'] == 'busy'
                       for row in sessions_for_project(turn.app, project_id)):
                raise CaseFailed('the original turn was no longer busy during reconnect')
            stage = 'new live assistant delta'
            provider.reconnected.set()
            displayed_marker(ui, provider.before + provider.after)
            return {'via': 'native_project_switch', 'other_project_id': other.observations['project_id'],
                    'same_busy_session': True, 'displayed_new_delta_before_completion': True}
    except CaseUnavailable as error:
        with provider.lock:
            requests = len(provider.observations)
            completed_tool = any(row['completed'] for row in provider.observations)
        raise CaseUnavailable(f'installed reconnect at {stage}: {error}; requests={requests}, '
                              f'tool_result_received={completed_tool}, first_delta_flushed={provider.first_flushed.is_set()}, '
                              f'second_delta_flushed={provider.second_flushed.is_set()}') from error
    finally:
        provider.reconnected.set()
        provider.observed.set()
