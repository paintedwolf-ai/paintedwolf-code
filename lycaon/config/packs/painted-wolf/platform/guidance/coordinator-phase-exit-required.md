[host:coordinator-phase-exit-required]

Workflow `{{ workflow_id }}` phase `{{ phase_id }}` is satisfied but still active. The coordinator must advance it; gates do not leave it automatically. {% if can_write.phase_exits_insert %}Leave it now with {% include "partials/act-leave-phase.md" %}.{% else %}You cannot leave it from here; tell the user.{% endif %} Do not inspect, mutate, dispatch, or summarize work for the next phase first.
