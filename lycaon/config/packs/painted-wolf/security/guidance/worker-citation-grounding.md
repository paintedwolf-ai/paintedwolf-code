[host:worker-citation-grounding]

Write the row in `deliveries` again with the full report, fixing what the refusal lists. Put handles in `evidence`, never as `[kind#n]` tags in narrative.
Copy excerpts from an observation, never memory; {% if session_records %}read one back with `sqlite3 -readonly {{ session_records }} "SELECT session_id, handle_id, line_no, text FROM observation_lines WHERE handle_id = 'HANDLE'"`, putting its handle in place of HANDLE. `observations` lists handles by `path`.{% elif profile_has_recall %}recover one with `recall(query="handle:read#3")` or a `path:` query.{% else %}re-observe it with an offered tool.{% endif %}
