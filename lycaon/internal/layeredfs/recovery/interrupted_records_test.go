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
		"worker-A", "view-1", "cp-1", "", PhaseActiveMutation, "write",
		[]layeredfs.QualifiedPath{{RootID: "r1", Rel: "a.txt"}}, false, "interrupted A",
	)
	testutil.FailErr(t, "preserve A", err)

	recB, err := coord.PreserveInterruptedWorkingStorage(
		"worker-B", "view-1", "cp-1", "", PhaseActiveMutation, "write",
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

	// Worker A gets a second good record and sees both its readable record and
	// the unread error for its damaged one.
	recA2, err := coord.PreserveInterruptedWorkingStorage(
		"worker-A", "view-2", "cp-1", "", PhaseActiveMutation, "write",
		[]layeredfs.QualifiedPath{{RootID: "r1", Rel: "a2.txt"}}, false, "interrupted A2",
	)
	testutil.FailErr(t, "preserve A2", err)

	gotA, err := coord.ListInterruptedRecords("worker-A")
	var unread *UnreadInterruptedRecordsError
	if !errors.As(err, &unread) {
		t.Fatalf("list A err = %v, want *UnreadInterruptedRecordsError", err)
	}
	if len(gotA) != 1 || gotA[0].ID != recA2.ID {
		t.Fatalf("list A readable = %+v, want [%s]", gotA, recA2.ID)
	}

	// Delete refuses while anything is unread for worker A.
	if err := coord.discardInterruptedCopies("worker-A", "view-2"); !errors.As(err, &unread) {
		t.Fatalf("discardInterruptedCopies(A) = %v, want *UnreadInterruptedRecordsError", err)
	}
	if _, statErr := os.Stat(recA2.QuarantineDir + ".json"); statErr != nil {
		t.Fatalf("readable record A2 was deleted despite unread error: %v", statErr)
	}

	// A legacy flat damaged record (no worker folder) counts as unread for all
	// workers alongside their readable records.
	legacyCorrupt := filepath.Join(coord.interruptedDir, "intr-legacy.json")
	testutil.FailErr(t, "write legacy corrupt", os.WriteFile(legacyCorrupt, []byte("{legacy"), 0o600))

	gotB, err = coord.ListInterruptedRecords("worker-B")
	if !errors.As(err, &unread) {
		t.Fatalf("list B with legacy corrupt err = %v, want *UnreadInterruptedRecordsError", err)
	}
	if len(gotB) != 1 || gotB[0].ID != recB.ID {
		t.Fatalf("list B readable with legacy corrupt = %+v, want [%s]", gotB, recB.ID)
	}
	if err := coord.discardInterruptedCopies("worker-B", "view-1"); !errors.As(err, &unread) {
		t.Fatalf("discardInterruptedCopies(B) with legacy corrupt = %v, want *UnreadInterruptedRecordsError", err)
	}
}
