package jobstate

import (
	"encoding/json"
	"errors"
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
		var shape *json.UnmarshalTypeError
		if !errors.As(err, &shape) {
			t.Fatalf("FromRow(malformed workspace_roots_json) = %v, want workspace roots error", err)
		}
	})

	for _, raw := range []string{
		"null", "[]",
		`[{"id":"a ","path":"/a","is_primary":true}]`,
		`[{"id":"a","path":"relative","is_primary":true}]`,
		`[{"id":"a","path":"/a"}]`, `[{"id":"a","path":"/a","is_primary":true},{"id":"a","path":"/b"}]`,
	} {
		job := db.WorkerJobs{ID: "job-invalid", WorkspaceRootsJson: raw, ParentSessionID: db.NullString("parent-chat")}
		if task, err := reader.ForClaim(ctx, sqlDB, job); !errors.Is(err, ErrUnreadableAssignment) || task != nil {
			t.Fatalf("invalid folders %s allowed a fallback task: %+v, %v", raw, task, err)
		}
		task, err := reader.FromRow(ctx, sqlDB, job)
		stop, damaged, err := ReadableForStop(task, err)
		if err != nil || !damaged || stop == nil || stop.ID != job.ID || stop.ParentSessionID != "parent-chat" {
			t.Fatalf("job with invalid folders %s cannot be stopped: %+v, %v", raw, stop, err)
		}
	}

	t.Run("valid array populates WorkspaceRoots", func(t *testing.T) {
		task, err := reader.FromRow(ctx, sqlDB, db.WorkerJobs{
			ID:                 "job-good-roots",
			WorkspaceRootsJson: `[{"id":"r1","path":"/wt/repo ","is_primary":true}]`,
		})
		if err != nil {
			t.Fatalf("FromRow(valid workspace_roots_json) = %v, want nil", err)
		}
		if len(task.WorkspaceRoots) != 1 || task.WorkspaceRoots[0].ID != "r1" || RootRefs(task.WorkspaceRoots)[0].Path != "/wt/repo " {
			t.Fatalf("WorkspaceRoots = %+v", task.WorkspaceRoots)
		}
	})
}
