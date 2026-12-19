Execute the stamped fan-out wave — dispatch all legs in one batch, then wait for completion.

{% if fanout_plan %}
**Plan:**
{{ fanout_plan }}
{% endif %}

1. Dispatch every leg{% if profile_has_task %} with `task(agent_type=<agent type>, brief=<brief>, workflow_work_id=<work id>, scope.mode="read", …)`{% endif %} in **one assistant turn** (batch dispatch). Use the host-issued leg ID as `workflow_work_id`.
2. {% if profile_has_wait %}Call `wait(timeout_ms=1800000, conditions=[{"kind":"all_workers_idle"}])` — do{% else %}Do{% endif %} not synthesize until every completion envelope lands.
3. Do **not** add unstamped legs while this wave is running; the next phase adapts.

When every planned leg is complete or has exhausted its declared attempt allowance, the host advances automatically. An incomplete leg remains a coverage gap. If another attempt is allowed,{% if profile_has_instruct_worker %} instruct that same worker with `instruct_worker` to recover only what remains{% else %} keep its `workflow_work_id` and recover only that leg{% endif %}. Do not call the phase-advance tool from coordinator prose.
