{% if effect == "warn" or effect == "nudge" or (effect != "block" and (category == "informational" or emit == "banner")) %}>>> Tool feedback
{{ what }}
{% else %}Rejected: {{ what }}
{% endif %}
{% if execution.not_started %}State: No command operation ran or changed files.
{% elif execution.active or execution.observed %}State: {% if execution.active %}Program is not finished. {% endif %}Operations started: {{ execution.started }}.{% if execution.has_effects %} Completed effects: {{ execution.completed }}. Uncertain effects: {{ execution.uncertain }}.{% endif %}{% if execution.unstarted %} Not started: {% if execution.unstarted_text %}`{{ execution.unstarted_text }}`{% elif execution.unstarted_line %}line {{ execution.unstarted_line }}{% else %}the rest of the sourced or evaluated text{% endif %}{% if execution.unstarted_line and execution.unstarted_more %} and {{ execution.unstarted_more }} more{% endif %}.{% endif %}{% if execution.active %} Inspect its jobs before starting replacement work.{% endif %}
{% endif %}
{% if cause and cause != what %}Cause: {{ cause }}
{% endif %}
{% if why and why != cause and why != fix %}Why: {{ why }}
{% endif %}{% if fix %}Fix: {{ fix }}
{% endif %}{% if instead and instead != fix %}Next: {{ instead }}
{% endif %}Code: {{ code }}
