package editordoc

import (
	"context"
	"database/sql"
	"errors"
)

// ReviewedEditStatus observes an accepted draft or completed save without
// replaying either the draft or its publication. Because the receipt is written
// in the same transaction as the edit, a missing receipt once publication is no
// longer running proves the edit did not happen (false, true). A read error
// remains unsettled (false, false).
func (s *Service) ReviewedEditStatus(ctx context.Context, project, root, id string) (bool, bool) {
	var document, held, problem string
	var save bool
	err := s.store.db.QueryRowContext(ctx, `SELECT document_id,held_version_id,publication_error,publication_requested FROM editor_agent_receipts WHERE operation_id=?`, id).Scan(&document, &held, &problem, &save)
	if errors.Is(err, sql.ErrNoRows) {
		return false, true
	}
	if err != nil || problem != "" {
		return false, false
	}
	d, err := s.store.Get(ctx, document)
	if err != nil || d.ProjectID != project || d.RootID != root {
		return false, false
	}
	if !save {
		return held != "", held != ""
	}
	m, err := s.store.Mutation(ctx, id)
	if err != nil || m.DocumentID != document || m.Status != "complete" {
		return false, false
	}
	return true, true
}
