package progress_test

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/progress/progresstest"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSQLProgressVersionAndSequenceSurviveReopenAndDetectStaleBasis(t *testing.T) {
	database := testdbfixture.Open(t, "progress-snapshot")
	testdbseed.InsertWorkflowRun(t, database, "run", "session", testdbseed.DefaultProjectID)
	store := progress.NewSQLStore(database, sessionstore.NewSQL(database))

	first, err := store.Apply(t.Context(), "session", progress.Mutation{
		Replace: []progress.RowSpec{{Label: "Deliver", State: progress.ProgressStatePending}},
	}, progress.ApplyOptions{})
	testutil.FailErr(t, "seed rows", err)
	basis := progress.CaptureBasis(progress.Mutation{
		Replace: []progress.RowSpec{{Label: "Stale replacement", State: progress.ProgressStatePending}},
	}, first.Snapshot)

	_, err = store.Apply(t.Context(), "session", progress.Mutation{
		Replace: []progress.RowSpec{{Label: "Other scope", State: progress.ProgressStatePending}},
	}, progress.ApplyOptions{})
	testutil.FailErr(t, "replace rows", err)

	reopened := progress.NewSQLStore(database, sessionstore.NewSQL(database))
	after, err := reopened.Snapshot(t.Context(), "session")
	testutil.FailErr(t, "read reopened rows", err)
	if after.DocumentVersion() != 2 || after.NextItemSeq() != 3 || after.Rows[0].ID != "p2" {
		t.Fatalf("reopened snapshot = %+v, ver=%d seq=%d", after, after.DocumentVersion(), after.NextItemSeq())
	}

	_, err = reopened.Apply(t.Context(), "session", progress.Mutation{
		Replace: []progress.RowSpec{{Label: "Stale replacement", State: progress.ProgressStatePending}},
	}, progress.ApplyOptions{Basis: basis})
	var stale *progress.MutationRejection
	if !errors.As(err, &stale) || stale.Code != policycode.ProgressStaleBasis {
		t.Fatalf("stale replace result: %v", err)
	}
	current, err := reopened.Snapshot(t.Context(), "session")
	testutil.FailErr(t, "read unchanged rows", err)
	if !current.Equal(after) {
		t.Fatal("stale replace mutated progress")
	}
}

func TestSQLProgressKeepsAtomicSnapshotOnRejectedOrCanceledUpdates(t *testing.T) {
	store := progresstest.New(t, "session")
	empty, err := store.Snapshot(t.Context(), "session")
	testutil.FailErr(t, "read empty progress", err)
	if !empty.Missing() || empty.DocumentVersion() != 0 || empty.NextItemSeq() != 1 {
		t.Fatalf("empty snapshot: %+v", empty)
	}
	seeded, err := store.Apply(t.Context(), "session", progress.Mutation{
		Replace: []progress.RowSpec{{Label: "Preserve", State: progress.ProgressStatePending}},
	}, progress.ApplyOptions{})
	testutil.FailErr(t, "seed progress", err)
	before := seeded.Snapshot

	done := progress.ProgressStateDone
	_, err = store.Apply(t.Context(), "session", progress.Mutation{
		Update: []progress.UpdateRowSpec{{ID: "p99", State: &done}},
	}, progress.ApplyOptions{})
	var missing *progress.MutationRejection
	if !errors.As(err, &missing) || missing.Code != policycode.ProgressItemNotFound {
		t.Fatalf("unknown ID rejection: %v", err)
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
	if _, err = store.Apply(ctx, "session", progress.Mutation{
		Update: []progress.UpdateRowSpec{{ID: "p1", State: &done}},
	}, progress.ApplyOptions{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled apply: %v", err)
	}
}

func TestSQLProgressClearPreservesNextItemSeq(t *testing.T) {
	store := progresstest.New(t, "session")
	_, err := store.Apply(t.Context(), "session", progress.Mutation{
		Replace: []progress.RowSpec{
			{Label: "First", State: progress.ProgressStatePending},
			{Label: "Second", State: progress.ProgressStatePending},
		},
	}, progress.ApplyOptions{})
	testutil.FailErr(t, "seed rows", err)
	testutil.FailErr(t, "clear rows", store.Clear(t.Context(), "session"))
	cleared, err := store.Snapshot(t.Context(), "session")
	testutil.FailErr(t, "read cleared snapshot", err)
	if !cleared.Missing() || cleared.DocumentVersion() != 2 || cleared.NextItemSeq() != 3 {
		t.Fatalf("cleared snapshot = %+v ver=%d seq=%d", cleared, cleared.DocumentVersion(), cleared.NextItemSeq())
	}
	next, err := store.Apply(t.Context(), "session", progress.Mutation{
		Replace: []progress.RowSpec{{Label: "Post-clear", State: progress.ProgressStatePending}},
	}, progress.ApplyOptions{})
	testutil.FailErr(t, "seed post-clear row", err)
	if next.Snapshot.Rows[0].ID != "p3" {
		t.Fatalf("post-clear ID = %q, want p3", next.Snapshot.Rows[0].ID)
	}
}

// TestSQLProgressRejectsConflictingAndOversizedMutationsWithTypedCodes applies
// each refused mutation shape to a store seeded at the row limit and checks the caller gets the
// rejection's code and an unchanged snapshot.
func TestSQLProgressRejectsConflictingAndOversizedMutationsWithTypedCodes(t *testing.T) {
	done := progress.ProgressStateDone
	full := make([]progress.RowSpec, progress.MaxAuthorProgressRows)
	for i := range full {
		full[i] = progress.RowSpec{Label: "Row " + strconv.Itoa(i), State: progress.ProgressStatePending}
	}
	for _, tc := range []struct {
		name     string
		mutation progress.Mutation
		want     policycode.Code
	}{
		{"remove twice", progress.Mutation{Remove: []string{"p1", "p1"}}, policycode.ProgressConflictingOperations},
		{"update twice", progress.Mutation{Update: []progress.UpdateRowSpec{{ID: "p1", State: &done}, {ID: "p1", State: &done}}}, policycode.ProgressConflictingOperations},
		{"update removed", progress.Mutation{Remove: []string{"p1"}, Update: []progress.UpdateRowSpec{{ID: "p1", State: &done}}}, policycode.ProgressConflictingOperations},
		{"empty update", progress.Mutation{Update: []progress.UpdateRowSpec{{ID: "p1"}}}, policycode.ProgressConflictingOperations},
		{"add past the row limit", progress.Mutation{Add: []progress.AddRowSpec{{Label: "One more", State: progress.ProgressStatePending}}}, policycode.ProgressTooManyRows},
		{"acknowledge without reconciler", progress.Mutation{AcknowledgeResults: []string{"handle"}}, policycode.ProgressResultHandleUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := progresstest.New(t, "session")
			seeded, err := store.Apply(t.Context(), "session", progress.Mutation{Replace: full}, progress.ApplyOptions{})
			testutil.FailErr(t, "seed progress", err)
			_, err = store.Apply(t.Context(), "session", tc.mutation, progress.ApplyOptions{})
			var rejection *progress.MutationRejection
			if !errors.As(err, &rejection) || rejection.Code != tc.want || err.Error() != tc.want.String() {
				t.Fatalf("apply = %v, want rejection %s", err, tc.want)
			}
			after, err := store.Snapshot(t.Context(), "session")
			testutil.FailErr(t, "read after rejection", err)
			if !after.Equal(seeded.Snapshot) {
				t.Fatal("rejected mutation changed progress")
			}
		})
	}
}

func TestSQLProgressSnapshotReadsHeaderAndRowsAtomically(t *testing.T) {
	database := testdbfixture.Open(t, "progress-atomic-snapshot")
	testdbseed.InsertWorkflowRun(t, database, "run", "session", testdbseed.DefaultProjectID)
	store := progress.NewSQLStore(database, sessionstore.NewSQL(database))

	_, err := store.Apply(t.Context(), "session", progress.Mutation{
		Replace: []progress.RowSpec{{Label: "ver-1", State: progress.ProgressStatePending}},
	}, progress.ApplyOptions{})
	testutil.FailErr(t, "seed v1", err)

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
	const finalVersion = 200
	for v := 2; v <= finalVersion; v++ {
		if msg := tear.Load(); msg != nil {
			break
		}
		_, err := store.Apply(t.Context(), "session", progress.Mutation{
			Replace: []progress.RowSpec{{Label: fmt.Sprintf("ver-%d", v), State: progress.ProgressStatePending}},
		}, progress.ApplyOptions{})
		testutil.FailErr(t, "apply version", err)
	}
	cancelReads()
	wg.Wait()
	if msg := tear.Load(); msg != nil {
		t.Fatal(msg)
	}
	if reads.Load() == 0 {
		t.Fatal("concurrent reader never executed a snapshot")
	}
	if maxSeen.Load() <= 1 {
		t.Fatalf("concurrent reader only saw initial version %d across %d reads", maxSeen.Load(), reads.Load())
	}
	finalSnap, err := store.Snapshot(t.Context(), "session")
	testutil.FailErr(t, "read final snapshot", err)
	if finalSnap.DocumentVersion() != finalVersion || len(finalSnap.Rows) != 1 || finalSnap.Rows[0].Label != fmt.Sprintf("ver-%d", finalVersion) {
		t.Fatalf("final snapshot = ver %d rows %+v, want ver-%d", finalSnap.DocumentVersion(), finalSnap.Rows, finalVersion)
	}
}
