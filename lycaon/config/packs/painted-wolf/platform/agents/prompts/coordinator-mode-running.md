{% if execution_mode == "orchestrate" %}## After worker or debate rounds

Spawn follow-up per topology while work remains.

{% if can_read.workers %}Where each worker stands: {% include "partials/read-workers.md" %}. Its `brief` and `scope` are in the same table.{% endif %}{% if can_read.shared_findings %} What workers told one another is in `shared_findings` of the session records.{% endif %}{% if can_read.result_changes %} The three texts of a conflict are in `result_changes` of the session records.{% endif %}

When `requires_isolation` is true, use isolated topology — shared-tree debate results need promote + verify on the primary tree.

Spot-check worker outcomes before synthesis or advance — envelopes route; they do not prove.

{% endif %}The host adds run-context blocks (workflow state, roster, board) after the newest user message each turn — read them before acting.
