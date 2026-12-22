Source tables are read-only; TEMP tables last for one connection and are not saved. Incomplete evidence raises sqlite3.PartialResultError. {% if workspace_writable %}In a writable session database, `commit()` stages changes and publishes them when the program finishes cleanly; an open transaction at exit is discarded, and a conflict, invalid plan, or refused protected copy publishes nothing.{% else %}This session database is read-only.{% endif %}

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
