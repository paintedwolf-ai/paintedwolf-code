package jobstate

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testdbfixture"
)

func TestFromRowRejectsMalformedWorkspaceRootsJSON(t *testing.T) {
	ctx := t.Context()
	sqlDB := testdbfixture.Open(t, "store.db")
	reader := Reader{}

	t.Run("malformed object shape returns error", func(t *testing.T) {
		_, err := reader.FromRow(ctx, sqlDB, db.WorkerJobs{
			ID:                 "job-bad-roots",
			WorkspaceRootsJson: "{}",
		})
		if err == nil || !strings.Contains(err.Error(), "workspace roots") {
			t.Fatalf("FromRow(malformed workspace_roots_json) = %v, want workspace roots error", err)
		}
	})

	t.Run("valid array populates WorkspaceRoots", func(t *testing.T) {
		task, err := reader.FromRow(ctx, sqlDB, db.WorkerJobs{
			ID:                 "job-good-roots",
			WorkspaceRootsJson: `[{"id":"r1","path":"/wt/repo","is_primary":true}]`,
		})
		if err != nil {
			t.Fatalf("FromRow(valid workspace_roots_json) = %v, want nil", err)
		}
		if len(task.WorkspaceRoots) != 1 || task.WorkspaceRoots[0].ID != "r1" || task.WorkspaceRoots[0].Path != "/wt/repo" {
			t.Fatalf("WorkspaceRoots = %+v", task.WorkspaceRoots)
		}
	})
}
