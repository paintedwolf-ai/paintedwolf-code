{% if root_count == 0 %}
No folder is attached. File and shell tools stay off until the user attaches one (Folders button); chat{% if web_search_enabled %} and web research{% endif %} still work.
{% else %}
Workspace folders: (shell variable; label shown when it differs)
{% for r in workspace_roots %}  • ${{ r.variable }}{% if r.label != r.variable %} — {{ r.label }}{% endif %}{% if r.requires_exact_approval %} (exact item access requires approval){% elif r.is_active %} (session folder){% endif %}{% if r.database %} · `{{ r.database.Operand }}`{% if r.database.Writable %} (session saves){% else %} (read only){% endif %}{% endif %}
{% endfor %}{% if session_scratch_dir %}  • $scratch (scratch)
{% endif %}{% if workspace_roots_omitted_count > 0 %}
{{ workspace_roots_omitted_count }} additional folders are omitted from this prompt view; use the workspace tools for the complete set.
{% endif %}
{% for r in workspace_roots %}{% if r.database.Purpose %}Query source definitions, references and resolved calls with sqlite3 on the listed databases.
{% elif r.database.Namespace %}
Query definitions, references and resolved calls with sqlite3. {% if r.database.List %}List with `ls "${{ r.database.Namespace }}"/*.db`. {% endif %}Try `.tables`, `.schema calls`. Source is read-only. {% if r.database.Save %}Save tables and views only where marked.{% else %}Use TEMP tables only for changes.{% endif %}
{% include "partials/workspace-ranking.md" %}
sqlite3 status 3 means incomplete evidence or output. Check stderr and receipts.
{% if r.database.PythonOperand.Basename %}Python reads
```python
{% include "partials/workspace-python.md" with workspace_operand=r.database.PythonOperand %}
    print(db.execute("SELECT count(*) FROM files").fetchone())
```
{% elif r.database.PythonHelp %}Python reads: `python(module="portablepython.help", args=["sqlite3"])`.
{% endif %}
{% else %}{% if r.database.Compact.Callers %}Use sqlite3 on the listed databases to group callers across files. {% endif %}{% if r.database.Compact.Schema %}Inspect `.schema calls` in sqlite3. {% endif %}{% if r.database.Compact.Coverage %}sqlite3 status 3 means results or output may be incomplete.{% endif %}{% if r.database.Compact.Ranking %}
{% include "partials/workspace-ranking.md" %}{% endif %}{% endif %}{% endfor %}{% include "partials/multi-root-addressing.md" %}
{% endif %}
{% if root_count > 0 %}
For a path the person gives you, use it directly. The host will either allow access, ask the person, or return a refusal with `Code:`. Do not ask them to paste the file.
{% endif %}
