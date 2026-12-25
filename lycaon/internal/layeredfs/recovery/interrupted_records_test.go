package recovery

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestListInterruptedRecordsIsolatesDamagedWorkerRecord(t *testing.T) {
	cpStore, err := checkpoint.NewStore(filepath.Join(t.TempDir(), "checkpoints"))
	testutil.FailErr(t, "checkpoint.NewStore", err)
	coord, err := NewCoordinator(CoordinatorConfig{
		RootDir:         filepath.Join(t.TempDir(), "recovery"),
		CheckpointStore: cpStore,
	})
	testutil.FailErr(t, "NewCoordinator", err)

	recA, err := coord.PreserveInterruptedWorkingStorage(
		WorkspaceID("worker-A"), RoundID("round-1"), "view-1", "cp-1", "", PhaseActiveMutation, "write",
		[]layeredfs.QualifiedPath{{RootID: "r1", Rel: "a.txt"}}, false, "interrupted A",
	)
	testutil.FailErr(t, "preserve A", err)

	recB, err := coord.PreserveInterruptedWorkingStorage(
		WorkspaceID("worker-B"), RoundID("round-1"), "view-1", "cp-1", "", PhaseActiveMutation, "write",
		[]layeredfs.QualifiedPath{{RootID: "r1", Rel: "b.txt"}}, false, "interrupted B",
	)
	testutil.FailErr(t, "preserve B", err)

	// Corrupt worker A's record JSON.
	testutil.FailErr(t, "damage A record", os.WriteFile(recA.QuarantineDir+".json", []byte("{corrupt"), 0o600))

	// Worker B still gets its readable record with no unread error.
	gotB, err := coord.ListInterruptedRecords("worker-B")
	testutil.FailErr(t, "list B with A damaged", err)
	if len(gotB) != 1 || gotB[0].ID != recB.ID {
		t.Fatalf("list B = %+v, want [%s]", gotB, recB.ID)
	}

	// Worker A gets a second good record in round-2. Round-2 sees only its own
	// readable record with no unread error, while round-1 still reports unread.
	recA2, err := coord.PreserveInterruptedWorkingStorage(
		WorkspaceID("worker-A"), RoundID("round-2"), "view-2", "cp-1", "", PhaseActiveMutation, "write",
		[]layeredfs.QualifiedPath{{RootID: "r1", Rel: "a2.txt"}}, false, "interrupted A2",
	)
	testutil.FailErr(t, "preserve A2", err)

	gotR2, err := coord.ListInterruptedRecordsForRound(WorkspaceID("worker-A"), RoundID("round-2"))
	testutil.FailErr(t, "list A round-2 with round-1 damaged", err)
	if len(gotR2) != 1 || gotR2[0].ID != recA2.ID {
		t.Fatalf("list A round-2 = %+v, want [%s]", gotR2, recA2.ID)
	}
	gotR1, err := coord.ListInterruptedRecordsForRound(WorkspaceID("worker-A"), RoundID("round-1"))
	var unreadR1 *UnreadInterruptedRecordsError
	if !errors.As(err, &unreadR1) || len(gotR1) != 0 {
		t.Fatalf("list A round-1 = (%+v, %v), want empty + *UnreadInterruptedRecordsError", gotR1, err)
	}

	gotA, err := coord.ListInterruptedRecords("worker-A")
	var unread *UnreadInterruptedRecordsError
	if !errors.As(err, &unread) {
		t.Fatalf("list A err = %v, want *UnreadInterruptedRecordsError", err)
	}
	if len(gotA) != 1 || gotA[0].ID != recA2.ID {
		t.Fatalf("list A readable = %+v, want [%s]", gotA, recA2.ID)
	}

	// discardInterruptedCopies discards the readable view-2 copies while keeping
	// the damaged view-1 record untouched, letting a resumed view stand.
	testutil.FailErr(t, "discard readable A2 while A1 damaged", coord.discardInterruptedCopies("worker-A", "view-2"))
	if _, statErr := os.Stat(recA2.QuarantineDir + ".json"); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("readable record A2 was not discarded: %v", statErr)
	}
	if _, statErr := os.Stat(recA.QuarantineDir + ".json"); statErr != nil {
		t.Fatalf("damaged record A1 was removed instead of kept: %v", statErr)
	}

	// salvageIfInterruptedOrUnsealed with nothing interrupted since restores
	// without error even when the worker has a damaged earlier record.
	journal := &WorkerLifecycleJournal{WorkerID: "worker-A"}
	gotRec, err := salvageIfInterruptedOrUnsealed(coord, journal, "view-3", "", checkpoint.Manifest{})
	testutil.FailErr(t, "salvageIfInterruptedOrUnsealed with damaged earlier record", err)
	if gotRec != nil {
		t.Fatalf("expected nil record for clean view-3, got %+v", gotRec)
	}
}
