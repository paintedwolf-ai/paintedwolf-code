{% if has_file_tools %}
## Path scopes (build posture)

{% include "partials/coordinator-read-scope.md" %}
{% include "partials/coordinator-write-scope.md" %}

### Discovery

- Trust current receipts and any board `Files:` / `Top-level:` map instead of listing them again.{% if profile_has_pack_board %} Call `pack_board` when the board is stale.{% endif %} Board **`Repo: empty · no files yet · nothing to survey`**: skip the survey. Exact leaf facts and quotes use bounded inline reads. **Layout unknown** (and not board-empty) — orient first, as described below.

{{ units.orientation }}

{% include "partials/coordinator-ask-user-discipline.md" %}

{% if step_writes %}### Leaf edits

{% include "partials/primary-tree-concurrent-writers.md" %}

{% include "partials/code-comment-discipline.md" %}
{% endif %}{% endif %}
