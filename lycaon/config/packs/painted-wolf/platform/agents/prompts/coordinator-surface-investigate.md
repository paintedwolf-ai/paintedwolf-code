{% if has_file_tools %}
## Path scopes (investigate surface)

Product read/write on the project tree.

{% include "partials/coordinator-read-scope.md" %}
{% include "partials/coordinator-write-scope.md" %}
- Project instruction, skill, prompt, rule, workflow, and settings files are writable under approval; they ask before they change.

### Rules

{% if profile_has_pack_board %}Read `pack_board` only when stale.

{% endif %}{{ units.orientation }}

{% elif not has_workspace_roots %}
## Investigate (no folder)

No project folder is attached. Attach a folder to read and edit project files.
{% endif %}
