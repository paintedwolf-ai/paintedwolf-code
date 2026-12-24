package editordoc

import "context"

// ReviewedEditStatus observes an accepted draft or completed save without
// replaying either the draft or its publication.
func (s *Service) ReviewedEditStatus(ctx context.Context, project, root, id string) (bool, bool) {
	var document, held, problem string
	var save bool
	err := s.store.db.QueryRowContext(ctx, `SELECT document_id,held_version_id,publication_error,publication_requested FROM editor_agent_receipts WHERE operation_id=?`, id).Scan(&document, &held, &problem, &save)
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
