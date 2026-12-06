package sourceapi

import (
	"context"
	"database/sql"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type recordingSourceSink struct {
	mu     sync.Mutex
	events []wire.SourceChangesEvent
}

func (r *recordingSourceSink) SourceChanged(_ context.Context, event wire.SourceChangesEvent) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, event)
	return nil
}

func (r *recordingSourceSink) SourceChangedTx(_ context.Context, _ *sql.Tx, event wire.SourceChangesEvent) error {
	return r.SourceChanged(context.Background(), event)
}

func (*recordingSourceSink) Deliver() {}

func (r *recordingSourceSink) snapshot() []wire.SourceChangesEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]wire.SourceChangesEvent, len(r.events))
	copy(out, r.events)
	return out
}

func TestWatchCoverageNotificationCoversRootFailureSeedingLimitRecoveryDedupeAndScope(t *testing.T) {
	sink := &recordingSourceSink{}
	t.Cleanup(sourcefeed.Bind(sink))

	var mu sync.Mutex
	covByRoot := map[string]repochange.WatchCoverage{}
	setCov := func(root string, c repochange.WatchCoverage) {
		mu.Lock()
		defer mu.Unlock()
		covByRoot[root] = c
	}
	getCov := func(root string) repochange.WatchCoverage {
		mu.Lock()
		defer mu.Unlock()
		return covByRoot[root]
	}

	server := newSourceHandlerFixture(t, func(d *Deps) {
		d.WatchNeedsSeed = func(string) bool { return false }
		d.CatalogSnapshot = func(context.Context, string, []sourcecatalog.Root) (sourcecatalog.Snapshot, error) {
			return sourcecatalog.Snapshot{}, nil
		}
	})
	server.Watch.CoverageForRoot = getCov

	rootA := t.TempDir()
	rootB := t.TempDir()
	projA, err := projecttest.CreateWithRoot(t.Context(), server.Watch.ProjectRegistry, rootA)
	testutil.FailErr(t, "create project A", err)
	projB, err := projecttest.CreateWithRoot(t.Context(), server.Watch.ProjectRegistry, rootB)
	testutil.FailErr(t, "create project B", err)

	// 1. Root enrollment failure (ENOSPC on root: Watching=true, Truncated=1, WatchLimit=true)
	//    must emit one project-scoped resync event for projA only.
	setCov(rootA, repochange.WatchCoverage{Root: rootA, Watching: true, Truncated: 1, WatchLimit: true})
	setCov(rootB, repochange.WatchCoverage{Root: rootB, Watching: true, Complete: true})
	if !server.Watch.publishWatchCoverageChanges(t.Context(), projA) {
		t.Fatal("expected resync notification on initial root enrollment ENOSPC")
	}
	// Healthy initial state on projB must NOT emit a redundant resync.
	if server.Watch.publishWatchCoverageChanges(t.Context(), projB) {
		t.Fatal("unexpected resync notification for healthy initial project B")
	}
	events := sink.snapshot()
	if len(events) != 1 {
		t.Fatalf("got %d events, want 1", len(events))
	}
	if events[0].ProjectID != projA.ID || events[0].WorkspaceID != projA.WorkspaceID() || !events[0].Resync {
		t.Fatalf("unexpected event scope/resync: %+v", events[0])
	}

	// 2. Duplicate unchanged degraded coverage must NOT spam notifications.
	if server.Watch.publishWatchCoverageChanges(t.Context(), projA) {
		t.Fatal("expected duplicate unchanged degraded coverage to be suppressed")
	}
	if got := len(sink.snapshot()); got != 1 {
		t.Fatalf("duplicate coverage emitted event: got %d, want 1", got)
	}

	// 3. Background seeding hits ENOSPC on additional subdirectories (Truncated 1 -> 56):
	//    meaningful transition must emit a scoped resync event.
	setCov(rootA, repochange.WatchCoverage{Root: rootA, Watching: true, Truncated: 56, WatchLimit: true})
	if !server.Watch.publishWatchCoverageChanges(t.Context(), projA) {
		t.Fatal("expected resync notification when background seeding hit watch limit")
	}
	if got := len(sink.snapshot()); got != 2 {
		t.Fatalf("got %d events after seeding ENOSPC, want 2", got)
	}

	// 4. Recovery back to live (Truncated=0, WatchLimit=false):
	//    meaningful transition must emit a scoped resync event so UI clears the banner.
	setCov(rootA, repochange.WatchCoverage{Root: rootA, Watching: true, Complete: true, Truncated: 0, WatchLimit: false})
	if !server.Watch.publishWatchCoverageChanges(t.Context(), projA) {
		t.Fatal("expected resync notification on recovery to live coverage")
	}
	events = sink.snapshot()
	if len(events) != 3 {
		t.Fatalf("got %d events after recovery, want 3", len(events))
	}
	for _, ev := range events {
		if ev.ProjectID != projA.ID {
			t.Fatalf("cross-project scope leak: got event for %q, want only %q", ev.ProjectID, projA.ID)
		}
	}

	// 5. Subsequent unchanged live coverage must remain silent (no spam).
	if server.Watch.publishWatchCoverageChanges(t.Context(), projA) {
		t.Fatal("expected unchanged recovered live coverage to be suppressed")
	}
	if got := len(sink.snapshot()); got != 3 {
		t.Fatalf("unchanged live coverage emitted event: got %d, want 3", got)
	}
}
