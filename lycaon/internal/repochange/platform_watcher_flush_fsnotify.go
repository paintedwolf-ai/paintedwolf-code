//go:build !darwin || !cgo

package repochange

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// PlatformBarrierOrdered is true only on Linux where inotify queues sentinel
// events in strict FIFO order after earlier writes. Non-Linux fsnotify builds
// (including Darwin without cgo, BSDs, and Windows) lack that FIFO proof and
// fail closed to SettleUnproven.
const PlatformBarrierOrdered = runtime.GOOS == "linux"

// Flush emits a filtered sentinel event on the shared inotify stream and waits
// until fsnotifyMux.dispatch has routed all prior kernel events into w.events.
// Non-Linux fsnotify backends return SettleUnproven without claiming a quiet
// barrier; on Linux, if the sentinel dir cannot be established, Flush also
// returns SettleUnproven so callers fall back to direct content verification.
func (w *fsnotifyPlatformWatcher) Flush(ctx context.Context) SettleStatus {
	m := w.mux
	if !PlatformBarrierOrdered {
		m.mu.Lock()
		closed := w.closed || m.fw == nil
		m.mu.Unlock()
		if closed {
			return SettleUnsettled
		}
		return SettleUnproven
	}
	dir, status := m.ensureSentinel(w)
	if status != SettleQuiet {
		return status
	}
	m.mu.Lock()
	if w.closed || m.fw == nil {
		m.mu.Unlock()
		return SettleUnsettled
	}
	if m.sentinels == nil {
		m.sentinels = make(map[string]chan SettleStatus)
	}
	m.sentinelSeq++
	token := fmt.Sprintf("s-%d", m.sentinelSeq)
	barrier := make(chan SettleStatus, 1)
	m.sentinels[token] = barrier
	m.mu.Unlock()

	sentinelPath := filepath.Join(dir, token)
	if err := os.Mkdir(sentinelPath, 0o700); err != nil {
		m.cancelSentinel(token)
		return SettleUnproven
	}
	_ = os.Remove(sentinelPath)

	select {
	case status := <-barrier:
		return status
	case <-ctx.Done():
		m.cancelSentinel(token)
		return SettleUnsettled
	}
}

func (m *fsnotifyMux) ensureSentinel(w *fsnotifyPlatformWatcher) (string, SettleStatus) {
	m.ops.Lock()
	defer m.ops.Unlock()
	if w.closed || m.fw == nil {
		return "", SettleUnsettled
	}
	if deny := SentinelDeviceCheckForTest.Load(); deny != nil && !(*deny)(m.sentinelDir, m.sentinelDir) {
		return "", SettleUnproven
	}
	if m.sentinelDir != "" {
		if !m.fw.Has(m.sentinelStream) {
			return "", SettleUnproven
		}
		return m.sentinelDir, SettleQuiet
	}
	dir, err := os.MkdirTemp("", "pw-inotify-barrier-*")
	if err != nil {
		return "", SettleUnproven
	}
	stream := streamPath(dir)
	if _, err := m.fw.Add(stream); err != nil {
		_ = os.RemoveAll(dir)
		return "", SettleUnproven
	}
	m.mu.Lock()
	m.sentinelDir = dir
	m.sentinelStream = stream
	m.mu.Unlock()
	return dir, SettleQuiet
}

func (m *fsnotifyMux) cancelSentinel(token string) {
	m.mu.Lock()
	delete(m.sentinels, token)
	m.mu.Unlock()
}

func (m *fsnotifyMux) handleSentinelEventLocked(name string) bool {
	if m.sentinelStream == "" {
		return false
	}
	clean := filepath.Clean(name)
	if clean != m.sentinelStream && !strings.HasPrefix(clean, m.sentinelStream+string(filepath.Separator)) {
		return false
	}
	if clean != m.sentinelStream {
		token := filepath.Base(clean)
		if ch, ok := m.sentinels[token]; ok {
			delete(m.sentinels, token)
			ch <- SettleQuiet
		}
	}
	return true
}

func (m *fsnotifyMux) interruptSentinelsLocked(status SettleStatus) {
	for token, ch := range m.sentinels {
		delete(m.sentinels, token)
		ch <- status
	}
}
