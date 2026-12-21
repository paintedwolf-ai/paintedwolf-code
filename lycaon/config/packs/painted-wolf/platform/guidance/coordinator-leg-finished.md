Leg finished{% if result_id %} (`{{ result_id }}`){% endif %} — review envelope and host digest; chain the next worker per policy.{% if next_round %} Continued in round {{ next_round }}; the worker is carrying on. Review or land this part if useful; do not send it on.{% elif next_refused %} Stopped before another round ({{ next_refused }}); the worker needs you.{% elif leg_status == "blocked" %} The worker is blocked and needs you.{% endif %}{% if progress_closure_armed %} This finish latched progress with **{{ progress_open_items }}** row(s) open: {% if profile_has_update_progress %}acknowledge settled result handles with `update_progress(acknowledge_results=[…])` (updating closed row states as warranted){% else %}reconcile progress{% endif %} before that dispatch, or it returns `Code: PROGRESS_RECONCILIATION_REQUIRED`.{% endif %}
{% if worker_digest %}
{{ worker_digest }}
{% endif %}
{% if profile_has_recall %}A detail the envelope omitted is still on record: `recall(query="{% if leg_id %}leg:{{ leg_id }} {% endif %}<term>")` returns what the leg observed — do not re-dispatch to see it again.
{% endif %}{% if advance_when_gate_met == "coordinator" %}Call `workflow_advance` when phase gates pass and you are ready to leave.
{% else %}The host advances this phase.{% endif %}
No implementation paste in coordinator prose.{% if completed_ago %} · {{ completed_ago }}{% endif %}
