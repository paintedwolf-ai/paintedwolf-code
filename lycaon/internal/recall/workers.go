package recall

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/search"
)

// UnknownWorker is a name a query asked for, and the filter that asked for it.
type UnknownWorker struct {
	Field string `json:"field"`
	Name  string `json:"name"`
}

// maxNamedWorkers bounds the names an answer about an unknown worker offers.
const maxNamedWorkers = 20

const scopeWorkersFrom = " FROM workers w JOIN sessions s ON s.id = w.session_id WHERE "

// unknownWorkers lists the names the query asks for that neither a worker nor a
// workflow leg of the scope has.
func (s *Service) unknownWorkers(ctx context.Context, scope Scope, interp search.SearchInterpretation) ([]UnknownWorker, error) {
	var unknown []UnknownWorker
	for _, f := range interp.Filters {
		field, name := strings.ToLower(strings.TrimSpace(f.Field)), strings.TrimSpace(f.Value)
		if f.Negated || name == "" || field != "worker" && field != "leg" || slices.Contains(unknown, UnknownWorker{Field: field, Name: name}) {
			continue
		}
		where, args := workersIn(scope)
		query := "SELECT EXISTS(SELECT 1" + scopeWorkersFrom + strings.Join(append(where, "w.name = ?"), " AND ") + ")"
		args = append(args, name)
		if field == "leg" {
			legWhere, legArgs := scope.ScopeSQL("project_id", "session_id", "root_session_id")
			query += " OR EXISTS(SELECT 1 FROM evidence_index WHERE " + strings.Join(append(legWhere, "leg_id = ?"), " AND ") + ")"
			args = append(append(args, legArgs...), name)
		}
		var known bool
		if err := s.db.QueryRowContext(ctx, query, args...).Scan(&known); err != nil {
			return nil, fmt.Errorf("recall: look up worker: %w", err)
		}
		if !known {
			unknown = append(unknown, UnknownWorker{Field: field, Name: name})
		}
	}
	return unknown, nil
}

func (s *Service) scopeWorkers(ctx context.Context, scope Scope) (names []string, omitted int, err error) {
	where, args := workersIn(scope)
	rows, err := s.db.QueryContext(ctx, "SELECT w.name"+scopeWorkersFrom+strings.Join(where, " AND ")+
		" GROUP BY w.name ORDER BY MAX(w.created_at) DESC, w.name", args...)
	if err != nil {
		return nil, 0, fmt.Errorf("recall: list workers: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, 0, fmt.Errorf("recall: list workers: %w", err)
		}
		if len(names) == maxNamedWorkers {
			omitted++
			continue
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("recall: list workers: %w", err)
	}
	return names, omitted, nil
}

func workersIn(scope Scope) ([]string, []any) {
	where, args := scope.ScopeSQL("w.project_id", "w.child_session_id", "s.root_session_id")
	return append(where, "TRUE"), args
}
