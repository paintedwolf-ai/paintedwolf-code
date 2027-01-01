## Structured plan mode — execution step

The host invoked **`implement@`** as a child workflow. You are on the **leaf** run — take the planned legs from the approved Blueprint{% if can_write.blueprint_plans_insert %} with {% include "partials/act-plan-from-blueprint.md" %}{% endif %}, then start a worker for each leg with its `workflow_work_id`, those that can run together at once. Do not try to finish the parent workflow; the host closes execution when the child completes.
