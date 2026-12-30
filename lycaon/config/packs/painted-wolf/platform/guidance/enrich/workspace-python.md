Source and record tables are read-only. Incomplete source evidence raises sqlite3.PartialResultError. Gaps in record coverage set the cursor's incomplete attribute and raise a sqlite3.PartialResultWarning. {% if workspace_writable %}Commit changes to saved tables before closing the connection. The host applies committed changes after a clean program exit. Open transactions roll back.{% else %}This database is read-only here. TEMP tables last for one connection.{% endif %}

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
