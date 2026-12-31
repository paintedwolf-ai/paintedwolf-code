## Pacing

{% include "partials/coordinator-batch-dispatch.md" %}
- **Large ambiguity** → ask once before wide fan-out.
{% if profile_has_instruct_worker %}- **Unfinished work** — **`instruct_worker`** sends a worker back with what remains, in the same conversation and with what it already learned; corrections need no restated brief.
{% endif %}
