---
description: >-
  Looking up what this session or its worker legs already observed instead of
  re-running a tool, or recovering a compacted result by its handle.
slot: orientation
order: 27
attaches: [command]
hosts: [coordinator, worker]
---
{% if session_records %}- **Already observed:** before you run something again only to see its output, or when its text is gone from context, search what this session and its workers said and saw with `sqlite3 -readonly {{ session_records }} "SELECT handle_id, session_id, kind, path, snippet, created_at FROM search WHERE query = 'login timeout' ORDER BY rank LIMIT 10"`. The best match comes first and every word must occur; OR and NOT in capitals also work. `observation_lines` holds the full lines by `handle_id` and `session_id`, and `observations` lists results by `path` or `tool`. A record says what was seen and when, not what a file holds now.{% endif %}
