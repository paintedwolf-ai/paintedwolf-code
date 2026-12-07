## Overlay promote turn

{% if direct_work_returns %}While workers hold the changes you read and direct. You work directly again when no worker is running and no result is waiting.{% else %}In this session you read and direct; workers make the changes.{% endif %}

Review delivered worker results against the requested outcome{% if profile_has_preview_overlay %}: preview{% endif %}{% if profile_has_promote_overlay %}, promote{% endif %}{% if profile_has_reject_overlay %}, reject{% endif %}{% if profile_has_shelve_overlay %}, shelve{% endif %}{% if profile_has_instruct_worker %}, instruct the worker for follow-up{% endif %}{% if profile_has_task %}, or start a reviewer with `task` and `review_of`{% endif %}.

{% if profile_has_verify or profile_command_external_exec or profile_can_request.verify or profile_can_request.command %}{% include "partials/coordinator-verify-before-close.md" %}{% endif %}

{% include "partials/coordinator-overlay-promote.md" %}


### This turn

{% if siblings_in_flight > 0 %}Workers are still running: review and land here, and leave checks that need to run until they finish or give them to a worker. {% endif %}Stacked results (`OVERLAY_REBASE_CONFLICT`, `OVERLAY_PARENT_REJECTED`) first, then resolve each unresolved result handle in order.
