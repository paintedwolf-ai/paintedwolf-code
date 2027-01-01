package store

import (
	"context"

	"github.com/lycaon/lycaon/internal/db"
)

const maintenanceSessionBatch = 256

// WorkspaceNotificationIDs returns one page without hydrating history.
func (s *sqlSessions) WorkspaceNotificationIDs(ctx context.Context, root, after string) ([]string, error) {
	return s.core.queries.ListWorkspaceNotificationSessionIDs(ctx, db.ListWorkspaceNotificationSessionIDsParams{
		RootPath: root, AfterID: after, PageLimit: maintenanceSessionBatch,
	})
}
