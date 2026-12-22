{% if root_count == 0 %}
No folder is attached. File and shell tools stay off until the user attaches one (Folders button); chat{% if web_search_enabled %} and web research{% endif %} still work.
{% else %}
Workspace folders
{% include "partials/workspace-folders.md" with folders=workspace_roots %}{% if session_scratch_dir %}  • $scratch (scratch)
{% endif %}{% if workspace_roots_omitted_count > 0 %}
{{ workspace_roots_omitted_count }} additional folders are omitted from this prompt view; use the workspace tools for the complete set.
{% endif %}
{% for r in workspace_roots %}{% if r.database.Purpose %}Query source definitions, references and resolved calls with sqlite3 on the listed databases. {% include "partials/workspace-unresolved.md" %}
{% elif r.database.Namespace %}
Query definitions, references and resolved calls in session databases with sqlite3. {% if r.database.List %}List with `ls "${{ r.database.Namespace }}"/*.db`. {% endif %}Try `.tables`, `.schema calls`. Source tables are read-only. {% if r.database.Save %}Save lasting tables in session databases marked (session saves); TEMP tables are not saved.{% else %}TEMP tables are not saved.{% endif %}{% if r.database.Writable and r.database.Example %} Save a table with `sqlite3 {{ r.database.Operand }} "CREATE TABLE IF NOT EXISTS session_notes(item TEXT)"`.{% endif %}
{% include "partials/workspace-ranking.md" %}
sqlite3 status 3 means incomplete evidence or output. Check stderr and receipts. {% include "partials/workspace-unresolved.md" %}
{% if r.database.PythonOperand.Basename %}In Python{% if r.database.PythonSave %}, `commit()` stages changes and publishes them when the program finishes cleanly; an open transaction at exit is discarded, and a conflict, invalid plan, or refused protected copy publishes nothing{% endif %}:
```python
{% include "partials/workspace-python.md" with workspace_operand=r.database.PythonOperand %}
    print(db.execute("SELECT count(*) FROM files").fetchone())
```
{% if r.database.Writable %}```python
{% include "partials/workspace-python.md" with workspace_operand=r.database.PythonOperand %}
    db.execute("CREATE TABLE IF NOT EXISTS session_notes(item TEXT)")
    db.execute("INSERT INTO session_notes(item) VALUES (?)", ("note",))
    db.commit()
```
{% endif %}{% elif r.database.PythonHelp %}In Python{% if r.database.PythonSave %}, `commit()` stages changes and publishes them when the program finishes cleanly; an open transaction at exit is discarded, and a conflict, invalid plan, or refused protected copy publishes nothing{% endif %}: `python(module="portablepython.help", args=["sqlite3"])`.
{% endif %}
{% else %}{% if r.database.Compact.Callers %}Use sqlite3 on the listed databases to group callers across files. {% endif %}{% if r.database.Compact.Schema %}Inspect `.schema calls` in sqlite3. {% endif %}{% if r.database.Compact.Coverage %}sqlite3 status 3 means results or output may be incomplete. {% include "partials/workspace-unresolved.md" %}{% endif %}{% if r.database.Compact.Ranking %}
{% include "partials/workspace-ranking.md" %}{% endif %}{% endif %}{% endfor %}
{% include "partials/multi-root-addressing.md" %}
{% endif %}
{% if root_count > 0 %}
Use supplied paths directly. The host allows, requests approval or refuses with `Code:`. Don’t request pasted files.
{% endif %}
