//go:build darwin && cgo

package repochange

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/fsnotify/fsevents"
)

// setupFSEventsSentinel creates a private temp directory outside the user's
// tree on the same volume as rootResolved so sentinel events share the exact
// kernel /dev/fsevents FIFO stream as rootResolved.
func setupFSEventsSentinel(rootResolved string) (string, string) {
	dir, err := os.MkdirTemp("", "pw-fsevents-barrier-*")
	if err != nil {
		return "", ""
	}
	resolved, err := resolveWatchPath(dir)
	if err != nil || !checkSentinelDevice(rootResolved, resolved, sameFilesystemDevice) {
		_ = os.RemoveAll(dir)
		return "", ""
	}
	return dir, resolved
}

func sameFilesystemDevice(a, b string) bool {
	var sa, sb syscall.Stat_t
	if err := syscall.Stat(a, &sa); err != nil {
		return false
	}
	if err := syscall.Stat(b, &sb); err != nil {
		return false
	}
	return sa.Dev == sb.Dev
}

// Flush reports SettleUnproven on Darwin because macOS fseventsd does not
// guarantee causal FIFO ordering across batches under load, even when a
// sentinel echoes. worktreeWatcher.flushStatus still synchronizes through
// w.syncCh and SettleStatus still expedites in-process debouncer delivery so
// blocked observers, shutdown, stream errors, and cancellation fail closed.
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
	var matched []string
	sawResync := false
	for _, event := range batch {
		if token, isSentinel := w.matchSentinelPath(event.Path); isSentinel {
			if token != "" && event.Flags&fsevents.ItemCreated != 0 {
				matched = append(matched, token)
			}
			if event.Flags&(fsevents.MustScanSubDirs|fsevents.KernelDropped|fsevents.UserDropped|fsevents.EventIDsWrapped|fsevents.RootChanged) != 0 {
				sawResync = true
				w.enqueue(fseventsDelivery{resync: true})
			}
			continue
		}
		if translated := w.translate(event); translated.resync || translated.event.Op != 0 {
			if translated.resync {
				sawResync = true
			}
			w.enqueue(translated)
		}
	}
	if sawResync || len(matched) > 0 {
		w.releaseSentinels(matched, sawResync)
	}
}

// matchSentinelPath filters all events under the private sentinel directory so
// barrier writes never surface as user worktree changes.
func (w *fseventsPlatformWatcher) matchSentinelPath(raw string) (string, bool) {
	if w.sentinelResolved == "" {
		return "", false
	}
	physical := filepath.Clean(raw)
	rel, ok := relativeToRoot(w.sentinelResolved, physical)
	if !ok {
		return "", false
	}
	if rel == "." || strings.Contains(rel, string(filepath.Separator)) {
		return "", true
	}
	return rel, true
}

func (w *fseventsPlatformWatcher) releaseSentinels(tokens []string, all bool) {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	released := false
	if all {
		for token, barrier := range w.sentinels {
			delete(w.sentinels, token)
			w.barriers = append(w.barriers, barrier)
			released = true
		}
	} else {
		for _, token := range tokens {
			if barrier, ok := w.sentinels[token]; ok {
				delete(w.sentinels, token)
				w.barriers = append(w.barriers, barrier)
				released = true
			}
		}
	}
	w.mu.Unlock()
	if released {
		select {
		case w.wake <- struct{}{}:
		default:
		}
	}
}
