{% if root_count == 0 %}
No folder is attached. Until the user attaches one (Folders button), you can't use files or run programs.{% if records_database %} `command` only reaches the session records.{% endif %} Chat{% if web_search_enabled %} and web research{% endif %} still work.
{% else %}
Workspace folders
{% include "partials/workspace-folders.md" with folders=workspace_roots %}{% if session_scratch_dir %}  • $scratch (scratch){% if python_scratch %} · Python `os.environ[{{ python_scratch }}]`{% endif %}
{% endif %}{% if workspace_roots_omitted_count > 0 %}
Additional folders omitted from this prompt view: {{ workspace_roots_omitted_count }}; use the workspace tools for the complete set.
{% endif %}
{% include "partials/multi-root-addressing.md" %}
{% endif %}
{% if records_database %}
Session records
  • On {% for subject in records_database.Subjects %}{% if not forloop.First %}{% if forloop.Last %} and {% else %}, {% endif %}{% endif %}{{ subject }}{% endfor %}
    {% include "partials/database-operand.md" with database=records_database %}
{% elif records_unreadable %}
Session records
  • The host could not open the session records for this message.
{% endif %}
{% if has_file_tools %}
Use supplied paths directly. The host allows, requests approval or refuses with `Code:`. Don’t request pasted files.
{% endif %}
