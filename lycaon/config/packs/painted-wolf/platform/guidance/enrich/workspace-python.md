Workspace databases follow the current source view. Reads and parameterized queries are allowed. TEMP tables last for one connection. Incomplete evidence raises workspace.PartialResultError.

import workspace
print(workspace.roots())
{% include "partials/workspace-python.md" %}
    for path,line in db.execute("SELECT path,line FROM calls WHERE callee = ? ORDER BY path,line", ("parse",)):
        print(path,line)
