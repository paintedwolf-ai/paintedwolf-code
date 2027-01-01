{% if has_file_tools %}
## Path scopes (build posture)

{% include "partials/coordinator-read-scope.md" %}
{% include "partials/coordinator-write-scope.md" %}

### Discovery

- Trust current receipts and any board `Files:` / `Top-level:` map instead of re-enumerating them. Board **`Repo: empty · no files yet · skip read scouts`** means there is nothing to survey — skip project-tree survey workers and command surveys on `.`; author files or ask. Exact leaf facts, quotes, and edits use bounded inline reads. **Layout unknown** (and not board-empty) — orient first{% if units.orientation %}, as described below{% endif %}.

{{ units.orientation }}

{% include "partials/coordinator-ask-user-discipline.md" %}

### Rules

1. **Inline survey tools** ({% include "partials/coordinator-lane-s-sync-tools-inline.md" %}) are read/survey only (`Code: COORDINATOR_ORCHESTRATE_WRITE_DENIED`). Survey order matches Discovery.
2. Survey tools attach JSON `receipt` — trust for paths already surveyed.
{% if profile_has_pack_board %}3. `pack_board` when the board is stale.
{% endif %}
### Leaf edits

{% include "partials/primary-tree-concurrent-writers.md" %}

{% include "partials/code-comment-discipline.md" %}
{% endif %}
