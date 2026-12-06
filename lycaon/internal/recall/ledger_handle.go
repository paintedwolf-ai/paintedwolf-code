package recall

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/search"
)

// ledgerHandleHits resolves exact handle: queries against evidence_records when
// the observation was delivered outside a transcript tool-result row (for
// example a watch_match receipt from a request block or wake turn) and carries
// a preserved body blob.
func (s *Service) ledgerHandleHits(ctx context.Context, scope Scope, interp search.SearchInterpretation, limit int) ([]search.Hit, error) {
	if len(interp.FTSTerms) > 0 || len(interp.Filters) == 0 {
		return nil, nil
	}
	var handles []string
	var kinds []string
	for _, f := range interp.Filters {
		if f.Negated {
			return nil, nil
		}
		switch strings.ToLower(strings.TrimSpace(f.Field)) {
		case "handle":
			if v := strings.TrimSpace(f.Value); v != "" {
				handles = append(handles, v)
			}
		case "kind":
			if v := strings.TrimSpace(f.Value); v != "" {
				kinds = append(kinds, v)
			}
		default:
			return nil, nil
		}
	}
	if len(handles) == 0 {
		return nil, nil
	}

	where := []string{"COALESCE(er.content_blob_sha256, '') != ''"}
	var args []any
	where = append(where, "er.handle IN ("+sqlPlaceholders(len(handles))+")")
	for _, h := range handles {
		args = append(args, h)
	}
	if len(kinds) > 0 {
		where = append(where, "er.kind IN ("+sqlPlaceholders(len(kinds))+")")
		for _, k := range kinds {
			args = append(args, k)
		}
	}
	if project := strings.TrimSpace(scope.ProjectID); project != "" {
		where = append(where, "er.project_id = ?")
		args = append(args, project)
	}
	if len(scope.Sessions) > 0 {
		where = append(where, "er.session_id IN ("+sqlPlaceholders(len(scope.Sessions))+")")
		for _, id := range scope.Sessions {
			args = append(args, id)
		}
	}
	if root := strings.TrimSpace(scope.RootSession); root != "" {
		where = append(where, "(sess.id = ? OR sess.parent_session_id = ?)")
		args = append(args, root, root)
	}
	args = append(args, limit)

	query := `SELECT er.session_id, er.handle, er.kind, COALESCE(er.path, ''), COALESCE(er.url, '')
		FROM evidence_records er
		JOIN sessions sess ON sess.id = er.session_id
		WHERE ` + strings.Join(where, " AND ") + `
		ORDER BY er.ordinal ASC, er.handle ASC
		LIMIT ?`
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []search.Hit
	for rows.Next() {
		var sessionID, handle, kind, path, rawURL string
		if err := rows.Scan(&sessionID, &handle, &kind, &path, &rawURL); err != nil {
			return nil, err
		}
		out = append(out, search.Hit{
			ID:        "evidence:" + sessionID + ":" + handle,
			SessionID: sessionID,
			Handle:    handle,
			Kind:      kind,
			HitKind:   kind,
			Path:      path,
			URL:       rawURL,
			Source:    search.SourceTool,
		})
	}
	return out, rows.Err()
}

func sqlPlaceholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?, ", n), ", ")
}
