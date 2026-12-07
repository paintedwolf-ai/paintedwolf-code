"""Submit selected fixture commands through one ordinary installed provider."""
import re
import threading
import time

from ..profile_observer import invocations
from ..provider import ProviderFixture
from ..records import CaseFailed


class AuxiliaryRequestRefused(ValueError):
    """A host request that offers no tools, such as a title or summary, is not the planned turn."""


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
        if isinstance(request, dict) and not request.get('tools'):
            raise AuxiliaryRequestRefused('fixture serves only tool-offering turns')
        with self._plan_lock:
            return super().completion(request)

    def turn_errors(self) -> list[str]:
        """Fixture errors on the planned turns, excluding refused auxiliary requests."""
        with self.lock:
            return [name for name in self.errors if name != AuxiliaryRequestRefused.__name__]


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
            details = invocations(turn.app, turn.session_id, ['command'], include_result=True)
            codes_by_identity = {(row['message_id'], row['tool_call_id'], row['outcome']): row['codes'] for row in details}
            evidence = []
            for row in rows[:4]:
                codes = codes_by_identity.get((row['message_id'], row['tool_call_id'], row['outcome']), [])
                safe_codes = [code for code in codes if re.fullmatch(r'[A-Za-z][A-Za-z0-9_.:-]{0,79}', code)][:8]
                evidence.append({'message_id': row['message_id'], 'tool_call_id': row['tool_call_id'],
                                 'outcome': row['outcome'], 'codes': safe_codes,
                                 'omitted_code_count': len(codes) - len(safe_codes)})
            error = CaseFailed('installed development chat returned an unexpected command outcome')
            error.observations = {'new_command_count': len(rows), 'new_command_results': evidence}
            raise error
        time.sleep(0.1)
    raise CaseFailed('installed development chat did not produce its new command receipt')
