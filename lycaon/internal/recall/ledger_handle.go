package recall

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/search"
)

// ledgerHandleHits resolves exact handle: queries against evidence_records for
// evidence kinds that the catalog declares no tool produces (so they have no
// transcript tool-result row) and that carry a preserved body blob.
func (s *Service) ledgerHandleHits(ctx context.Context, scope Scope, interp search.SearchInterpretation, limit int) ([]search.Hit, bool, error) {
	if len(interp.FTSTerms) > 0 || len(interp.Filters) == 0 {
		return nil, false, nil
	}
	allowedKinds := evidence.ActiveBinding().NonToolKinds()
	if len(allowedKinds) == 0 {
		return nil, false, nil
	}
	allowedSet := make(map[string]struct{}, len(allowedKinds))
	for _, k := range allowedKinds {
		allowedSet[k] = struct{}{}
	}

	var handles []string
	var requestedKinds []string
	for _, f := range interp.Filters {
		if f.Negated {
			return nil, false, nil
		}
		switch strings.ToLower(strings.TrimSpace(f.Field)) {
		case "handle":
			if v := strings.TrimSpace(f.Value); v != "" {
				handles = append(handles, v)
			}
		case "kind":
			if v := strings.TrimSpace(f.Value); v != "" {
				requestedKinds = append(requestedKinds, v)
			}
		default:
			return nil, false, nil
		}
	}
	if len(handles) == 0 {
		return nil, false, nil
	}

	kinds := allowedKinds
	if len(requestedKinds) > 0 {
		kinds = kinds[:0:0]
		for _, k := range requestedKinds {
			if _, ok := allowedSet[k]; ok {
				kinds = append(kinds, k)
			}
		}
		if len(kinds) == 0 {
			return nil, false, nil
		}
	}

	where := []string{"COALESCE(er.content_blob_sha256, '') != ''"}
	var args []any
	where = append(where, "er.handle IN ("+sqlPlaceholders(len(handles))+")")
	for _, h := range handles {
		args = append(args, h)
	}
	where = append(where, "er.kind IN ("+sqlPlaceholders(len(kinds))+")")
	for _, k := range kinds {
		args = append(args, k)
	}
	scopeWhere, scopeArgs := scope.ScopeSQL("er.project_id", "er.session_id", "sess.root_session_id")
	where = append(where, scopeWhere...)
	args = append(args, scopeArgs...)
	args = append(args, limit+1)

	query := `SELECT er.session_id, er.handle, er.kind, COALESCE(er.path, ''), COALESCE(er.url, '')
		FROM evidence_records er
		JOIN sessions sess ON sess.id = er.session_id
		WHERE ` + strings.Join(where, " AND ") + `
		ORDER BY er.ordinal ASC, er.handle ASC
		LIMIT ?`
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = rows.Close() }()

	var out []search.Hit
	for rows.Next() {
		var sessionID, handle, kind, path, rawURL string
		if err := rows.Scan(&sessionID, &handle, &kind, &path, &rawURL); err != nil {
			return nil, false, err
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
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	truncated := len(out) > limit
	if truncated {
		out = out[:limit]
	}
	return out, truncated, nil
}

func sqlPlaceholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?, ", n), ", ")
}
