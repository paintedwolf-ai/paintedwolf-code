package repochange

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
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

// The producer comes from the sources of the changes, except where a resync or
// a collapse has a reason that no source names.
func TestProducerNamesWhereABurstComesFromWithoutItsPaths(t *testing.T) {
	buf := &syncedLogBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(observability.NewRedactingHandler(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))))
	t.Cleanup(func() { slog.SetDefault(prev) })

	resync := []WorktreeChange{{Path: ".", Kind: WorktreeChangeResync}}
	edit := func(path string) []WorktreeChange {
		return []WorktreeChange{{Path: path, Kind: WorktreeChangeContent}}
	}
	type report struct {
		changes []WorktreeChange
		source  Source
		cause   ProducerCause
	}
	for want, reports := range map[Producer][]report{
		ProducerWatcherEvent:    {{edit("a"), SourceWatcher, ""}, {edit("b"), SourceWatcher, ""}},
		ProducerMutationEvent:   {{edit("a"), SourceMutation, ""}},
		ProducerGitHostEvent:    {{edit("a"), SourceGitHost, ""}},
		ProducerMixed:           {{edit("a"), SourceMutation, ""}, {edit("b"), SourceWatcher, ""}},
		ProducerWatcherResync:   {{edit("a"), SourceWatcher, ""}, {resync, SourceWatcher, ""}},
		ProducerMutationResync:  {{resync, SourceMutation, ""}},
		ProducerOpeningBind:     {{resync, SourceWatcher, CauseOpeningBind}, {edit("a"), SourceMutation, ""}, {resync, SourceWatcher, CauseOpeningBind}},
		ProducerCoverageResync:  {{edit("a"), SourceWatcher, ""}, {resync, SourceWatcher, CauseCoverageResync}},
		ProducerWatcherOverflow: {{resync, SourceWatcher, CauseOpeningBind}, {resync, SourceWatcher, CauseWatcherOverflow}},
		ProducerWatcherDrop:     {{resync, SourceWatcher, CauseWatcherDrop}},
		ProducerDebounceCollapse: {
			{edit("a"), SourceWatcher, ""}, {edit("b"), SourceWatcher, ""}, {edit("c"), SourceWatcher, ""}, {edit("d"), SourceWatcher, ""},
		},
	} {
		t.Run(string(want), func(t *testing.T) {
			root := t.TempDir()
			var mu sync.Mutex
			var got []Producer
			t.Cleanup(RegisterObserver(func(_ context.Context, ev Event) {
				if rootKey(ev.ProjectDir) == rootKey(root) {
					mu.Lock()
					got = append(got, ev.Producer())
					mu.Unlock()
				}
			}))
			d := newDebouncer(time.Hour)
			d.maxPaths = 3
			var done <-chan struct{}
			for _, r := range reports {
				done = d.NotifyWorktreeChangesWithCause(t.Context(), root, r.changes, r.source, r.cause)
			}
			d.flush(t.Context())
			<-done
			mu.Lock()
			defer mu.Unlock()
			if !slices.Equal(got, []Producer{want}) {
				t.Fatalf("producers = %q, want one event from %q", got, want)
			}
			if strings.Contains(buf.String(), root) {
				t.Fatal("the publication log names the project folder")
			}
		})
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
		if rootKey(ev.ProjectDir) == rootKey(root) {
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
