{% if has_workspace_roots and step_writes != "project" %}
**You edit no project file yourself in this step{% if step_writes == "named" %} outside `{{ write_globs|join:"`, `" }}`{% endif %} (`Code: COORDINATOR_ORCHESTRATE_WRITE_DENIED`).** {% include "partials/coordinator-edits-return.md" %}{% if not surface_card_label %} {% include "partials/coordinator-commands-here.md" %}{% endif %}
{% endif %}
