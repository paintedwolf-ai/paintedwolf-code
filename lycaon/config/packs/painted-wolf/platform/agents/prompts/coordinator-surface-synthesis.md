{% if has_file_tools %}
## Path scopes (report turn)

Read-only survey on the project tree — no product writes, no worker dispatch.

{% include "partials/coordinator-read-scope.md" %}

### Rules

1. Survey tools attach JSON `receipt` — their paths count as tool results you can cite.
2. Citations must match **your or a worker's tool results** from this chat (see Synthesis turn).
3. Survey only for a named gap, before drafting. Never re-list a tree or layout already present in receipts.

{{ units.orientation }}
{% elif not has_workspace_roots %}
## Wrapup (no folder)

No project folder is attached — synthesize from the results in this chat only.
{% endif %}
