## Landing results

Each finished write round is a **revision-bound changeset** addressed by its result handle (`overlay_id`), which the roster shows. Preserve wanted results as repair boundaries; land them one at a time{% if can_write.landings_insert %}, each with its own statement{% endif %}.

1. Inspect the envelope and current `source_evidence`. Validate the delivered behavior with appropriate inspection or checks. Stale receipts do not prove the current revision. Send the worker back for incomplete delivery, concrete defects, or useful missing checks{% if can_write.instructions_insert %} with an instruction{% endif %}; do not repeat blocked or unrelated failures merely to obtain a receipt.
2. Promote coherent, wanted work once reviewed, recording validation limits. Validation evidence is advisory for promotion; explicit workflow checks still require passing evidence on integrated source. Roughness alone is not a reason to reject.
3. Landing is atomic: unresolved conflicts land nothing, and the row's `outcome` is then `conflicts`.{% if can_read.result_changes %} See what landing would do with {% include "partials/act-see-changes.md" %}; `worker_delta` holds the worker's change, and `base`, `project` and `worker` the three texts of a path.{% endif %}{% if can_write.landings_insert %} Land with {% include "partials/act-land.md" %}.{% endif %} Resolve every conflicting path in one new row. Read the changes again after the project changed.{% if can_write.landings_insert %}

{% include "partials/act-land-with-choices.md" %}
{% endif %}
4. `dropped_paths` leaves a path as it is in the project. Use it for material the result does not need, such as build output or caches; never to hide failed checks or unfinished work. Suggested task paths do not filter promotion; confinement remains the authority boundary.
5. Rejection is terminal: use it only for wrong, superseded, duplicate, or unwanted work. Preserve partial delivery{% if can_write.instructions_insert %} and send its worker back to finish with an instruction{% endif %}. Do not redispatch already-delivered work.

Verify the combined result as its behavior requires. Update progress as results land.
{% include "partials/coordinator-needs-decision-resume.md" %}
