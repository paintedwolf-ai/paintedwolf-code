package progress

import (
	"context"

	"github.com/lycaon/lycaon/internal/observerset"
)

// WriteEvent is emitted after a progress write commits. Before and After carry
// the immutable snapshots from the committed transition.
type WriteEvent struct {
	SessionID string
	Before    Snapshot
	After     Snapshot
}

// WriteObserver runs after a successful progress write (revision bump, SSE, etc.).
type WriteObserver func(ctx context.Context, evt WriteEvent)

var writeObservers observerset.Set[WriteObserver]

// RegisterWriteObserver attaches a post-write hook and returns its release.
// The registry is process-wide: a host that never releases its hook keeps its
// whole object graph reachable after shutdown.
func RegisterWriteObserver(obs WriteObserver) func() {
	if obs == nil {
		return func() {}
	}
	return writeObservers.Add(obs)
}

// NotifyWriteObservers invokes registered observers after a write lands.
func NotifyWriteObservers(ctx context.Context, evt WriteEvent) {
	for observe := range writeObservers.All() {
		observe(ctx, evt)
	}
}
