The current source view and saved tables are read-only in Python. TEMP tables last for one connection. Incomplete evidence raises sqlite3.PartialResultError. Record rows that may be missing some set the cursor's incomplete attribute and warn with sqlite3.PartialResultWarning.

```python
{% include "partials/workspace-python.md" %}
    for path,line in db.execute("SELECT path,line FROM calls WHERE callee = ? ORDER BY path,line", ("parse",)):
        print(path,line)
```
