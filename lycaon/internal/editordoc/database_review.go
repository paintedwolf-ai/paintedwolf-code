package editordoc

import (
	"context"
)

// ReviewedEditStatus observes an accepted draft or completed save without
// replaying either the draft or its publication. It checks the document, its
// agent receipt, and any save mutation in one query so a concurrent rename that
// supersedes the document cannot split the read. A live document without a
// receipt proves the edit did not happen (false, true); a missing document or
// read error remains unsettled (false, false).
func (s *Service) ReviewedEditStatus(ctx context.Context, project, root, document, operation string) (bool, bool) {
	if project == "" || root == "" || document == "" || operation == "" {
		return false, false
	}
	var hasReceipt, save bool
	var held, problem, status string
	err := s.store.db.QueryRowContext(ctx, `
SELECT
	r.operation_id IS NOT NULL,
	COALESCE(r.held_version_id, ''),
	COALESCE(r.publication_error, ''),
	COALESCE(r.publication_requested, 0),
	COALESCE(m.status, '')
FROM editor_documents d
LEFT JOIN editor_agent_receipts r
	ON r.document_id = d.id AND r.operation_id = ?
LEFT JOIN editor_mutations m
	ON m.id = r.operation_id AND m.document_id = d.id
WHERE d.id = ? AND d.project_id = ? AND d.root_id = ?`,
		operation, document, project, root,
	).Scan(&hasReceipt, &held, &problem, &save, &status)
	if err != nil {
		return false, false
	}
	if !hasReceipt {
		return false, true
	}
	if problem != "" {
		return false, false
	}
	if !save {
		return held != "", held != ""
	}
	if status != "complete" {
		return false, false
	}
	return true, true
}
