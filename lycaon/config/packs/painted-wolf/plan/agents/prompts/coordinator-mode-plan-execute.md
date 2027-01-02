## Structured plan mode — execution step

The host invoked **`implement@`** as a child workflow. You are on the **leaf** run — plan the legs from the approved Blueprint, then start a worker for each leg with its `workflow_work_id`, those that can run together at once. Do not try to finish the parent workflow; the host closes execution when the child completes.{% if can_write.blueprint_plans_insert %}

{% include "partials/act-plan-from-blueprint.md" %}{% endif %}{% if can_write.workers_insert %}

{% include "partials/act-start-worker.md" with planned_work=true %}{% endif %}
