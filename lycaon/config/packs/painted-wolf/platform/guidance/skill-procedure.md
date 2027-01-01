### Procedure: {{ skill_name }}

The host matched this skill to the words of the request above{% if trigger_tool %} and the first call of `{{ trigger_tool }}`{% endif %}; nobody has checked that it fits. If it fits the task, follow it within host policy and the user's scope. Otherwise work without it.{% if skill_resources %} Supporting files, each a `resource` of `{{ skill_name }}`: {{ skill_resources|join:", " }}.{% endif %}

{{ skill_body }}
