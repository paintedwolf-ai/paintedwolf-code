package editordoc

import (
	"context"
	"database/sql"
	"fmt"
)

// DocumentRevisions returns the present revision of each of the project's
// documents by its ID.
func (s *Service) DocumentRevisions(ctx context.Context, projectID string) (map[string]int64, error) {
	rows, err := s.store.db.QueryContext(ctx, `SELECT id, revision FROM editor_documents WHERE project_id=?`, projectID)
	if err != nil {
		return nil, fmt.Errorf("list document revisions: %w", err)
	}
	defer func() { _ = rows.Close() }()
	revisions := make(map[string]int64)
	for rows.Next() {
		var id string
		var revision int64
		if err := rows.Scan(&id, &revision); err != nil {
			return nil, fmt.Errorf("list document revisions: %w", err)
		}
		revisions[id] = revision
	}
	return revisions, rows.Err()
}

// FirstTextSince returns the first revision after since in which a person or
// another tool call wrote in the document. Text that came from the file does not
// count, so neither does the first revision, whoever once wrote that text.
func (s *Service) FirstTextSince(ctx context.Context, projectID, documentID string, since int64, toolCallID string) (int64, bool, error) {
	var first sql.NullInt64
	err := s.store.db.QueryRowContext(ctx, `SELECT MIN(revision) FROM source_text_contributions
		WHERE document_id=? AND project_id=? AND revision>max(?, 1) AND (origin='user' OR (origin='agent' AND tool_call_id<>?))`,
		documentID, projectID, since, toolCallID).Scan(&first)
	if err != nil {
		return 0, false, fmt.Errorf("read who wrote in document %s: %w", documentID, err)
	}
	return first.Int64, first.Valid, nil
}
