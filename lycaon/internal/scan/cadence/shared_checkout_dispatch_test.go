package cadence

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestDispatchRootRecordsClaimAndUnchangedDecisionsWhileReusingSharedSnapshot(t *testing.T) {
	clock := newTestClock()
	cadence, store := newTestCadence(t, clock)
	ctx := t.Context()

	rawDir := t.TempDir()
	canonical, err := scanbase.CanonicalPath(rawDir)
	testutil.FailErr(t, "canonical root", err)
	testutil.FailErr(t, "seed main.go", os.WriteFile(filepath.Join(canonical, "main.go"), []byte("package main\n"), 0o600))
	testutil.FailErr(t, "seed readme.md", os.WriteFile(filepath.Join(canonical, "README.md"), []byte("docs v1\n"), 0o600))
	repochangetest.Watch(t, canonical)

	snapshots := cadence.Coordinator.SnapshotStore()
	privA := t.TempDir()
	testutil.FailErr(t, "seed privA", os.WriteFile(filepath.Join(privA, "a.go"), []byte("package a\n"), 0o600))
	repochangetest.Watch(t, privA)

	// Project A warms the shared root's snapshot before cadence runs.
	_, err = snapshots.Ensure(ctx, sourcesnapshot.Request{
		Roots: []sourcesnapshot.Root{{Path: canonical}, {Path: privA}},
	})
	testutil.FailErr(t, "warm project A snapshot", err)
	beforeBaseline := snapshots.Metrics()

	var logBuf bytes.Buffer
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	testutil.FailErr(t, "baseline root", cadence.BaselineRoot(ctx, canonical))
	requireSeriesBased(t, cadence, canonical)
	afterBaseline := snapshots.Metrics()
	if repochange.PlatformBarrierOrdered {
		if afterBaseline.Surveys != beforeBaseline.Surveys {
			t.Fatalf("baseline over covered root ran %d extra physical surveys", afterBaseline.Surveys-beforeBaseline.Surveys)
		}
	} else {
		if got := afterBaseline.Surveys - beforeBaseline.Surveys; got != 1 {
			t.Fatalf("unproven baseline ran %d surveys, want 1 (direct content survey without trusted delta reuse)", got)
		}
		if got := afterBaseline.ConfirmRuns - beforeBaseline.ConfirmRuns; got != 1 {
			t.Fatalf("unproven baseline ran %d confirm passes, want 1", got)
		}
	}

	// Queue an unchanged notification (same file content) so dispatchRoot exercises the unchanged decision path.
	testutil.FailErr(t, "note unchanged write", noteCadenceWrites(ctx, cadence, canonical, []string{"main.go"}))
	clock.Advance(time.Minute)
	cadence.Tick(ctx)

	afterUnchanged := snapshots.Metrics()
	if repochange.PlatformBarrierOrdered {
		if afterUnchanged.Surveys != afterBaseline.Surveys {
			t.Fatalf("unchanged cadence dispatch ran %d extra surveys", afterUnchanged.Surveys-afterBaseline.Surveys)
		}
	} else {
		if got := afterUnchanged.Surveys - afterBaseline.Surveys; got != 1 {
			t.Fatalf("unproven unchanged dispatch ran %d surveys, want 1", got)
		}
		if got := afterUnchanged.ConfirmRuns - afterBaseline.ConfirmRuns; got != 1 {
			t.Fatalf("unproven unchanged dispatch ran %d confirm passes, want 1", got)
		}
	}
	scansAfterUnchanged, err := store.Reads.ListByCanonicalPath(ctx, canonical)
	testutil.FailErr(t, "list scans after unchanged", err)
	if len(scansAfterUnchanged) != 0 {
		t.Fatalf("unchanged dispatch enqueued %d scans, want 0", len(scansAfterUnchanged))
	}

	// Verify unchanged dispatch settled without rearming (a follow-up tick does zero work).
	clock.Advance(time.Minute)
	cadence.Tick(ctx)
	afterQuietTick := snapshots.Metrics()
	if afterQuietTick.Surveys != afterUnchanged.Surveys || afterQuietTick.ConfirmRuns != afterUnchanged.ConfirmRuns {
		t.Fatalf("follow-up tick after unchanged dispatch did extra work: %+v -> %+v", afterUnchanged, afterQuietTick)
	}

	logs := logBuf.String()
	for _, token := range []string{"state=claimed", "claim_token=", "series_count=", "state=unchanged", "snapshot_id="} {
		if !strings.Contains(logs, token) {
			t.Fatalf("dispatch logs missing %q:\n%s", token, logs)
		}
	}

	// Genuine source edit still dispatches scanner runs.
	testutil.FailErr(t, "modify main.go", os.WriteFile(filepath.Join(canonical, "main.go"), []byte("package main\nfunc changed() {}\n"), 0o600))
	testutil.FailErr(t, "note real write", noteCadenceWrites(ctx, cadence, canonical, []string{"main.go"}))
	clock.Advance(time.Minute)
	cadence.Tick(ctx)

	scansAfterChange, err := store.Reads.ListByCanonicalPath(ctx, canonical)
	testutil.FailErr(t, "list scans after change", err)
	if len(scansAfterChange) == 0 {
		t.Fatal("genuine source change did not enqueue scanner runs")
	}
}

// Keep the folder alive across cleanup so only the fixture can release its stream.
func TestSnapshotWatchEndsWithCadence(t *testing.T) {
	root, err := scanbase.CanonicalPath(t.TempDir())
	testutil.FailErr(t, "canonical root", err)
	testutil.FailErr(t, "seed source", os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\n"), 0o600))
	t.Run("publish", func(t *testing.T) {
		cadence, _ := newTestCadence(t, newTestClock())
		_, _, err := cadence.Coordinator.PublishSourceGeneration(t.Context(), root)
		testutil.FailErr(t, "publish source", err)
		if coverage := repochange.Coverage(root); !coverage.Watching {
			t.Fatalf("publication did not bind the folder: %+v", coverage)
		}
	})
	if coverage := repochange.Coverage(root); coverage.Watching {
		t.Fatalf("the watch survived fixture cleanup: %+v", coverage)
	}
}
