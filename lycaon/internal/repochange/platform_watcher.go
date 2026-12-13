package repochange

import (
	"context"

	"github.com/fsnotify/fsnotify"
)

// platformWatcher is the fsnotify surface the registry needs, so macOS can use
// recursive FSEvents instead of kqueue's descriptor-per-entry watches.
type platformWatcher interface {
	Add(string) error
	Remove(string) error
	Close() error
	WatchList() []string
	HasWatch(string) bool
	EventChannel() <-chan fsnotify.Event
	ResyncChannel() <-chan struct{}
	ErrorChannel() <-chan error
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
	// SettleUnproven means a watcher exists for the root, but no sentinel
	// barrier covers every stream (e.g. a cross-volume root, secondary
	// FSEvents stream, or faulted stream). Authoritative callers must verify
	// admitted content directly; ordinary callers may fall back to WaitQuiet.
	SettleUnproven
	// SettleUnsettled means the barrier or expedited delivery wait timed out
	// or was canceled before settling; authoritative callers must fail closed.
	SettleUnsettled
	// SettleBarrierTimedOut means the platform watcher daemon did not echo its
	// sentinel before the settle deadline while the caller context remained
	// live and in-process observer delivery was not blocked. Callers must not
	// trust incremental deltas and should verify admitted content directly.
	SettleBarrierTimedOut
)

// flushingPlatformWatcher is implemented by platform watchers that can flush
// events up to "now" into EventChannel/ResyncChannel on demand.
type flushingPlatformWatcher interface {
	Flush(ctx context.Context) SettleStatus
}
