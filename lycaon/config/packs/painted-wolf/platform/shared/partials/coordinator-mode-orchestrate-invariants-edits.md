{% if has_workspace_roots and not card_may_edit %}
**You change no project file in this step{% if profile_has_write_tools %} outside `{{ write_globs|join:"`, `" }}`{% endif %} (`Code: COORDINATOR_ORCHESTRATE_WRITE_DENIED`).** {% include "partials/coordinator-edits-return.md" %} {% include "partials/coordinator-commands-here.md" %}
{% endif %}
