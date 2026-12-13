"""Observe the installed host's durable result for the exact submitted fixture."""
from __future__ import annotations

import json
import time
import uuid

from ..conversation_gui import _wait_session_idle
from ..profile_observer import fixture_call_ids, invocations
from ..provider import ProviderFixture


class DocumentProvider(ProviderFixture):
    call_id = ""

    def completion(self, request):
        response = super().completion(request)
        for call in response["choices"][0]["message"].get("tool_calls", []):
            call["id"] = self.call_id
        return response


def submit(turn, provider, name, arguments):
    previous = fixture_call_ids(turn.app, turn.session_id, name, arguments)
    provider.call_id = "document-" + uuid.uuid4().hex
    provider.calls = [{"name": name, "arguments": arguments}]
    turn.submit()
    deadline = time.monotonic() + 100
    while time.monotonic() < deadline:
        identifiers = fixture_call_ids(turn.app, turn.session_id, name, arguments) - previous
        if len(identifiers) > 1:
            raise ValueError("multiple host calls matched the document fixture")
        matches = [row for row in invocations(turn.app, turn.session_id, [name], include_result=True)
                   if row["tool_call_id"] in identifiers]
        if len(matches) == 1:
            break
        time.sleep(0.25)
    else:
        raise ValueError("installed document fixture produced no matching tool result")
    row = matches[0]
    idle, status = _wait_session_idle(turn.app, turn.observations["project_id"], turn.session_id, 40)
    try:
        parsed, _ = json.JSONDecoder().raw_decode(row["content"].lstrip())
    except ValueError:
        parsed = {}
    facts = {"call_id": row["tool_call_id"], "message_id": row["message_id"], "outcome": row["outcome"],
             "codes": row["codes"], "idle": idle, "session_status": status}
    return facts, parsed if isinstance(parsed, dict) else {}
