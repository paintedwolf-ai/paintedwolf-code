[host:context-trimmed]

Earlier rows of this session, tool results and the calls that produced them, no longer fit the model window and have left your context. Anything pinned above is intact; the evidence behind it is not.

Do not repeat searches to rebuild what was trimmed. The same call returns the same bytes, and the window that dropped them will drop them again. {% if session_records %}The rows are still in the session records: find what you need with `sqlite3 -readonly {{ session_records }} "SELECT ord, message_id, role, substr(body, 1, 200) AS start FROM messages ORDER BY ord DESC LIMIT 50"`, then read that message's `body` alone.{% elif can_read_history %}The rows are still on record: recover the needed observation with `recall(query="handle:…")` and its exact handle.{% else %}Reacquire only what the next step needs, and state any gap you cannot fill.{% endif %}
