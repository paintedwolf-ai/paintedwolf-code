{% if root_count == 0 %}
No folder is attached. File and shell tools stay off until the user attaches one (Folders button); chat{% if web_search_enabled %} and web research{% endif %} still work.
{% else %}
Workspace folders: (shell variable; label shown when it differs)
{% for r in workspace_roots %}  • ${{ r.variable }}{% if r.label != r.variable %} — {{ r.label }}{% endif %}{% if r.requires_exact_approval %} (exact item access requires approval){% elif r.is_active %} (session folder){% endif %}{% if r.database %} · `{{ r.database.Operand }}`{% if r.database.Writable %} (session saves){% else %} (read only){% endif %}{% endif %}
{% endfor %}{% if session_scratch_dir %}  • $scratch (scratch)
{% endif %}{% if workspace_roots_omitted_count > 0 %}
{{ workspace_roots_omitted_count }} additional folders are omitted from this prompt view; use the workspace tools for the complete set.
{% endif %}
{% for r in workspace_roots %}{% if r.database_purpose %}Query source definitions, references and resolved calls with sqlite3 on the listed databases.
{% elif r.database_namespace %}
Use sqlite3 on the listed databases to query source definitions, references and resolved calls. {% if r.database_list %}List with `ls "${{ r.database_namespace }}"/*.db`. {% endif %}Explore `.tables` and `.schema calls`. Source tables are read-only. {% if r.database_save %}Only marked databases can save session tables and views.{% else %}Read saved data and use TEMP tables. You cannot save changes.{% endif %}
To find functions called from the most files, use
{% if not r.database_example %}the first listed database with {% endif %}`{% if r.database_example %}sqlite3 {{ r.database.Operand }} '{% endif %}SELECT callee, count(DISTINCT path) AS files FROM calls GROUP BY callee_id, callee ORDER BY files DESC, callee, callee_id LIMIT 10{% if r.database_example %}'{% endif %}`
Exit 3 means incomplete evidence or output. Check stderr and commit receipts.
{% if r.database_python %}Python reads use `import workspace`, then `{% include "partials/workspace-python.md" with workspace_variable=r.database_python %}`. See `portablepython.help workspace`.{% endif %}
{% endif %}{% endfor %}{% include "partials/multi-root-addressing.md" %}
{% endif %}
{% if root_count > 0 %}
For a path the person gives you, use it directly. The host will either allow access, ask the person, or return a refusal with `Code:`. Do not ask them to paste the file.
{% endif %}
