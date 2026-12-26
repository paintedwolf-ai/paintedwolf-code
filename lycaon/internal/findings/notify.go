package findings

import (
	"context"

	"github.com/lycaon/lycaon/internal/observerset"
)

// AppendEvent is emitted after a record_finding append lands.
type AppendEvent struct {
	SessionID string
}

// AppendObserver runs after a successful findings append.
type AppendObserver func(ctx context.Context, evt AppendEvent)

var appendObservers observerset.Set[AppendObserver]

// RegisterAppendObserver attaches a post-append hook (revision bump, SSE, etc.)
// and returns its release. The registry is process-wide: a host that never
// releases its hook keeps its whole object graph reachable after shutdown.
func RegisterAppendObserver(obs AppendObserver) func() {
	if obs == nil {
		return func() {}
	}
	return appendObservers.Add(obs)
}

// NotifyAppendObservers invokes registered observers after an append lands.
func NotifyAppendObservers(ctx context.Context, evt AppendEvent) {
	for observe := range appendObservers.All() {
		observe(ctx, evt)
	}
}
