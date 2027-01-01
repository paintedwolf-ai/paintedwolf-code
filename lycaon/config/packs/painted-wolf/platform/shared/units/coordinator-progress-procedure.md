---
description: >-
  Maintaining the coordinator checklist before mutations and dispatch,
  reconciling worker results, and closing delivered work.
slot: procedures
order: 5
attaches: [plan.insert]
hosts: [coordinator]
---
Keep the deliverables of a request in the `plan` table; what you write in a reply changes no row. {% include "partials/act-keep-plan.md" %}

Add the rows before the first {% if progress_gated_tools %}{% for tool in progress_gated_tools %}{% if not forloop.First %}{% if forloop.Last %}{% if forloop.Counter > 2 %}, or {% else %} or {% endif %}{% else %}, {% endif %}{% endif %}`{{ tool }}`{% endfor %}{% else %}governed work{% endif %}, one for each deliverable{% if visual_show_available %}; for UI/CLI work or demos, include a `Snapshot the running UI` or `Snapshot the terminal` row separate from behavior verification{% endif %}. Each request gets rows of its own; the done rows of earlier requests stay. Reads, deletion, explanations, and scratch/saved-output commands need none.

States: `pending` is open, `done` is delivered, `na` will not be done, `optional` is a note that holds nothing up. Mark a row `done` only when it is; a row that is no longer wanted becomes `na`.

{% if can_write.result_acknowledgements_insert %}When the host lists worker results that wait for you, review them first, then say so: `sqlite3 {{ coordination_records }} "INSERT INTO result_acknowledgements(task_id) VALUES ('<result handle>')"`. Until then further governed work is refused (`PROGRESS_RECONCILIATION_REQUIRED`). Sending the worker on, reviewing its result with another worker, or landing, rejecting or shelving its changes says the same. It closes no row of the plan.

{% endif %}{% if progress_ungated_lifecycle_tools %}Lifecycle tools are never gated: {% for tool in progress_ungated_lifecycle_tools %}`{{ tool }}`{% if not forloop.Last %}, {% endif %}{% endfor %}.

{% endif %}Reconcile progress. Continue open work. Answer when settled.
