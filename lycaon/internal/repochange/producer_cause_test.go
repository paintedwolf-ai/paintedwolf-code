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
