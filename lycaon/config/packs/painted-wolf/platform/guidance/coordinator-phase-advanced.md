{% if advance_held %}{% if advance_held_phase %}The host could not advance phase `{{ advance_held_phase }}` after recording its completed topology results.{% else %}The host could not advance the current phase after recording its completed topology results.{% endif %} Inspect the current workflow state and advance the phase when ready. Workflow: `{{ workflow_id }}`.{% else %}Phase advanced to `{{ current_phase }}`. Treat the current workflow block as authoritative; do not continue instructions from an earlier phase. Workflow: `{{ workflow_id }}`.{% endif %}
{% if gate_obligations %}

### Phase obligations
{% for o in gate_obligations %}- `{{ o.id }}`: {{ o.purpose }}
{% if o.required %}  Required (exact ## headings — write these titles literally):
{% for r in o.required %}  - `{{ r }}`
{% endfor %}{% endif %}{% if o.missing %}{% for m in o.missing %}  - missing: {{ m }}
{% endfor %}{% endif %}{% for s in o.satisfy %}  {{ forloop.Counter }}. {{ s }}
{% endfor %}{% endfor %}{% endif %}
