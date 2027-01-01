{% if has_workspace_roots %}
**You change no project file in this step{% if profile_command_mutation %} outside `{{ write_globs|join:"`, `" }}`{% endif %} (`Code: COORDINATOR_ORCHESTRATE_WRITE_DENIED`).** {% if direct_work_returns %}You edit again when no worker is running and every result with changes is landed, rejected or shelved.{% else %}In this session workers make the changes.{% endif %}{% if profile_command_external_exec %} Commands here check results.{% elif profile_has_command %} Commands here only read.{% endif %}
{% endif %}
