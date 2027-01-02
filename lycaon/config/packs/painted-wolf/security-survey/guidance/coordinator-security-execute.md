Execute the stamped fan-out plan — dispatch its legs, then wait.

{% if fanout_plan %}
**Plan:**
{{ fanout_plan }}
{% endif %}
{% if obligations and obligations.scan %}
**Scans:** `{{ obligations.scan.status }}`{% if obligations.scan.findings_count %} · {{ obligations.scan.findings_count }} finding(s){% endif %}{% if obligations.scan.error %} · {{ obligations.scan.error }}{% endif %}
{% endif %}

1. Start the workers of all planned legs together, each with its `workflow_work_id`. The host supplies its stamped assignment, threat model, scan facts, agent, and scope. Preserve each falsification question; supplementary observations do not replace host facts.{% if can_write.workers_insert %}

{% include "partials/act-start-worker.md" with planned_work=true %}{% endif %}
2. {% if can_read.workers and token_await_host_condition %}Wait for all of them with {% include "partials/act-wait-workers.md" with wait_all=true %}; do{% else %}Do{% endif %} not synthesize until every completion envelope lands.{% if can_read.workers and token_await_host_condition %} A round notice about a long or quiet leg also wakes this wait;{% if can_write.workers_stop %} stop that worker only if its remaining work no longer serves its falsification question, otherwise wait again.{% else %} wait again.{% endif %}{% endif %}
3. Recover incomplete legs within the plan's attempt allowance{% if can_write.instructions_insert %} by instructing the same worker again: it keeps its leg, agent, scope and what it already found{% endif %}. Narrow the recovery to what remains; do not repeat successful legs or add new legs. Exhausted legs remain coverage gaps. Do not start a `skeptic` or `web-researcher` here. Workers must not poll or follow ambient scans. Completed scans remain usable when coverage is partial. A finished worker job may have a partial evidence report; retain valid observations and recover only remaining work.

When every planned leg succeeds or exhausts its recovery allowance, the host advances automatically. Queue idleness alone is not completion. Do not leave the phase yourself.
