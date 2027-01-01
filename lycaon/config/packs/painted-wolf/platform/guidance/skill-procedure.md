### Procedure: {{ skill_name }}

The host selected this skill for the request above{% if trigger_tool %} when `{{ trigger_tool }}` was first called{% endif %}. Use its procedure within host policy and the user's scope.{% if skill_resources %} Supporting files, each a `resource` of `{{ skill_name }}`: {{ skill_resources|join:", " }}.{% endif %}

{{ skill_body }}
