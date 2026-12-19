package wiring

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSettleProjectWatch(t *testing.T) {
	t.Run("resync coalesced with watched writes settles without stalling", func(t *testing.T) {
		repochangetest.Acquire(t)
		project := t.TempDir()
		testutil.FailErr(t, "seed notes", os.WriteFile(filepath.Join(project, "notes.txt"), []byte("first\n"), 0o644))

		var deliveries atomic.Int64
		unregister := repochange.RegisterObserver(func(_ context.Context, ev repochange.Event) {
			if ev.Kind == repochange.WorktreeChanged && ev.ProjectDir == project {
				deliveries.Add(1)
			}
		})
		t.Cleanup(unregister)
		t.Cleanup(func() { repochange.CloseRoot(project) })

		err := settleProjectWatch(t.Context(), project, "event_outbox:insert #1", func() {
			repochange.EnsureRoot(t.Context(), project)
			// Coalesce a watcher resync into the active debounce window, which
			// drops path-specific entries like the old barrier directory.
			repochange.NotifyWorktreeChangesDebounced(t.Context(), project, []repochange.WorktreeChange{
				{Path: ".", Kind: repochange.WorktreeChangeResync},
			}, repochange.SourceWatcher)
		})
		testutil.FailErr(t, "settle project watch", err)
		if deliveries.Load() == 0 {
			t.Fatal("expected at least one worktree change delivery before settlement returned")
		}
	})

	t.Run("unwatched root returns typed error naming kill point and status", func(t *testing.T) {
		project := t.TempDir()
		err := settleProjectWatch(t.Context(), project, "event_outbox:insert #1", func() {})
		var settleErr *watchSettleError
		if !errors.As(err, &settleErr) {
			t.Fatalf("expected *watchSettleError, got %T (%v)", err, err)
		}
		if settleErr.KillAt != "event_outbox:insert #1" || settleErr.Status != repochange.SettleUnwatched {
			t.Fatalf("unexpected settle error fields: %+v", settleErr)
		}
		if msg := err.Error(); !strings.Contains(msg, "event_outbox:insert #1") || !strings.Contains(msg, "unwatched") {
			t.Fatalf("unexpected error message: %q", msg)
		}
	})

	t.Run("unproven watcher barrier returns typed error for reference run", func(t *testing.T) {
		repochangetest.Acquire(t)
		repochangetest.DisableSentinel(t)
		project := t.TempDir()
		t.Cleanup(func() { repochange.CloseRoot(project) })

		err := settleProjectWatch(t.Context(), project, "", func() {
			repochange.EnsureRoot(t.Context(), project)
		})
		var settleErr *watchSettleError
		if !errors.As(err, &settleErr) {
			t.Fatalf("expected *watchSettleError, got %T (%v)", err, err)
		}
		if settleErr.Status != repochange.SettleUnproven {
			t.Fatalf("status = %v, want SettleUnproven", settleErr.Status)
		}
		if msg := err.Error(); !strings.Contains(msg, "reference") || !strings.Contains(msg, "unproven") {
			t.Fatalf("unexpected error message: %q", msg)
		}
	})
}
