package progress_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/progress/progresstest"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSQLProgressVersionAndSequenceSurviveReopen(t *testing.T) {
	database := testdbfixture.Open(t, "progress-snapshot")
	testdbseed.InsertWorkflowRun(t, database, "run", "session", testdbseed.DefaultProjectID)
	store := progresstest.Over(database, progress.NewSQLStore(database, sessionstore.NewSQL(database)))

	first, err := store.Apply(t.Context(), "session", progresstest.Edit{
		Replace: []progresstest.Item{{Label: "Deliver", State: progress.ProgressStatePending}},
	}, progresstest.Turn{})
	testutil.FailErr(t, "seed rows", err)

	_, err = store.Apply(t.Context(), "session", progresstest.Edit{
		Replace: []progresstest.Item{{Label: "Other scope", State: progress.ProgressStatePending}},
	}, progresstest.Turn{})
	testutil.FailErr(t, "replace rows", err)

	reopened := progresstest.Over(database, progress.NewSQLStore(database, sessionstore.NewSQL(database)))
	after, err := reopened.Snapshot(t.Context(), "session")
	testutil.FailErr(t, "read reopened rows", err)
	if after.DocumentVersion() <= first.Snapshot.DocumentVersion() || after.NextItemSeq() != 3 || after.Rows[0].ID != "p2" {
		t.Fatalf("reopened snapshot = %+v, ver=%d seq=%d", after, after.DocumentVersion(), after.NextItemSeq())
	}
}

func TestSQLProgressKeepsAtomicSnapshotOnRejectedOrCanceledUpdates(t *testing.T) {
	store := progresstest.New(t, "session")
	empty, err := store.Snapshot(t.Context(), "session")
	testutil.FailErr(t, "read empty progress", err)
	if !empty.Missing() || empty.DocumentVersion() != 0 || empty.NextItemSeq() != 1 {
		t.Fatalf("empty snapshot: %+v", empty)
	}
	seeded, err := store.Apply(t.Context(), "session", progresstest.Edit{
		Replace: []progresstest.Item{{Label: "Preserve", State: progress.ProgressStatePending}},
	}, progresstest.Turn{})
	testutil.FailErr(t, "seed progress", err)
	before := seeded.Snapshot

	unknown := progress.ItemWrite{Number: 99, State: progress.ProgressStateDone, Label: "Unknown"}
	unknown.Was = &progress.ItemWrite{Number: 99, State: progress.ProgressStatePending, Label: "Unknown"}
	var refused *progress.WriteRefusal
	if err := store.Write(t.Context(), "session", progress.Writes{Items: []progress.ItemWrite{unknown}}); !errors.As(err, &refused) {
		t.Fatalf("unknown item: %v", err)
	}
	after, err := store.Snapshot(t.Context(), "session")
	testutil.FailErr(t, "read after rejection", err)
	if !before.Equal(after) {
		t.Fatal("rejected update changed snapshot")
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err = store.Snapshot(ctx, "session"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled snapshot: %v", err)
	}
	if err := store.Write(ctx, "session", progress.Writes{Items: []progress.ItemWrite{{Number: 2, Label: "Next", State: progress.ProgressStatePending}}}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled apply: %v", err)
	}
}

func TestSQLProgressClearPreservesNextItemSeq(t *testing.T) {
	store := progresstest.New(t, "session")
	seeded, err := store.Apply(t.Context(), "session", progresstest.Edit{
		Replace: []progresstest.Item{
			{Label: "First", State: progress.ProgressStatePending},
			{Label: "Second", State: progress.ProgressStatePending},
		},
	}, progresstest.Turn{})
	testutil.FailErr(t, "seed rows", err)
	testutil.FailErr(t, "clear rows", store.Clear(t.Context(), "session"))
	cleared, err := store.Snapshot(t.Context(), "session")
	testutil.FailErr(t, "read cleared snapshot", err)
	if !cleared.Missing() || cleared.DocumentVersion() <= seeded.Snapshot.DocumentVersion() || cleared.NextItemSeq() != 3 {
		t.Fatalf("cleared snapshot = %+v ver=%d seq=%d", cleared, cleared.DocumentVersion(), cleared.NextItemSeq())
	}
	next, err := store.Apply(t.Context(), "session", progresstest.Edit{
		Replace: []progresstest.Item{{Label: "Post-clear", State: progress.ProgressStatePending}},
	}, progresstest.Turn{})
	testutil.FailErr(t, "seed post-clear row", err)
	if next.Snapshot.Rows[0].ID != "p3" {
		t.Fatalf("post-clear ID = %q, want p3", next.Snapshot.Rows[0].ID)
	}
}

func TestSQLProgressSnapshotReadsHeaderAndRowsAtomically(t *testing.T) {
	database := testdbfixture.Open(t, "progress-atomic-snapshot")
	testdbseed.InsertWorkflowRun(t, database, "run", "session", testdbseed.DefaultProjectID)
	store := progresstest.Over(database, progress.NewSQLStore(database, sessionstore.NewSQL(database)))

	seeded, err := store.Apply(t.Context(), "session", progresstest.Edit{
		Replace: []progresstest.Item{{Label: "first", State: progress.ProgressStatePending}},
	}, progresstest.Turn{})
	testutil.FailErr(t, "seed plan", err)
	// Every later write names the version it leaves.
	firstVersion := seeded.Snapshot.DocumentVersion() + 1
	write := func(version uint64) {
		_, err := store.Apply(t.Context(), "session", progresstest.Edit{
			Replace: []progresstest.Item{{Label: fmt.Sprintf("ver-%d", version), State: progress.ProgressStatePending}},
		}, progresstest.Turn{})
		testutil.FailErr(t, "apply version", err)
	}
	write(firstVersion)

	readCtx, cancelReads := context.WithCancel(t.Context())
	var reads atomic.Int64
	var maxSeen atomic.Uint64
	var tear atomic.Value
	readerReady := make(chan struct{})
	var readyOnce sync.Once
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for readCtx.Err() == nil {
			snap, snapErr := store.Snapshot(readCtx, "session")
			if snapErr != nil {
				if readCtx.Err() != nil {
					return
				}
				tear.Store(fmt.Sprintf("snapshot error: %v", snapErr))
				return
			}
			reads.Add(1)
			readyOnce.Do(func() { close(readerReady) })
			if len(snap.Rows) != 1 {
				tear.Store(fmt.Sprintf("version %d saw %d rows", snap.DocumentVersion(), len(snap.Rows)))
				return
			}
			wantLabel := fmt.Sprintf("ver-%d", snap.DocumentVersion())
			if snap.Rows[0].Label != wantLabel {
				tear.Store(fmt.Sprintf("torn snapshot: header version=%d paired with row label=%q", snap.DocumentVersion(), snap.Rows[0].Label))
				return
			}
			for prev := maxSeen.Load(); snap.DocumentVersion() > prev; prev = maxSeen.Load() {
				if maxSeen.CompareAndSwap(prev, snap.DocumentVersion()) {
					break
				}
			}
		}
	}()
	defer func() {
		cancelReads()
		wg.Wait()
	}()

	<-readerReady
	finalVersion := firstVersion + 200
	for v := firstVersion + 1; v <= finalVersion; v++ {
		if msg := tear.Load(); msg != nil {
			break
		}
		write(v)
	}
	cancelReads()
	wg.Wait()
	if msg := tear.Load(); msg != nil {
		t.Fatal(msg)
	}
	if reads.Load() == 0 {
		t.Fatal("concurrent reader never executed a snapshot")
	}
	if maxSeen.Load() <= firstVersion {
		t.Fatalf("concurrent reader only saw initial version %d across %d reads", maxSeen.Load(), reads.Load())
	}
	finalSnap, err := store.Snapshot(t.Context(), "session")
	testutil.FailErr(t, "read final snapshot", err)
	if finalSnap.DocumentVersion() != finalVersion || len(finalSnap.Rows) != 1 || finalSnap.Rows[0].Label != fmt.Sprintf("ver-%d", finalVersion) {
		t.Fatalf("final snapshot = ver %d rows %+v, want ver-%d", finalSnap.DocumentVersion(), finalSnap.Rows, finalVersion)
	}
}
