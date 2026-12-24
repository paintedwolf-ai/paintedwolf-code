package worker_test

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/pkg/api"
)

// A store of an earlier release named no workers. After its upgrade every child
// chat has one, so its parent's records leave none of them out.
func TestReleasedChildChatsHaveAWorker(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "upgrade-corpus", "1.0.2", "store.db"))
	testutil.FailErr(t, "read released store", err)
	path := filepath.Join(t.TempDir(), "store.db")
	testutil.FailErr(t, "copy released store", os.WriteFile(path, raw, 0o600))
	testutil.FailErr(t, "upgrade released store", db.UpgradeStaged(t.Context(), path))
	opened, err := db.Open(path)
	testutil.FailErr(t, "open released store", err)
	t.Cleanup(func() { testutil.FailErr(t, "close released store", opened.Close()) })
	rows, err := opened.QueryContext(t.Context(), `SELECT id, parent_session_id, project_id FROM sessions WHERE parent_session_id IS NOT NULL`)
	testutil.FailErr(t, "list child chats", err)
	defer func() { _ = rows.Close() }()
	parents := map[string]api.Session{}
	for rows.Next() {
		var child string
		var parent api.Session
		testutil.FailErr(t, "read child chat", rows.Scan(&child, &parent.ID, &parent.ProjectID))
		parents[child] = parent
	}
	testutil.FailErr(t, "list child chats", rows.Err())
	if len(parents) == 0 {
		t.Fatal("the released store has no child chat")
	}
	jobs := worker.NewSQLStore(opened)
	for child, parent := range parents {
		listed, err := jobs.ListBySession(t.Context(), parent.ProjectID, parent.ID)
		testutil.FailErr(t, "list jobs", err)
		if !slices.ContainsFunc(listed, func(job api.WorkerTask) bool {
			return job.ChildSessionID == child && job.WorkerRecordID != ""
		}) {
			t.Errorf("child chat %s has no worker among %+v", child, listed)
		}
	}
}
