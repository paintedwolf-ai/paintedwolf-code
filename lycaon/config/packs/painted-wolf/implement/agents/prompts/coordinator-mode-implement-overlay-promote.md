## Overlay promote turn

Review delivered worker results against the requested outcome{% if profile_has_preview_overlay %}: preview{% endif %}{% if profile_has_promote_overlay %}, promote{% endif %}{% if profile_has_reject_overlay %}, reject{% endif %}{% if profile_has_shelve_overlay %}, shelve{% endif %}{% if can_write.instructions_insert %}, instruct the worker for follow-up{% endif %}{% if can_write.workers_insert %}, or start a reviewer with the handle in `review_of`{% endif %}.

{% if profile_command_external_exec or profile_can_request.command %}{% include "partials/coordinator-verify-before-close.md" %}{% endif %}

{% include "partials/coordinator-overlay-promote.md" %}


### This turn

While workers are still running, review and land here, and leave checks that need to run until they finish or give them to a worker. Stacked results (`OVERLAY_REBASE_CONFLICT`, `OVERLAY_PARENT_REJECTED`) first, then resolve each unresolved result handle.
