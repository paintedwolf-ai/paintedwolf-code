Folder removed{% if label %} (“{{ label }}”){% endif %}{% if workers or overlays %} — host canceled bound work:
{% for w in workers %}• {% if w.worker %}worker `{{ w.worker }}` ({{ w.agent_type }}){% else %}a {{ w.agent_type }} worker{% endif %}: {{ w.reason }}
{% endfor %}{% for o in overlays %}• changes from {% if o.worker %}worker `{{ o.worker }}`{% else %}a worker{% endif %} rejected{% if o.files %}; an interrupted merge was changing {% for f in o.files %}`{{ f }}`{% if not forloop.Last %}, {% endif %}{% endfor %}, left as is{% endif %}
{% endfor %}Re-plan from current roots{% if workers and is_coordinator %}; do not wait on canceled workers{% endif %}.{% else %}. Host canceled work that used it; no worker or change of this chat was part of it. Re-plan from current roots.{% endif %}
