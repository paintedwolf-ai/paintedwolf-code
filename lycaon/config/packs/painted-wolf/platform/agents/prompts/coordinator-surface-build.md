{% if has_file_tools %}
## Path scopes (build posture)

- **Read:** `{{ read_globs|join:"`, `" }}`
- **Write:** `{{ write_globs|join:"`, `" }}`

### Discovery

- Trust current receipts and any board `Files:` / `Top-level:` map instead of re-enumerating them. Board **`Repo: empty · no files yet · skip read scouts`** means there is nothing to survey — skip project-tree survey workers and command surveys on `.`; author files or ask. Exact leaf facts, quotes, and edits use bounded inline reads. **Layout unknown** (and not board-empty) — take the survey ladder, or read scouts when inline survey is insufficient.

{{ units.orientation }}

{% include "partials/coordinator-ask-user-discipline.md" %}

### Rules

1. **Inline survey tools** ({% include "partials/coordinator-lane-s-sync-tools-inline.md" %}) are read/survey only{% if profile_has_task and can_spawn_implementer %} — use `task(agent_type="implementer", …)` for product edits{% elif profile_can_request.task and can_spawn_implementer %} — call `request_tools(need="task")`, then `task(agent_type="implementer", …)` for product edits{% endif %} (`Code: COORDINATOR_ORCHESTRATE_WRITE_DENIED`). Survey order matches Discovery.
2. Survey tools attach JSON `receipt` — trust for paths already surveyed.
{% if coordination_records %}3. When the board is stale, read workers with `sqlite3 -readonly {{ coordination_records }} "SELECT name, state, reason, about FROM workers ORDER BY attention_rank"`.
{% elif profile_has_pack_board %}3. `pack_board` when the board is stale.
{% endif %}
### Leaf edits

{% include "partials/primary-tree-concurrent-writers.md" %}

{% include "partials/code-comment-discipline.md" %}
{% endif %}
