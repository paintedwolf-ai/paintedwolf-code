package cadence

import (
	"context"
	"sync"
	"testing"

	scanbase "github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/internal/testutil/snapshottest"
)

// newTestCoordinator binds scans to published source snapshots.
func newTestCoordinator(t *testing.T, store *scanbase.SQLStore, head scanbase.HeadSHAReader) *scanbase.CoordinatorImpl {
	t.Helper()
	return scanbase.NewCoordinator(store, head, snapshottest.Open(t, store.DB(), t.TempDir()))
}

// blockingCoordinator blocks publication until explicitly released.
type blockingCoordinator struct {
	*scanbase.CoordinatorImpl
	mu      sync.Mutex
	release chan struct{}
	waited  int
}

func (b *blockingCoordinator) PublishSourceGeneration(ctx context.Context, canonical string) (sourcesnapshot.Snapshot, string, error) {
	b.mu.Lock()
	b.waited++
	release := b.release
	b.mu.Unlock()
	select {
	case <-release:
		return b.CoordinatorImpl.PublishSourceGeneration(ctx, canonical)
	case <-ctx.Done():
		return sourcesnapshot.Snapshot{}, "", ctx.Err()
	}
}

func newBlockingCadence(t *testing.T, clock *testClock) (*Service, *scanbase.SQLStore, *blockingCoordinator) {
	t.Helper()
	cadence, store := newTestCadence(t, clock)
	coord := &blockingCoordinator{CoordinatorImpl: cadence.Coordinator.(*scanbase.CoordinatorImpl), release: make(chan struct{})}
	cadence.Coordinator = coord
	return cadence, store, coord
}
