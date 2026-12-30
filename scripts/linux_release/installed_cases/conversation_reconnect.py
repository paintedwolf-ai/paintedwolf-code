"""Observe new streamed text after returning to the same live desktop conversation."""
from datetime import datetime
import json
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


def closed_streams(path, session_id, opened_after, switching_at, counts=None):
    if counts is None:
        counts = {}
    counts.clear()
    counts.update(capture=path.is_file(), session_streams=0, successful=0, before=0, after=0)
    if not path.is_file():
        return []
    if path.stat().st_size > 16 << 20:
        raise CaseUnavailable('installed HTTP diagnostic capture exceeded the observation bound')
    results = []
    with path.open('rb') as capture:
        for line in capture:
            if not line.endswith(b'\n'):
                break
            if b'/stream"' not in line:
                continue
            record = json.loads(line)
            if record.get('method') != 'GET' or record.get('path') != f'/v1/sessions/{session_id}/stream':
                continue
            counts['session_streams'] += 1
            if record.get('status') != 200 or record.get('stream') is not True:
                continue
            counts['successful'] += 1
            if not record.get('started_at') or not record.get('ts'):
                continue
            started = datetime.fromisoformat(record['started_at'].replace('Z', '+00:00')).timestamp()
            finished = datetime.fromisoformat(record['ts'].replace('Z', '+00:00')).timestamp()
            duration = round((finished - started) * 1_000_000)
            if duration <= 0:
                continue
            counts['before'] += int(started < opened_after or finished < switching_at)
            counts['after'] += int(started > switching_at)
            if opened_after <= started <= switching_at <= finished:
                results.append({'started_at': started, 'finished_at': finished, 'duration_us': duration})
    return results


def wait_closed_stream(path, session_id, opened_after, switching_at):
    deadline = time.monotonic() + 15
    counts = {}
    while time.monotonic() < deadline:
        spans = closed_streams(path, session_id, opened_after, switching_at, counts)
        if len(spans) == 1:
            return spans[0]
        if len(spans) > 1:
            raise CaseUnavailable('more than one live session stream overlapped the native switch')
        time.sleep(.1)
    raise CaseUnavailable(f'the installed engine did not record the owned session stream closing on the native switch: {counts}')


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


TRANSCRIPT_CONTAINER_NAME = 'Conversation'


def _visible_conversation_text(ui, deadline: float) -> str:
    frames = [node for _, node in ui.windows(deadline) if node.getRole() == ui.api.ROLE_FRAME]
    if len(frames) != 1:
        raise CaseUnavailable('live reconnect requires one visible installed desktop frame')
    transcripts = [
        node for node in ui.descendants(frames[0], deadline)
        if ui.visible(node) and (getattr(node, 'name', '') or '').strip() == TRANSCRIPT_CONTAINER_NAME
    ]
    if len(transcripts) != 1:
        raise CaseUnavailable('live reconnect requires one visible Conversation transcript container')
    transcript = transcripts[0]
    chunks: list[str] = []
    for node in ui.descendants(transcript, deadline):
        if node is transcript or not ui.visible(node):
            continue
        text = ''
        try:
            text_iface = node.queryText()
            if text_iface is not None:
                text = text_iface.getText(0, -1) or ''
        except Exception:
            text = ''
        if not text:
            text = getattr(node, 'name', '') or ''
        if not text or '\ufffc' in text:
            continue
        chunks.append(text)
    return '\n'.join(chunks)


def wait_visible_markers(ui, before: str, after: str, timeout: float = 15) -> dict:
    """Require both streamed markers to appear in the visible conversation once and in order."""
    first, second = before.strip(), after.strip()
    deadline = time.monotonic() + timeout
    last_counts = (0, 0)
    while time.monotonic() < deadline:
        try:
            text = _visible_conversation_text(ui, deadline)
        except Exception as error:
            if not retry_inventory(ui.app, error):
                raise
            time.sleep(.1)
            continue
        first_count = text.count(first)
        second_count = text.count(second)
        last_counts = (first_count, second_count)
        if second_count > 1:
            raise CaseFailed('the reopened live stream duplicated the second marker in the conversation')
        if first_count == 1 and second_count == 1:
            if text.index(first) < text.index(second):
                return {'first_marker_count': 1, 'second_marker_count': 1, 'ordered': True}
            raise CaseFailed('the reopened live stream displayed markers out of order in the conversation')
        time.sleep(.1)
    raise CaseFailed(
        f'the reopened live stream did not display both markers once and in order: counts={last_counts}'
    )


def reconnect_during_turn(turn, provider, other_project: Path, submitted_at):
    project_id, session_id = turn.observations['project_id'], turn.session_id
    route_capture = Path.home() / '.config/paintedwolf/debug/latest/http-requests.jsonl'
    stage = 'first streamed model response'
    try:
        if not provider.first_flushed.wait(30):
            raise CaseUnavailable('fixture did not flush its first streamed response')
        spans = []
        opened_after = submitted_at
        with DesktopUI(turn.app) as ui:
            for stage in ('original active session stream', 'reopened active session stream'):
                current_project(ui, turn.project)
                if not any(row['id'] == session_id and row['status'] == 'busy'
                           for row in sessions_for_project(turn.app, project_id)):
                    raise CaseFailed('the original turn was no longer busy during reconnect')
                switching_at = time.time()
                other = GuiToolTurn(turn.app, provider, other_project).open_project()
                if other.observations['project_id'] == project_id:
                    raise CaseFailed('the native project switch kept the original project')
                current_project(ui, other_project)
                spans.append(wait_closed_stream(route_capture, session_id, opened_after, switching_at))
                opened_after = time.time()
                turn.open_project()
                if (turn.observations['project_id'], turn.session_id) != (project_id, session_id):
                    raise CaseFailed('the desktop did not return to the original live session')
                if len(spans) == 1:
                    provider.reconnected.set()
                    if not provider.second_flushed.wait(15):
                        raise CaseUnavailable('fixture did not flush the second streamed response')
            stage = 'visible reopened stream markers'
            current_project(ui, turn.project)
            markers = wait_visible_markers(ui, provider.before, provider.after)
            return {'via': 'native_project_switch', 'other_project_id': other.observations['project_id'],
                    'same_busy_session': True, 'live_stream_reopened_before_completion': True,
                    'visible_markers': markers, 'session_stream_requests': spans}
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
