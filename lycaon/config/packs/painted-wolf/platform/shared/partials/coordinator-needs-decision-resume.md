### Answering a worker's question

When a worker is **`asking`** on the roster, or its result envelope's state is **`needs_decision`**, read the structured decision first — `decision_request_json` on the envelope, or `last_worker_decision_request` in the host guidance block that reported it.

{% include "partials/coordinator-boundary-escalation.md" %}

When the coordinator is responsible for the choice: answer on the **same turn**{% if can_write.decision_answers_insert %} with the statement that comes with the question; the answer is an option's number or text, or your own words{% endif %}, then continue any independent coordination.{% if profile_has_wait %} Start a new **`wait`** with a condition that this worker's result satisfies (for example `wait(conditions=[{kind: "next_worker_done", handles: ["<the asking worker's name>"]}])`) when the next action needs its result; keep dependent work blocked until it delivers.{% endif %}
