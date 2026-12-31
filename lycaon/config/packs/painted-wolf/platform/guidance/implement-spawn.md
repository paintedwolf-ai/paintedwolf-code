<!-- lycaon-implement-spawn:v1 -->
## Spawn roster

{% if root_count == 0 %}
No project folder is attached, so workers that need project files are off this roster. Attach a folder to use them.
{% elif repo_known_empty %}
Board reports **`Repo: empty · no files yet · skip read scouts`** — project-tree survey workers are off this roster (`REPO_EMPTY_READ_ONLY_WORKER`). {% if execution_mode == "investigate" %}{% if profile_has_command %}Use `command` for file, HTTP, and process operations.{% else %}Use native file and HTTP tools for operations they represent.{% endif %} {% endif %}Pick routine defaults the user left unspecified.
{% else %}
Worker dispatch allowlist ({{ surface_id }}); else `DISALLOWED_AGENT`.
{% endif %}

{% for a in spawn_agents %}
- **`{{ a.id }}`** — {{ a.description }}{% if a.surface_variable %} ({% if a.can_edit %}edits inline{% else %}routes product writes via workers{% endif %}{% if a.can_command %}; runs commands{% endif %} on this surface){% else %}{% if a.can_command %} (command{% else %} (no command{% endif %}{% if not a.reads_project %}; cannot read project files{% endif %}){% endif %}{% if a.check_ins %}
  Reaches you with {% for check_in in a.check_ins %}{% include "partials/coordinator-reach-tool.md" %}{% if not forloop.Last %}, {% endif %}{% endfor %}.{% endif %}
{% endfor %}

**Excluded:** {% for a in excluded_disclosures %}`{{ a.id }}`{% if not forloop.Last %}, {% endif %}{% endfor %}

**Pool:** **{{ max_in_flight }}** in-flight; excess tasks reject with `COORDINATOR_WORKER_IN_FLIGHT`. A worker runs until it delivers, asks or is stopped; you hear when a round runs long or goes quiet.{% if can_command_verify %} **Verify:** end a check with `| verify` in `command`.{% endif %}
