package recall

import "strings"

// Scope is the resolved reach of one call.
type Scope struct {
	// Sessions bounds rows to exact sessions. Empty means no predicate.
	Sessions []string
	// RootSession bounds rows to one session tree by its stamped root.
	RootSession string
	// ProjectID narrows to one project. Empty means every attached project.
	ProjectID string
}

// ScopeSQL returns the SQL WHERE predicates and bind arguments bounding a query
// to s, using the caller's column names for project_id, session_id, and root_session_id.
func (s Scope) ScopeSQL(projectCol, sessionCol, rootCol string) ([]string, []any) {
	var where []string
	var args []any
	if project := strings.TrimSpace(s.ProjectID); project != "" {
		where = append(where, projectCol+" = ?")
		args = append(args, project)
	}
	if len(s.Sessions) > 0 {
		where = append(where, sessionCol+" IN ("+sqlPlaceholders(len(s.Sessions))+")")
		for _, id := range s.Sessions {
			args = append(args, id)
		}
	}
	if root := strings.TrimSpace(s.RootSession); root != "" {
		where = append(where, rootCol+" = ?")
		args = append(args, root)
	}
	return where, args
}

func sqlPlaceholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?, ", n), ", ")
}
