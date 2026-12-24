{% if root_count == 0 %}
No folder is attached. File and shell tools stay off until the user attaches one (Folders button); chat{% if web_search_enabled %} and web research{% endif %} still work.
{% else %}
Workspace folders
{% include "partials/workspace-folders.md" with folders=workspace_roots %}{% if session_scratch_dir %}  • $scratch (scratch)
{% endif %}{% if workspace_roots_omitted_count > 0 %}
{{ workspace_roots_omitted_count }} additional folders are omitted from this prompt view; use the workspace tools for the complete set.
{% endif %}
{% include "partials/multi-root-addressing.md" %}
{% endif %}
{% if records_database %}
Session records
  • This session's {% for subject in records_database.Subjects %}{% if not forloop.First %}{% if forloop.Last %} and {% else %}, {% endif %}{% endif %}{{ subject }}{% endfor %}
    {% include "partials/database-operand.md" with database=records_database %}
{% elif record_rules_unreadable %}
Session records
  • Not available now: the rules for reading them could not be loaded.
{% endif %}
{% if databases %}
{% include "partials/database-standing.md" %}
{% endif %}
{% if root_count > 0 %}
Use supplied paths directly. The host allows, requests approval or refuses with `Code:`. Don’t request pasted files.
{% endif %}
