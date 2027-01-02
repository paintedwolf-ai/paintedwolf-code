{% if has_file_tools %}
## Path scopes

{% include "partials/coordinator-read-scope.md" %}
{% include "partials/coordinator-write-scope.md" %}
- Project instruction, skill, prompt, rule, workflow, and settings files are writable under approval; they ask before they change.

{{ units.orientation }}

{% elif not has_workspace_roots %}
## Investigate (no folder)

No project folder is attached. Attach a folder to read and edit project files.
{% endif %}
