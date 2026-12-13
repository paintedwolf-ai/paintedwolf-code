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
	for _, event := range batch {
		if translated := w.translate(event); translated.resync || translated.event.Op != 0 {
			w.enqueue(translated)
		}
	}
}
