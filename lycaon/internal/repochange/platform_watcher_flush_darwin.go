//go:build darwin && cgo

package repochange

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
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
	if err != nil || !sentinelSharesVolume(rootResolved, resolved) {
		_ = os.RemoveAll(dir)
		return "", ""
	}
	return dir, resolved
}

func sentinelSharesVolume(a, b string) bool {
	if fn := SentinelDeviceCheckForTest.Load(); fn != nil {
		return (*fn)(a, b)
	}
	return sameFilesystemDevice(a, b)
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

// Flush waits until macOS fseventsd has delivered all events up to "now" into
// EventChannel/ResyncChannel. FSEventStreamFlushSync alone only flushes events
// fseventsd has already ingested from /dev/fsevents, so we require a filtered
// sentinel event in our private same-volume temp dir on the root's stream.
// When no sentinel covers every stream (cross-volume root or additional
// secondary streams), Flush reports SettleUnproven so authoritative callers
// fall back to direct content verification rather than trusting an unproven flush.
func (w *fseventsPlatformWatcher) Flush(ctx context.Context) SettleStatus {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return SettleUnsettled
	}
	pumps := slices.Clone(w.pumps)
	w.mu.Unlock()

	if w.sentinelResolved == "" || len(pumps) != 1 {
		return SettleUnproven
	}
	return w.flushViaSentinel(ctx, pumps[0])
}

func (w *fseventsPlatformWatcher) flushViaSentinel(ctx context.Context, sp fseventsStreamPump) SettleStatus {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return SettleUnsettled
	}
	w.sentinelSeq++
	token := fmt.Sprintf("s-%d", w.sentinelSeq)
	barrier := make(chan struct{})
	w.sentinels[token] = barrier
	w.mu.Unlock()

	sentinelPath := filepath.Join(w.sentinelDir, token)
	if err := os.Mkdir(sentinelPath, 0o700); err != nil {
		w.cancelSentinel(token)
		return SettleUnproven
	}
	_ = os.Remove(sentinelPath)

	// Non-blocking flush nudges fseventsd without waiting for fseventsLatency.
	sp.stream.Flush(false)

	select {
	case <-barrier:
		return SettleQuiet
	case <-w.done:
		w.cancelSentinel(token)
		return SettleUnsettled
	case <-ctx.Done():
		w.cancelSentinel(token)
		return SettleUnsettled
	}
}

func (w *fseventsPlatformWatcher) cancelSentinel(token string) {
	w.mu.Lock()
	delete(w.sentinels, token)
	w.mu.Unlock()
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
		// Loss applies to the whole stream, including private paths. Queue
		// one invalidation at the first loss, ahead of any released barriers.
		if event.Flags&(fsevents.MustScanSubDirs|fsevents.KernelDropped|fsevents.UserDropped|fsevents.EventIDsWrapped|fsevents.RootChanged) != 0 {
			if !sawResync {
				w.enqueue(fseventsDelivery{resync: true})
				sawResync = true
			}
			continue
		}
		if token, isSentinel := w.matchSentinelPath(event.Path); isSentinel {
			if token != "" {
				matched = append(matched, token)
			}
			continue
		}
		if translated := w.translate(event); translated.event.Op != 0 {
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
