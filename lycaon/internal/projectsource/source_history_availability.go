package projectsource

import (
	"context"
	"time"

	"github.com/lycaon/lycaon/internal/db"
)

// Retain the unavailable entry while letting other history actions proceed.
func (s *SourceHistory) markUnavailable(ctx context.Context, projectID, id, direction string) error {
	state := "applied"
	if direction == "redo" {
		state = "undone"
	}
	if s.db == nil {
		s.stateMu.Lock()
		defer s.stateMu.Unlock()
		s.markUnavailableLocked(projectID, id, state)
		return nil
	}
	return markHistoryUnavailable(ctx, s.db, projectID, id, state)
}

func (s *SourceHistory) markUnavailableLocked(projectID, id, state string) {
	if entry := s.history[id]; entry != nil && entry.ProjectID == projectID && entry.State == state {
		entry.Unavailable = true
	}
}

func markHistoryUnavailable(ctx context.Context, executor db.DBTX, projectID, id, state string) error {
	_, err := executor.ExecContext(ctx, `UPDATE source_history_entries SET availability='unavailable',updated_at=? WHERE project_id=? AND id=? AND state=? AND availability='available'`, time.Now().UTC().Format(time.RFC3339Nano), projectID, id, state)
	return err
}
