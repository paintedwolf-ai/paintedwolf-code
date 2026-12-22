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
	// SettleUnproven means a healthy watcher exists for the root and in-process
	// delivery succeeded, but the platform stream cannot prove causal
	// filesystem order (e.g. macOS FSEvents, cross-volume root, or secondary
	// stream). Callers requiring exactness must verify admitted content
	// directly rather than trusting incremental deltas.
	SettleUnproven
	// SettleInterrupted means a watcher exists for the root and in-process
	// delivery succeeded, but the stream is faulted or observed a stream error
	// during flush or drain. Callers requiring exactness must fail closed to
	// direct content verification, and setup checks must reject the stream.
	SettleInterrupted
	// SettleUnsettled means the barrier or expedited delivery wait timed out
	// or was canceled before settling; authoritative callers must fail closed.
	SettleUnsettled
	// SettleStatusCount is the exclusive upper bound of defined SettleStatus
	// values; keep it last so domain guards cover new statuses automatically.
	SettleStatusCount
)

// flushingPlatformWatcher is implemented by platform watchers that can flush
// events up to "now" into EventChannel/ResyncChannel on demand.
type flushingPlatformWatcher interface {
	Flush(ctx context.Context) SettleStatus
}
