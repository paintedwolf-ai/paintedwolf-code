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
	gotRec, err := salvageIfInterruptedOrUnsealed(t.Context(), coord, journal, "view-3", "", checkpoint.Manifest{})
	testutil.FailErr(t, "salvageIfInterruptedOrUnsealed with damaged earlier record", err)
	if gotRec != nil {
		t.Fatalf("expected nil record for clean view-3, got %+v", gotRec)
	}
}

func TestPreserveChangedWorkingFilesFailsAtEachDirLevelAndKeepsOriginal(t *testing.T) {
	t.Parallel()
	levels := []string{"interrupted", "workers", "workspace", "round"}
	for _, level := range levels {
		t.Run(level, func(t *testing.T) {
			t.Parallel()
			base := t.TempDir()
			cpStore, err := checkpoint.NewStore(filepath.Join(base, "checkpoints"))
			testutil.FailErr(t, "open checkpoint store", err)
			failStep := "sync_interrupted_dir_" + level
			injected := errors.New("simulated dir sync failure at " + level)
			failActive := true
			coord, err := NewCoordinator(CoordinatorConfig{
				RootDir:         filepath.Join(base, "recovery"),
				CheckpointStore: cpStore,
				CurrentBootID:   "boot-dir-sync",
				FaultInjector: func(phase TransitionPhase, step string) error {
					if failActive && phase == PhaseRelease && step == failStep {
						return injected
					}
					return nil
				},
			})
			testutil.FailErr(t, "open coordinator", err)

			orig := filepath.Join(base, "app.txt")
			testutil.FailErr(t, "write original", os.WriteFile(orig, []byte("precious\n"), 0o600))
			changed := []ChangedWorkingFile{{Path: layeredfs.QualifiedPath{RootID: "r1", Rel: "app.txt"}, Source: orig}}

			if _, err := coord.PreserveChangedWorkingFiles("ws-1", "round-1", "view-1", "cancel", changed); !errors.Is(err, injected) {
				t.Fatalf("first preserve err = %v, want %v", err, injected)
			}
			// Original must stay untouched because preservation failed.
			raw, readErr := os.ReadFile(orig)
			testutil.FailErr(t, "read original after failed preserve", readErr)
			if string(raw) != "precious\n" {
				t.Fatalf("original content = %q, want precious", raw)
			}
			if recs, listErr := coord.ListInterruptedRecordsForRound("ws-1", "round-1"); listErr != nil || len(recs) != 0 {
				t.Fatalf("records after failed preserve = (%+v, %v), want empty", recs, listErr)
			}

			// Clear fault and retry: preservation succeeds and original can now be removed.
			failActive = false
			rec, err := coord.PreserveChangedWorkingFiles("ws-1", "round-1", "view-1", "cancel", changed)
			testutil.FailErr(t, "retry preserve", err)
			if rec == nil {
				t.Fatal("expected preserved record on retry")
			}
			testutil.FailErr(t, "delete original after full success", os.Remove(orig))
			recs, err := coord.ListInterruptedRecordsForRound("ws-1", "round-1")
			testutil.FailErr(t, "list after retry", err)
			if len(recs) != 1 || recs[0].ID != rec.ID {
				t.Fatalf("records after retry = %+v, want [%s]", recs, rec.ID)
			}
		})
	}

	// Empty RoundID ("") and segments with escaped characters (/, :, %) use
	// escapeInterruptedSegment consistently in ensureInterruptedRoundDirs.
	for _, tc := range []struct {
		name  string
		ws    WorkspaceID
		round RoundID
	}{
		{name: "empty_round", ws: "ws-empty-round", round: ""},
		{name: "escaped_segments", ws: "ws/a:b%c", round: "r/1:2%3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			base := t.TempDir()
			cpStore, err := checkpoint.NewStore(filepath.Join(base, "checkpoints"))
			testutil.FailErr(t, "open checkpoint store", err)
			coord, err := NewCoordinator(CoordinatorConfig{
				RootDir:         filepath.Join(base, "recovery"),
				CheckpointStore: cpStore,
				CurrentBootID:   "boot-escaped",
			})
			testutil.FailErr(t, "open coordinator", err)
			orig := filepath.Join(base, "app.txt")
			testutil.FailErr(t, "write original", os.WriteFile(orig, []byte("escaped\n"), 0o600))
			changed := []ChangedWorkingFile{{Path: layeredfs.QualifiedPath{RootID: "r1", Rel: "app.txt"}, Source: orig}}
			rec, err := coord.PreserveChangedWorkingFiles(tc.ws, tc.round, "view-esc", "cancel", changed)
			testutil.FailErr(t, "preserve "+tc.name, err)
			if rec == nil {
				t.Fatalf("expected preserved record for %s", tc.name)
			}
			wantDir := interruptedRoundDir(coord, tc.ws, tc.round)
			if filepath.Dir(rec.QuarantineDir) != wantDir {
				t.Fatalf("quarantine parent = %q, want %q", filepath.Dir(rec.QuarantineDir), wantDir)
			}
		})
	}
}
