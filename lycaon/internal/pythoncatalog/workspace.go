package pythoncatalog

import "strconv"

// WorkspaceExample uses an authorized root variable supplied at delivery.
// It belongs to host capabilities rather than the Python package inventory.
func WorkspaceExample(variable string) string {
	return "Workspace databases follow the current source view. Reads and parameterized queries are allowed. TEMP tables last for one connection. Incomplete evidence raises workspace.PartialResultError.\n\nimport workspace\nprint(workspace.roots())\nwith workspace.connect(" + strconv.Quote(variable) + ") as db:\n    for path,line in db.execute(\"SELECT path,line FROM calls WHERE callee = ? ORDER BY path,line\", (\"parse\",)):\n        print(path,line)\n"
}
