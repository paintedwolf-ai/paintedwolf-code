<!-- lycaon-implement-spawn:v1 -->
## Spawn roster

{% if root_count == 0 %}
No project folder is attached, so workers that need project files are off this roster. Attach a folder to use them.
{% elif repo_known_empty %}
The project has no files yet, so workers that only read project files are off this roster (`REPO_EMPTY_READ_ONLY_WORKER`). {% if execution_mode == "investigate" %}{% if profile_has_command %}Use `command` for file, HTTP, and process operations.{% else %}Use native file and HTTP tools for operations they represent.{% endif %} {% endif %}Pick routine defaults the user left unspecified.
{% else %}
Worker dispatch allowlist ({{ surface_id }}); else `DISALLOWED_AGENT`.
{% endif %}

{% for a in spawn_agents %}
- **`{{ a.id }}`** — {{ a.description }} ({% if a.surface_variable %}{% if a.can_edit %}edits inline{% else %}routes product writes via workers{% endif %}{% if a.can_command %}; {% endif %}{% endif %}{% if a.runs_programs %}runs installed programs{% elif a.can_command %}runs built-in programs only{% if not a.clones %}: cannot {% if not a.downloads %}download files or {% endif %}clone a repository{% elif not a.downloads %}: cannot download files{% endif %}{% elif not a.surface_variable %}no command{% endif %}{% if a.surface_variable %} on this surface{% elif not a.reads_project %}; cannot read project files{% endif %})
{% endfor %}
{% if reach_groups %}
Workers reach you with:
{% for group in reach_groups %}- {% for id in group.agent_ids %}**`{{ id }}`**{% if not forloop.Last %}, {% endif %}{% endfor %}
  {% for check_in in group.check_ins %}{% include "partials/coordinator-reach-tool.md" %}{% if not forloop.Last %}, {% endif %}{% endfor %}
{% endfor %}{% endif %}

{% if program_agent_ids %}Workers that run installed programs, such as a compiler, a package manager or the project's test runner: `{{ program_agent_ids|join:"`, `" }}`.{% elif profile_command_external_exec %}No worker here runs installed programs, such as a compiler, a package manager or the project's test runner. Run them yourself with `command`.{% else %}Installed programs, such as a compiler, a package manager or the project's test runner, cannot be run now: no worker here runs them, and neither can you.{% endif %}

{% if session_scratch_dir %}In a brief, an instruction or an answer, `$scratch` and `$output` mean the worker's own folders. Yours are closed to it. When you start a worker, name files or folders of your `$scratch` in `files`, and it gets its own copies as `$scratch/<name>`. Copies come only with the start: for a running worker, start another one. Reviewers get none. What you need back comes in the result.

{% endif %}**Excluded:** {% for a in excluded_disclosures %}`{{ a.id }}`{% if not forloop.Last %}, {% endif %}{% endfor %}

**Pool:** **{{ max_in_flight }}** in-flight; excess tasks reject with `COORDINATOR_WORKER_IN_FLIGHT`. A worker runs until it delivers, asks or is stopped; you hear when a round runs long or goes quiet.
