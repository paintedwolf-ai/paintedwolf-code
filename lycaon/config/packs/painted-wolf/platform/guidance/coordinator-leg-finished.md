Leg finished — review envelope and host digest; chain the next worker per policy.{% if progress_closure_armed %} This finish latched progress with **{{ progress_open_items }}** row(s) open: {% if profile_has_update_progress %}acknowledge settled result handles with `update_progress(acknowledge_results=[…])` (updating closed row states as warranted){% else %}reconcile progress{% endif %} before that dispatch, or it returns `Code: PROGRESS_RECONCILIATION_REQUIRED`.{% endif %}
{% if worker_digest %}
{{ worker_digest }}
{% endif %}
{% if session_records %}A detail the envelope omitted is still on record. `sqlite3 -readonly {{ session_records }} "SELECT handle_id, session_id, tool, path, snippet FROM observations{% if leg_id %} WHERE leg_id = '{{ leg_id }}'{% endif %} ORDER BY created_at DESC LIMIT 50"` lists what {% if leg_id %}the leg{% else %}this session and its workers{% endif %} observed, and `observation_lines` holds the full lines by `handle_id` — do not re-dispatch to see it again.
{% elif profile_has_recall %}A detail the envelope omitted is still on record: `recall(query="{% if leg_id %}leg:{{ leg_id }} {% endif %}<term>")` returns what the leg observed — do not re-dispatch to see it again.
{% endif %}{% if advance_when_gate_met == "coordinator" %}Call `workflow_advance` when phase gates pass and you are ready to leave.
{% else %}The host advances this phase.{% endif %}
No implementation paste in coordinator prose.{% if completed_ago %} · {{ completed_ago }}{% endif %}
