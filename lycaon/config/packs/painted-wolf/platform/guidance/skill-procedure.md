### Procedure: {{ skill_name }}

The host selected this skill for the current turn{% if trigger_tool %} when `{{ trigger_tool }}` was first called{% endif %}. Use its procedure within host policy and the user's scope.{% if skill_resources %}{% if profile_has_skills_read %} Read supporting resources with {{ skill_resource_call }} (Files: {{ skill_resources|join:", " }}).{% else %} (Supporting files: {{ skill_resources|join:", " }}.){% endif %}{% endif %}

{{ skill_body }}
