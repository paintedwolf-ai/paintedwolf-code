---
description: >-
  Looking up what this session or its worker legs already observed instead of
  re-running a tool, or recovering a compacted result by its handle.
slot: orientation
order: 27
attaches: [command]
hosts: [coordinator, worker]
---
{% if session_records %}- **Already observed:** before you run something again only to see its output, or when its text is gone from context, look it up with `sqlite3 -readonly {{ session_records }} "SELECT handle_id, session_id, tool, path, snippet, created_at FROM observations WHERE path LIKE '%PART%' OR snippet LIKE '%WORD%' ORDER BY created_at DESC LIMIT 20"`. `observation_lines` holds the full lines by `handle_id` and `session_id`. It says what was seen and when, not what a file holds now.{% endif %}
