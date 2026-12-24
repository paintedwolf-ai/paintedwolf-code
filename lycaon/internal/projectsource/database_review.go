package projectsource

import (
	"context"

	"github.com/lycaon/lycaon/internal/sourceledger"
)

// ReviewedSourceStatus reads the owner's terminal disposition after startup
// recovery. Divergence cannot be treated as proof of no effect.
func (s *SourceMutationService) ReviewedSourceStatus(ctx context.Context, project, root, session, id string) (bool, bool) {
	if s == nil || s.Journal == nil {
		return false, false
	}
	row, ok, err := s.Journal.load(ctx, id)
	if err != nil || !ok || row.ProjectID != project {
		return false, false
	}
	if effect := row.Plan.AgentEffect; effect != nil {
		if effect.Record.RootID != root || effect.Record.SessionID != session || effect.Record.OperationID != id {
			return false, false
		}
	} else if row.Status != SourceMutationCommitted || s.Journal.db == nil || !sourceledger.HasReviewedEffect(ctx, s.Journal.db, project, root, session, id) {
		return false, false
	}
	return row.Status == SourceMutationCommitted, row.Status == SourceMutationCommitted || row.Status == SourceMutationFailed
}
