package progress_test

import (
	"context"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/progress/progresstest"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSQLProgressSnapshotReadsCommittedStateWhileWriteTxIsOpen(t *testing.T) {
	database := testdbfixture.Open(t, "progress-read-snapshot")
	testdbseed.InsertWorkflowRun(t, database, "run", "session", testdbseed.DefaultProjectID)
	store := progresstest.Over(database, progress.NewSQLStore(database, sessionstore.NewSQL(database)))

	seeded, err := store.Apply(t.Context(), "session", progresstest.Edit{
		Replace: []progresstest.Item{{Label: "Committed item", State: progress.ProgressStatePending}},
	}, progresstest.Turn{})
	testutil.FailErr(t, "seed progress", err)
	if seeded.Snapshot.DocumentVersion() != 1 {
		t.Fatalf("seeded version = %d, want 1", seeded.Snapshot.DocumentVersion())
	}

	// Hold an uncommitted write transaction open on a dedicated connection.
	writerTx, err := database.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "begin writer tx", err)
	committed := false
	defer func() {
		if !committed {
			_ = writerTx.Rollback()
		}
	}()
	_, err = writerTx.ExecContext(t.Context(),
		`UPDATE session_progress SET document_version = 2 WHERE session_id = ?`, "session")
	testutil.FailErr(t, "uncommitted header update", err)

	// Snapshot must return the last committed version promptly without waiting on the writer.
	readCtx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	snap, err := store.Snapshot(readCtx, "session")
	testutil.FailErr(t, "snapshot while writer open", err)
	if snap.DocumentVersion() != 1 || len(snap.Rows) != 1 || snap.Rows[0].Label != "Committed item" {
		t.Fatalf("snapshot during open write tx = (ver=%d rows=%+v), want ver=1 Committed item", snap.DocumentVersion(), snap.Rows)
	}

	testutil.FailErr(t, "commit writer", writerTx.Commit())
	committed = true

	after, err := store.Snapshot(t.Context(), "session")
	testutil.FailErr(t, "snapshot after commit", err)
	if after.DocumentVersion() != 2 {
		t.Fatalf("snapshot after commit version = %d, want 2", after.DocumentVersion())
	}
}
