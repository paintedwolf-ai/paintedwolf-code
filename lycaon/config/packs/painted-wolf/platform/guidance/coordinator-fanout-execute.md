Execute the stamped fan-out wave — dispatch all legs in one batch, then wait for completion.

{% if fanout_plan %}
**Plan:**
{{ fanout_plan }}
{% endif %}

1. Start the workers of all legs together{% if can_write.workers_insert %}, a row for each in one statement{% endif %}, with the leg id from the host as `workflow_work_id` besides agent and brief. They only read.
2. {% if can_read.workers and token_await_host_condition %}Wait for all of them with {% include "partials/act-wait-workers.md" with wait_all=true %}; do{% else %}Do{% endif %} not synthesize until every completion envelope lands.
3. Do **not** add unstamped legs while this wave is running; the next phase adapts.

When every planned leg is complete or has exhausted its declared attempt allowance, the host advances automatically. An incomplete leg remains a coverage gap. If another attempt is allowed,{% if can_write.instructions_insert %} instruct that same worker to recover only what remains{% else %} keep its `workflow_work_id` and recover only that leg{% endif %}. Do not leave the phase yourself.
