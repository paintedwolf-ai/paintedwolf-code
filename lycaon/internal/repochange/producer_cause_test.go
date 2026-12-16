package repochange

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/observability"
)

type syncedLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncedLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncedLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestProducerCausePreservesDistinctAndMixedCausesAndRedactsPaths(t *testing.T) {
	buf := &syncedLogBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(observability.NewRedactingHandler(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))))
	t.Cleanup(func() { slog.SetDefault(prev) })

	root := t.TempDir()
	var mu sync.Mutex
	var events []Event
	stop := RegisterObserver(func(_ context.Context, ev Event) {
		if physicalDir(ev.ProjectDir) == physicalDir(root) {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
		}
	})
	defer stop()

	d := newDebouncer(15 * time.Millisecond)
	defer func() { _ = d.retire(context.Background()) }()

	// Single cause: opening bind
	done1 := d.NotifyWorktreeChangesWithCause(t.Context(), root, []WorktreeChange{{Path: ".", Kind: WorktreeChangeResync}}, SourceWatcher, CauseOpeningBind)
	<-done1

	// Equal path, different producer: mutation resync
	done2 := d.NotifyWorktreeChangesWithCause(t.Context(), root, []WorktreeChange{{Path: ".", Kind: WorktreeChangeResync}}, SourceMutation, CauseMutationResync)
	<-done2

	// Mixed burst: watcher event + coverage resync
	d.NotifyWorktreeChangesWithCause(t.Context(), root, []WorktreeChange{{Path: "status.md", Kind: WorktreeChangeContent}}, SourceWatcher, CauseWatcherEvent)
	done3 := d.NotifyWorktreeChangesWithCause(t.Context(), root, []WorktreeChange{{Path: ".", Kind: WorktreeChangeResync}}, SourceWatcher, CauseCoverageResync)
	<-done3

	// Second resync folding after-events: resync A -> ordinary B -> resync A must stay mixed.
	dLong := newDebouncer(500 * time.Millisecond)
	defer func() { _ = dLong.retire(context.Background()) }()
	dLong.NotifyWorktreeChangesWithCause(t.Context(), root, []WorktreeChange{{Path: ".", Kind: WorktreeChangeResync}}, SourceWatcher, CauseOpeningBind)
	dLong.NotifyWorktreeChangesWithCause(t.Context(), root, []WorktreeChange{{Path: "status.md", Kind: WorktreeChangeContent}}, SourceMutation, CauseMutationEvent)
	done4 := dLong.NotifyWorktreeChangesWithCause(t.Context(), root, []WorktreeChange{{Path: ".", Kind: WorktreeChangeResync}}, SourceWatcher, CauseOpeningBind)
	dLong.flush(t.Context())
	<-done4

	// Cap collapse after ordinary input must stay identifiable as debounce_collapse (not generic mixed).
	dCap := newDebouncer(500 * time.Millisecond)
	dCap.maxPaths = 3
	defer func() { _ = dCap.retire(context.Background()) }()
	dCap.NotifyWorktreeChangesWithCause(t.Context(), root, []WorktreeChange{
		{Path: "a.txt", Kind: WorktreeChangeContent},
		{Path: "b.txt", Kind: WorktreeChangeContent},
		{Path: "c.txt", Kind: WorktreeChangeContent},
	}, SourceWatcher, CauseWatcherEvent)
	done5 := dCap.NotifyWorktreeChangesWithCause(t.Context(), root, []WorktreeChange{
		{Path: "d.txt", Kind: WorktreeChangeContent},
	}, SourceWatcher, CauseWatcherEvent)
	dCap.flush(t.Context())
	<-done5

	mu.Lock()
	got := append([]Event(nil), events...)
	mu.Unlock()
	if len(got) != 5 {
		t.Fatalf("got %d events, want 5", len(got))
	}
	if got[0].ProducerCause != CauseOpeningBind || got[1].ProducerCause != CauseMutationResync || got[2].ProducerCause != CauseMixed {
		t.Fatalf("causes[0:3] = [%q %q %q], want [%q %q %q]", got[0].ProducerCause, got[1].ProducerCause, got[2].ProducerCause, CauseOpeningBind, CauseMutationResync, CauseMixed)
	}
	if got[3].ProducerCause != CauseMixed {
		t.Fatalf("resync A -> ordinary B -> resync A cause = %q, want %q", got[3].ProducerCause, CauseMixed)
	}
	if got[4].ProducerCause != CauseDebounceCollapse || !got[4].DebounceCollapsed {
		t.Fatalf("cap collapse event = {cause:%q collapsed:%v}, want {%q true}", got[4].ProducerCause, got[4].DebounceCollapsed, CauseDebounceCollapse)
	}
	if strings.Contains(buf.String(), root) {
		t.Fatalf("repochange publication log leaked raw root path")
	}
}

func TestWatcherErrorDiagnosticsUseBoundedClassAndRedactPath(t *testing.T) {
	buf := &syncedLogBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(observability.NewRedactingHandler(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))))
	t.Cleanup(func() { slog.SetDefault(prev) })

	root := t.TempDir()
	secretSubpath := filepath.Join(root, "private-tenant-workspace", "nested", ".env")
	wrappedErr := fmt.Errorf("inotify add watch: %w", &os.PathError{
		Op:   "open",
		Path: secretSubpath,
		Err:  syscall.EACCES,
	})

	d := newDebouncer(10 * time.Millisecond)
	t.Cleanup(func() { _ = d.retire(context.Background()) })
	w := &worktreeWatcher{
		root:     root,
		debounce: d,
	}

	var mu sync.Mutex
	var events []Event
	stop := RegisterObserver(func(_ context.Context, ev Event) {
		if physicalDir(ev.ProjectDir) == physicalDir(root) {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
		}
	})
	defer stop()

	w.handleWatcherError(t.Context(), wrappedErr)
	if err := d.retire(t.Context()); err != nil {
		t.Fatalf("retire debouncer: %v", err)
	}

	w.mu.Lock()
	faulted := w.faulted
	streamErrors := w.streamErrors
	w.mu.Unlock()
	if !faulted || streamErrors != 1 {
		t.Fatalf("recovery state: faulted=%v streamErrors=%d, want true and 1", faulted, streamErrors)
	}

	mu.Lock()
	gotEvents := append([]Event(nil), events...)
	mu.Unlock()
	if len(gotEvents) == 0 || gotEvents[0].ProducerCause != CauseWatcherDrop {
		t.Fatalf("expected resync event with CauseWatcherDrop, got %+v", gotEvents)
	}

	rawLog := buf.String()
	if strings.Contains(rawLog, root) || strings.Contains(rawLog, "private-tenant-workspace") || strings.Contains(rawLog, secretSubpath) {
		t.Fatalf("watcher error diagnostic leaked raw path: %s", rawLog)
	}
	var sawRecord bool
	for _, line := range strings.Split(strings.TrimSpace(rawLog), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("decode log line: %v", err)
		}
		if rec["msg"] == "worktree watcher coverage interrupted" {
			sawRecord = true
			if rec["error_class"] != "permission_denied" {
				t.Fatalf("error_class = %v, want permission_denied", rec["error_class"])
			}
			if rec["root_hash"] != observability.OpaqueRootHash(root) {
				t.Fatalf("root_hash = %v, want %q", rec["root_hash"], observability.OpaqueRootHash(root))
			}
		}
	}
	if !sawRecord {
		t.Fatalf("missing worktree watcher coverage interrupted log record in: %s", rawLog)
	}
	if got := watchErrorClass(fmt.Errorf("wrap: %w", &os.PathError{Op: "stat", Path: secretSubpath, Err: syscall.EIO})); got != "path_error" {
		t.Fatalf("watchErrorClass(wrapped PathError EIO) = %q, want path_error", got)
	}
	if got := watchErrorClass(syscall.ENOSPC); got != "watch_limit" {
		t.Fatalf("watchErrorClass(ENOSPC) = %q, want watch_limit", got)
	}
}
