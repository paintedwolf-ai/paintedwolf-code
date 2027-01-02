[host:coordinator-phase-exit-required]

Workflow `{{ workflow_id }}` phase `{{ phase_id }}` is satisfied but still active. Gates do not leave it by themselves: leave it now. {% include "partials/act-leave-phase.md" %}

Do not inspect, mutate, dispatch, or summarize work for the next phase first.
