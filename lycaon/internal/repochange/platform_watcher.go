package repochange

import (
	"context"
	"sync/atomic"

	"github.com/fsnotify/fsnotify"

	"github.com/lycaon/lycaon/internal/descriptors"
)

// PlatformWatcher is the fsnotify surface the registry needs, so macOS can use
// recursive FSEvents instead of kqueue's descriptor-per-entry watches.
type PlatformWatcher interface {
	Add(string) error
	Remove(string) error
	Close() error
	WatchList() []string
	HasWatch(string) bool
	EventChannel() <-chan fsnotify.Event
	ResyncChannel() <-chan struct{}
	ErrorChannel() <-chan error
}

// deliveryProven reports whether watcher misses no change without saying so. A
// watcher that answers for itself speaks for its own stream, as its barrier does.
func deliveryProven(watcher PlatformWatcher) bool {
	if w, ok := watcher.(interface{ DeliveryProven() bool }); ok {
		return w.DeliveryProven()
	}
	return PlatformBarrierOrdered
}

// watchesRecursively reports whether one registration of the root observes every
// folder below it. A watcher can say so on a platform whose own streams do not.
func watchesRecursively(watcher PlatformWatcher) bool {
	if w, ok := watcher.(interface{ Recursive() bool }); ok {
		return w.Recursive()
	}
	return descriptors.RecursiveWatch
}

// WatcherFactoryForTest returns nil for roots using the platform stream.
var WatcherFactoryForTest atomic.Pointer[func(string) PlatformWatcher]

func openPlatformWatcher(root string) (PlatformWatcher, error) {
	if factory := WatcherFactoryForTest.Load(); factory != nil {
		if w := (*factory)(root); w != nil {
			return w, nil
		}
	}
	return newPlatformWatcher(root)
}

// SettleStatus reports the outcome of a watcher barrier and debouncer delivery.
type SettleStatus int

const (
	// SettleQuiet means every watched stream proved delivery up to "now" via
	// a sentinel barrier and every debounced burst for the root has finished
	// delivering to observers.
	SettleQuiet SettleStatus = iota
	// SettleUnwatched means no watcher exists for the root, so no platform
	// event can be in flight and none can be proven delivered; any locally
	// notified bursts for the root were still expedited and delivered.
	SettleUnwatched
	// SettleUnproven means a watcher exists for the root and in-process
	// delivery succeeded, but the platform stream cannot prove causal
	// filesystem order (e.g. macOS FSEvents, cross-volume root, secondary
	// stream, or faulted stream). Callers requiring exactness must verify
	// admitted content directly rather than trusting incremental deltas.
	SettleUnproven
	// SettleUnsettled means the barrier or expedited delivery wait timed out
	// or was canceled before settling; authoritative callers must fail closed.
	SettleUnsettled
)

// flushingPlatformWatcher is implemented by platform watchers that can flush
// events up to "now" into EventChannel/ResyncChannel on demand.
type flushingPlatformWatcher interface {
	Flush(ctx context.Context) SettleStatus
}
