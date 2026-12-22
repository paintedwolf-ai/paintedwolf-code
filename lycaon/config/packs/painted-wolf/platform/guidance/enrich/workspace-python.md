Source tables are read-only. Incomplete evidence raises sqlite3.PartialResultError. {% include "partials/workspace-python-staging.md" with python_staging_writable=workspace_writable %}

```python
{% include "partials/workspace-python.md" %}
    for path,line in db.execute("SELECT path,line FROM calls WHERE callee = ? ORDER BY path,line", ("parse",)):
        print(path,line)
```
{% if workspace_writable %}
```python
{% include "partials/workspace-python.md" %}
    db.execute("CREATE TABLE IF NOT EXISTS session_notes(item TEXT)")
    db.execute("INSERT INTO session_notes(item) VALUES (?)", ("note",))
    db.commit()
```
{% endif %}
