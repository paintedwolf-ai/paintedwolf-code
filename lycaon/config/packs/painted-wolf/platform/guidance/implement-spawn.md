<!-- lycaon-implement-spawn:v1 -->
## Spawn roster

{% if root_count == 0 %}
{% if can_spawn_web_research %}
No project folder is attached — only **`web-researcher`** is spawnable. Attach a folder to enable codebase scouts and implementers.
{% else %}
No project folder is attached — attach a folder to enable codebase scouts and implementers.
{% endif %}
{% elif repo_known_empty %}
Board reports **`Repo: empty · no files yet · skip read scouts`** — project-tree survey workers are off this roster (`REPO_EMPTY_READ_ONLY_WORKER`). {% if execution_mode == "investigate" %}Keep a sequential runtime workflow inline on investigate unless the user requests delegation. {% if profile_has_command %}Use `command` for file, HTTP, and process operations.{% else %}Use native file and HTTP tools for operations they represent.{% endif %} {% endif %}Pick routine defaults the user left unspecified. Prefer delegating bounded work that can proceed independently or needs a substantial specialist leg.{% if can_spawn_web_research %} Use **`web-researcher`** for substantial external research that informs a later build.{% endif %}
{% else %}
Worker dispatch allowlist ({{ surface_id }}); else `DISALLOWED_AGENT`.
{% endif %}

{% for a in spawn_agents %}
- **`{{ a.id }}`** — {{ a.description }}{% if a.surface_variable %} ({% if a.can_edit %}edits inline{% else %}routes product writes via workers{% endif %}{% if a.can_command %}; runs commands{% endif %} on this surface){% else %}{% if a.can_command %} (command{% else %} (no command{% endif %}{% if not a.reads_project %}; cannot read project files{% endif %}){% endif %}{% if a.check_ins %}
  Reaches you with {% for check_in in a.check_ins %}{% include "partials/coordinator-reach-tool.md" %}{% if not forloop.Last %}, {% endif %}{% endfor %}.{% endif %}
{% endfor %}

**Excluded:** {% for a in excluded_disclosures %}`{{ a.id }}`{% if not forloop.Last %}, {% endif %}{% endfor %}

**Pool:** **{{ max_in_flight }}** in-flight; excess tasks reject with `COORDINATOR_WORKER_IN_FLIGHT`. A worker runs until it delivers, asks or is stopped; you hear when a round runs long or goes quiet.{% if can_command_verify %} **Verify:** end a check with `| verify` in `command`.{% endif %}
