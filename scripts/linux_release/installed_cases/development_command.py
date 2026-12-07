"""Submit selected fixture commands through one ordinary installed provider."""
import threading
import time

from .profile_observer import invocations
from .provider import ProviderFixture
from .records import CaseFailed


class PlannedCommandFixture(ProviderFixture):
    """Serve one selected command at a time through the installed desktop provider."""

    def __init__(self):
        super().__init__([{'name': 'command', 'arguments': {'command': '/usr/bin/true'}}])
        self._plan_lock = threading.Lock()
        self.gui_purpose = True

    def select(self, arguments: dict):
        with self._plan_lock:
            self.calls = [{'name': 'command', 'arguments': arguments}]

    def completion(self, request: dict) -> dict:
        with self._plan_lock:
            return super().completion(request)


def submit_command(turn, provider: PlannedCommandFixture, arguments: dict) -> str:
    seen = {row['message_id'] for row in invocations(turn.app, turn.session_id, ['command'])}
    provider.select(arguments)
    turn.submit()
    deadline = time.monotonic() + 30
    while time.monotonic() < deadline:
        turn.app.require_running()
        rows = [row for row in invocations(turn.app, turn.session_id, ['command'])
                if row['message_id'] not in seen]
        if len(rows) == 1 and rows[0]['outcome'] == 'completed':
            return rows[0]['message_id']
        if rows:
            raise CaseFailed('installed development chat returned an unexpected command outcome')
        time.sleep(0.1)
    raise CaseFailed('installed development chat did not produce its new command receipt')
