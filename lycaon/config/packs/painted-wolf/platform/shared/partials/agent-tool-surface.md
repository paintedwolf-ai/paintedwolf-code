## Tool schema (profile `{{ tool_profile }}`)

{{ units.conduct }}

Schemas define arguments, capabilities and limits.

{% if command_runs_programs %}
{% include "partials/command-surface.md" %}
{% endif %}

{% include "partials/requestable-tools.md" %}{% set skills_heading = "###" %}{% include "partials/agent-skills.md" %}{% if agent_host_resources %}{% include "partials/host-resources.md" %}{% endif %}{% include "partials/tool-outcomes.md" %}

{% if write_globs %}
### Allowed write paths

{% for g in write_globs %}- `{{ g }}`
{% endfor %}

On `Code: WRITE_SCOPE_DENIED`, choose a path matching a glob above.
{% endif %}

{% if profile_has_write_tools and (command_runs_programs or profile_can_request.command) %}
{% include "partials/worker-write-leg-verify.md" %}
{% endif %}
