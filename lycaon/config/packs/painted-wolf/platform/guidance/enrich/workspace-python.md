Source tables are read-only. Incomplete evidence raises sqlite3.PartialResultError. Record rows that may be missing some set the cursor's incomplete attribute and warn with sqlite3.PartialResultWarning. {% if workspace_writable %}Changes to saved tables take effect together when the program exits cleanly after `commit()`. Changes left in an open transaction are discarded. Edit requests, such as rows inserted into `rename_requests`, and changes to record tables are carried out at `commit()` itself and are not undone if the program fails later.{% else %}This database is read-only here. TEMP tables last for one connection.{% endif %}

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
