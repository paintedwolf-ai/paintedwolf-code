package repochange

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/observability"
)

func TestProducerCausePreservesDistinctAndMixedCausesAndRedactsPaths(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(observability.NewRedactingHandler(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))))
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
	defer d.Close()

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

	mu.Lock()
	got := append([]Event(nil), events...)
	mu.Unlock()
	if len(got) != 3 {
		t.Fatalf("got %d events, want 3", len(got))
	}
	if got[0].ProducerCause != CauseOpeningBind || got[1].ProducerCause != CauseMutationResync || got[2].ProducerCause != CauseMixed {
		t.Fatalf("causes = [%q %q %q], want [%q %q %q]", got[0].ProducerCause, got[1].ProducerCause, got[2].ProducerCause, CauseOpeningBind, CauseMutationResync, CauseMixed)
	}
	if strings.Contains(buf.String(), root) {
		t.Fatalf("repochange publication log leaked raw root path")
	}
}
