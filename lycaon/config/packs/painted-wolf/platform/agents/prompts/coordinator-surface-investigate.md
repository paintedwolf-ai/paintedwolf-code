{% if has_file_tools %}
## Path scopes (investigate surface)

Product read/write on the project tree.

- **Read:** `{{ read_globs|join:"`, `" }}`
- **Write:** `{{ write_globs|join:"`, `" }}`
- Project instruction, skill, prompt, rule, workflow, and settings files are writable under approval; they ask before they change.

### Rules

{% if coordination_records %}When the board is stale, read workers with `sqlite3 -readonly {{ coordination_records }} "SELECT name, state, reason, about FROM workers ORDER BY attention_rank"`.

{% elif profile_has_pack_board %}Read `pack_board` only when stale.

{% endif %}{{ units.orientation }}

{% elif can_spawn_web_research %}
## Investigate (no folder)

No project folder is attached{% if profile_has_task %} — use `task(agent_type="web-researcher", …)` for external research{% elif profile_has_request_tools %} — load worker dispatch through `request_tools`, then start a `web-researcher` for external research{% endif %}. Attach a folder to enable inline edits and codebase scouts.
{% endif %}
