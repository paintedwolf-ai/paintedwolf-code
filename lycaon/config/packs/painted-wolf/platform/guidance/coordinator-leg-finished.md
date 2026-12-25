Leg finished — review envelope and host digest; chain the next worker per policy.{% if worker_result.earlier_rounds %} This is the latest of several finishes you had not been shown: round{% if worker_result.earlier_rounds|length > 1 %}s{% endif %} {% for round in worker_result.earlier_rounds %}{{ round }}{% if not forloop.Last %}, {% endif %}{% endfor %} finished before it.{% endif %}{% if progress_closure_armed %} This finish latched progress with **{{ progress_open_items }}** row(s) open: {% if profile_has_update_progress %}acknowledge settled result handles with `update_progress(acknowledge_results=[…])` (updating closed row states as warranted){% else %}reconcile progress{% endif %} before that dispatch, or it returns `Code: PROGRESS_RECONCILIATION_REQUIRED`.{% endif %}
{% if worker_digest %}
{{ worker_digest }}
{% endif %}
{% if profile_has_recall %}A detail the envelope omitted is still on record: `recall(query="{% if worker_result.leg_id %}leg:{{ worker_result.leg_id }} {% endif %}<term>")` returns what the leg observed — do not re-dispatch to see it again.
{% endif %}{% if advance_when_gate_met == "coordinator" %}Call `workflow_advance` when phase gates pass and you are ready to leave.
{% else %}The host advances this phase.{% endif %}
No implementation paste in coordinator prose.{% if completed_ago %} · {{ completed_ago }}{% endif %}
