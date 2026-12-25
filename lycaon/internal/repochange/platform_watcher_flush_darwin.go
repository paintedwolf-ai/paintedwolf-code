//go:build darwin && cgo

package repochange

import (
	"context"

	"github.com/fsnotify/fsevents"
)

// Flush reports SettleUnproven on Darwin because macOS fseventsd does not
// guarantee causal FIFO ordering across batches under load.
// worktreeWatcher.flushStatus still synchronizes through w.syncCh and
// SettleStatus still expedites in-process debouncer delivery so blocked
// observers, shutdown, stream errors, and cancellation fail closed.
func (w *fseventsPlatformWatcher) Flush(_ context.Context) SettleStatus {
	w.mu.Lock()
	closed := w.closed
	w.mu.Unlock()
	if closed {
		return SettleUnsettled
	}
	return SettleUnproven
}

func (w *fseventsPlatformWatcher) drainStream(stream *fsevents.EventStream) bool {
	for {
		select {
		case batch, ok := <-stream.Events:
			if !ok {
				return false
			}
			w.enqueueBatch(batch)
		default:
			return true
		}
	}
}

func (w *fseventsPlatformWatcher) enqueueBatch(batch []fsevents.Event) {
	sawResync := false
	for _, event := range batch {
		// Loss applies to the whole stream, and a mount changes everything
		// below its folder. Queue one invalidation at the first in the batch.
		if event.Flags&(fsevents.MustScanSubDirs|fsevents.KernelDropped|fsevents.UserDropped|fsevents.EventIDsWrapped|fsevents.RootChanged|fsevents.Mount|fsevents.Unmount) != 0 {
			if !sawResync {
				w.enqueue(fseventsDelivery{resync: true})
				sawResync = true
			}
			continue
		}
		if w.opening.covers(event.Path) {
			continue
		}
		if translated := w.translate(event); translated.event.Op != 0 {
			w.enqueue(translated)
		}
	}
}

// FSEvents can deliver the settle marker ahead of an earlier create, unlink or
// rename.
const settleMarkerOrdered = false
