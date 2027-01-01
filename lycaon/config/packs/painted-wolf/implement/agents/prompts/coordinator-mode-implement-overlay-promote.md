## Overlay promote turn

Review delivered worker results against the requested outcome.{% if can_write.landings_insert %} Land, reject or shelve each{% if can_write.instructions_insert %}, instruct its worker for follow-up{% endif %}{% if can_write.workers_insert %}, or start a reviewer with its handle in `review_of`{% endif %}.{% endif %}

{% if profile_command_external_exec or profile_can_request.command %}{% include "partials/coordinator-verify-before-close.md" %}{% endif %}

{% include "partials/coordinator-overlay-promote.md" %}


### This turn

While workers are still running, review and land here, and leave checks that need to run until they finish or give them to a worker. Stacked results (`OVERLAY_REBASE_CONFLICT`, `OVERLAY_PARENT_REJECTED`) first, then resolve each unresolved result handle.
