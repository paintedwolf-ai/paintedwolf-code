[host:worker-cancel-closeout]

This leg was canceled{% if cancel_reason %} — {{ cancel_reason }}{% endif %}.

{% include "partials/completion-envelope-only-turn.md" %}

{% if can_write.deliveries_insert %}Set `leg_status` to `partial`. {% endif %}Report work completed so far, concrete unknowns, and what a follow-up leg should do.
