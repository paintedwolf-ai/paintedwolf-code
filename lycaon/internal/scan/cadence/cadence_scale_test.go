//go:build integration

package cadence

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	scanbase "github.com/lycaon/lycaon/internal/scan"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// expiringContext reaches its deadline when the test closes expired.
type expiringContext struct {
	context.Context
	expired chan struct{}
}

func (c expiringContext) Done() <-chan struct{} { return c.expired }

func (c expiringContext) Err() error {
	select {
	case <-c.expired:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

func TestCadenceDispatchRequeuesWhenCallerDeadlineExpires(t *testing.T) {
	clock := newTestClock()
	cadence, store, coord := newBlockingCadence(t, clock)
	dir := t.TempDir()
	seedNonEmptyProject(t, dir)

	ctx := expiringContext{Context: t.Context(), expired: make(chan struct{})}
	done := make(chan error, 1)
	go func() { done <- cadence.BaselineRoot(ctx, dir) }()
	testutil.WaitFor(t, "a baseline waits on the coordinator", func() bool {
		coord.mu.Lock()
		defer coord.mu.Unlock()
		return coord.waited > 0
	})
	close(ctx.expired)
	// The dispatch report carries its causes as text.
	if err := <-done; err == nil || !strings.Contains(err.Error(), context.DeadlineExceeded.Error()) {
		t.Fatalf("attach error = %v, want %v", err, context.DeadlineExceeded)
	}
	canonical, err := scanbase.CanonicalPath(dir)
	testutil.FailErr(t, "CanonicalPath", err)
	rows, err := store.Series.ListSeriesForPath(context.Background(), canonical)
	testutil.FailErr(t, "ListSeriesForPath", err)
	if len(rows) == 0 {
		t.Fatal("expected at least one claimed series row restored after deadline")
	}
	for _, row := range rows {
		if row.DispatchToken != "" || row.DueAt.IsZero() {
			t.Fatalf("scanner %s still holds a claim after the deadline: %+v", row.ScannerID, row)
		}
	}
	scans, err := store.Reads.ListByCanonicalPath(context.Background(), canonical)
	testutil.FailErr(t, "ListByCanonicalPath", err)
	if len(scans) != 0 {
		t.Fatalf("no scan may be enqueued without a generation, got %d", len(scans))
	}
}

func TestCadenceHeartbeatKeepsALiveClaimFromBeingRecovered(t *testing.T) {
	origHeartbeat := dispatchHeartbeatEvery
	dispatchHeartbeatEvery = 10 * time.Millisecond
	t.Cleanup(func() { dispatchHeartbeatEvery = origHeartbeat })

	clock := newTestClock()
	cadence, store, coord := newBlockingCadence(t, clock)
	dir := t.TempDir()
	seedNonEmptyProject(t, dir)
	canonical, err := scanbase.CanonicalPath(dir)
	testutil.FailErr(t, "CanonicalPath", err)

	done := make(chan error, 1)
	go func() {
		done <- cadence.BaselineRoot(context.Background(), dir)
	}()
	testutil.WaitFor(t, "a baseline waits on the coordinator", func() bool {
		coord.mu.Lock()
		defer coord.mu.Unlock()
		return coord.waited > 0
	})
	// The automatic claim heartbeat must refresh ClaimHeartbeatAt while publication
	// waits beyond its TTL, keeping Tick from recovering the live claim.
	clock.Advance(scanbase.DispatchClaimTTL + time.Minute)
	wantAt := clock.Now()
	testutil.WaitFor(t, "automatic heartbeat refreshes all live claims", func() bool {
		rows, err := store.Series.ListSeriesForPath(context.Background(), canonical)
		if err != nil || len(rows) == 0 {
			return false
		}
		for _, row := range rows {
			if row.DispatchToken == "" || row.ClaimHeartbeatAt.Before(wantAt) {
				return false
			}
		}
		return true
	})
	cadence.Tick(context.Background())
	rows, err := store.Series.ListSeriesForPath(context.Background(), canonical)
	testutil.FailErr(t, "ListSeriesForPath after tick", err)
	for _, row := range rows {
		if row.DispatchToken == "" {
			t.Fatalf("scanner %s lost its live claim to recovery", row.ScannerID)
		}
	}
	close(coord.release)
	testutil.FailErr(t, "attach once the generation arrived", <-done)
	rows, err = store.Series.ListSeriesForPath(context.Background(), canonical)
	testutil.FailErr(t, "ListSeriesForPath after attach", err)
	for _, row := range rows {
		if row.LastCoveredSnapshotID == "" || row.DispatchToken != "" {
			t.Fatalf("scanner %s did not take the generation as its base: %+v", row.ScannerID, row)
		}
	}
}

func TestCadenceWritesDuringAClaimAccumulateWithoutBecomingDue(t *testing.T) {
	clock := newTestClock()
	cadence, store, coord := newBlockingCadence(t, clock)
	dir := t.TempDir()
	seedNonEmptyProject(t, dir)
	canonical, err := scanbase.CanonicalPath(dir)
	testutil.FailErr(t, "CanonicalPath", err)

	ctx, cancel := context.WithCancel(t.Context())
	done, joined := make(chan error, 1), make(chan struct{})
	go func() {
		defer close(joined)
		done <- cadence.BaselineRoot(ctx, dir)
	}()
	t.Cleanup(func() {
		cancel()
		<-joined
	})
	testutil.WaitFor(t, "a baseline waits on the coordinator", func() bool {
		coord.mu.Lock()
		defer coord.mu.Unlock()
		return coord.waited > 0
	})
	testutil.FailErr(t, "NoteWrites during claim", noteCadenceWrites(context.Background(), cadence, dir, []string{"main.go"}))
	rows, err := store.Series.ListSeriesForPath(context.Background(), canonical)
	testutil.FailErr(t, "ListSeriesForPath", err)
	if len(rows) == 0 {
		t.Fatal("no scanner was claimed")
	}
	claimed := scannerIDs(rows)
	for _, row := range rows {
		if row.DispatchToken == "" || !row.DueAt.IsZero() {
			t.Fatalf("scanner %s lost its claim or became due while claimed: %+v", row.ScannerID, row)
		}
		if len(row.DesiredPaths) != 1 || row.DesiredPaths[0] != "main.go" {
			t.Fatalf("scanner %s lost the write recorded while claimed: %+v", row.ScannerID, row)
		}
	}
	close(coord.release)
	testutil.FailErr(t, "publish the baseline", <-done)
	rows, err = store.Series.ListSeriesForPath(context.Background(), canonical)
	testutil.FailErr(t, "ListSeriesForPath after settle", err)
	if got := scannerIDs(rows); got != claimed {
		t.Fatalf("scanners after settle = %q, want %q", got, claimed)
	}
	for _, row := range rows {
		if row.DispatchToken != "" || row.DueAt.IsZero() {
			t.Fatalf("scanner %s did not re-arm its held desire when the claim settled: %+v", row.ScannerID, row)
		}
		// A failed publication also re-arms, but takes no generation as its base.
		if row.LastCoveredSnapshotID == "" || !slices.Equal(row.DesiredPaths, []string{"main.go"}) {
			t.Fatalf("scanner %s lost its base or the held write: %+v", row.ScannerID, row)
		}
	}
}

func TestCadenceIgnoredWritesNeverSettleOrArm(t *testing.T) {
	clock := newTestClock()
	cadence, store := newTestCadence(t, clock)
	dir := t.TempDir()
	seedSizedProject(t, dir, 40)
	testutil.FailErr(t, "gitignore", os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("scratch/\n"), 0o644))
	testutil.FailErr(t, "BaselineRoot", cadence.BaselineRoot(context.Background(), dir))
	completeCadenceScans(t, cadence, store)
	canonical, err := scanbase.CanonicalPath(dir)
	testutil.FailErr(t, "CanonicalPath", err)
	before, err := store.Reads.ListByCanonicalPath(context.Background(), canonical)
	testutil.FailErr(t, "list before", err)

	testutil.FailErr(t, "mkdir scratch", os.MkdirAll(filepath.Join(dir, "scratch", "deep"), 0o755))
	testutil.FailErr(t, "write scratch", os.WriteFile(filepath.Join(dir, "scratch", "deep", "out"), []byte("x"), 0o644))
	testutil.FailErr(t, "NoteWrites ignored", noteCadenceWrites(context.Background(), cadence, dir, []string{"scratch/deep/out"}))
	rows, err := store.Series.ListSeriesForPath(context.Background(), canonical)
	testutil.FailErr(t, "ListSeriesForPath", err)
	for _, row := range rows {
		if !row.DueAt.IsZero() || len(row.DesiredPaths) != 0 {
			t.Fatalf("an ignored write armed scanner %s: %+v", row.ScannerID, row)
		}
	}
	clock.Advance(time.Minute)
	cadence.Tick(context.Background())
	after, err := store.Reads.ListByCanonicalPath(context.Background(), canonical)
	testutil.FailErr(t, "list after", err)
	if len(after) != len(before) {
		t.Fatalf("an ignored write scheduled a scan: %d -> %d", len(before), len(after))
	}
}

func TestCanceledDispatchReturnsClaimsWithoutWaitingForExpiry(t *testing.T) {
	clock := newTestClock()
	cadence, store, coord := newBlockingCadence(t, clock)
	dir := t.TempDir()
	seedNonEmptyProject(t, dir)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- cadence.BaselineRoot(ctx, dir) }()
	testutil.WaitFor(t, "a scan waits on the coordinator", func() bool { coord.mu.Lock(); defer coord.mu.Unlock(); return coord.waited > 0 })
	cancel()
	if err := <-done; err == nil {
		t.Fatal("canceled publication succeeded")
	}
	canonical, err := scanbase.CanonicalPath(dir)
	testutil.FailErr(t, "canonical root", err)
	rows, err := store.Series.ListSeriesForPath(t.Context(), canonical)
	testutil.FailErr(t, "inspect canceled claims", err)
	for _, row := range rows {
		if row.DispatchToken != "" || row.DueAt.IsZero() {
			t.Fatalf("claim stranded until expiry: %+v", row)
		}
	}
	scans, err := store.Reads.ListByCanonicalPath(t.Context(), canonical)
	testutil.FailErr(t, "list scans without a generation", err)
	if len(scans) != 0 {
		t.Fatalf("%d scans were enqueued without a generation", len(scans))
	}
}

func TestTerminalSettlementDoesNotPublishTheNextGeneration(t *testing.T) {
	clock := newTestClock()
	cadence, store := newTestCadence(t, clock)
	dir := t.TempDir()
	seedNonEmptyProject(t, dir)
	testutil.FailErr(t, "baseline", cadence.BaselineRoot(t.Context(), dir))
	_, err := cadence.RequestFull(t.Context(), dir, nil, api.ScanTriggerManual, scanbase.FullScanContext{})
	testutil.FailErr(t, "request scan", err)
	claimed, err := store.Runs.ClaimNext(t.Context())
	testutil.FailErr(t, "claim scan", err)
	won, err := store.Runs.MarkComplete(t.Context(), claimed, &scanoutput.Result{})
	testutil.FailErr(t, "complete scan", err)
	if !won {
		t.Fatal("completion lost")
	}
	completed, err := store.Reads.Get(t.Context(), claimed.ID)
	testutil.FailErr(t, "read completion", err)
	coord := &blockingCoordinator{CoordinatorImpl: cadence.Coordinator.(*scanbase.CoordinatorImpl), release: make(chan struct{})}
	cadence.Coordinator = coord
	ctx := t.Context()
	cadence.OnTerminal(ctx, *completed)
	if ctx.Err() != nil || coord.waited != 0 {
		t.Fatalf("terminal settlement started source preparation: error=%v calls=%d", ctx.Err(), coord.waited)
	}
	row, err := store.Series.GetSeries(t.Context(), claimed.CanonicalPath, claimed.ScannerID)
	testutil.FailErr(t, "read settled series", err)
	if row.ActiveScanID != "" || row.LastCompletedAt.IsZero() {
		t.Fatalf("terminal facts were not settled: %+v", row)
	}
}
