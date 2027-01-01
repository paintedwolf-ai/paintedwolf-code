{% if effect == "warn" or effect == "nudge" or (effect != "block" and (category == "informational" or emit == "banner")) %}>>> Tool feedback
{{ what }}
{% else %}Rejected: {{ what }}
{% endif %}
{% if execution.not_started %}State: No command operation ran or changed files.
{% elif execution.active or execution.observed %}State: {% if execution.active %}Program is not finished. {% endif %}Operations started: {{ execution.started }}.{% if execution.has_effects %} Completed effects: {{ execution.completed }}. Uncertain effects: {{ execution.uncertain }}.{% endif %}{% if execution.unstarted_first %} Not started: `{{ execution.unstarted_first }}`{% if execution.unstarted_more %} and {{ execution.unstarted_more }} more{% endif %}.{% endif %}{% if execution.active %} Inspect its jobs before starting replacement work.{% endif %}
{% endif %}
{% if cause and cause != what %}Cause: {{ cause }}
{% endif %}
{% if why and why != cause and why != fix %}Why: {{ why }}
{% endif %}{% if fix %}Fix: {{ fix }}
{% endif %}{% if resume %}Script: {{ resume }}
{% endif %}{% if instead and instead != fix %}Next: {{ instead }}
{% endif %}Code: {{ code }}
