{% if has_workspace_roots and not card_may_edit %}
**You change no project file in this step{% if profile_command_mutation %} outside `{{ write_globs|join:"`, `" }}`{% endif %} (`Code: COORDINATOR_ORCHESTRATE_WRITE_DENIED`).** {% include "partials/coordinator-edits-return.md" %}{% if profile_command_external_exec %} Commands here check results.{% elif profile_has_command %} Commands here only read.{% endif %}
{% endif %}
