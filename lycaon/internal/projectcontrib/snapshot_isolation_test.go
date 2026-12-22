package projectcontrib

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/governance"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestInventoryPublishedSnapshotDoesNotBlockOnHeldWalk(t *testing.T) {
	root := t.TempDir()
	testutil.FailErr(t, "write AGENTS.md", os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte("root policy\n"), 0o600))

	inv := NewInventory()
	defer inv.Close()

	entered := make(chan struct{})
	release := make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	defer releaseOnce()

	var walks atomic.Int32
	inv.SetWalk(func(ctx context.Context, _ string) ([]governance.ResolvedAgentsMD, error) {
		if walks.Add(1) == 1 {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return []governance.ResolvedAgentsMD{{Path: "AGENTS.md"}}, nil
	})

	// PublishedSnapshot must return ready=false immediately without blocking.
	_, ready, err := inv.PublishedSnapshot(t.Context(), []string{root})
	testutil.FailErr(t, "PublishedSnapshot while cold", err)
	if ready {
		t.Fatal("cold PublishedSnapshot unexpectedly reported ready=true")
	}
	testutil.AwaitClosed(t, "background walk entered", entered)

	// Second call while still held also returns ready=false immediately.
	_, ready, err = inv.PublishedSnapshot(t.Context(), []string{root})
	testutil.FailErr(t, "PublishedSnapshot while held", err)
	if ready {
		t.Fatal("held PublishedSnapshot unexpectedly reported ready=true")
	}

	// Release walk, synchronize with Scan, and verify PublishedSnapshot returns ready=true.
	releaseOnce()
	_, err = inv.Scan(t.Context(), []string{root})
	testutil.FailErr(t, "Scan after release", err)

	manifest, ready, err := inv.PublishedSnapshot(t.Context(), []string{root})
	testutil.FailErr(t, "PublishedSnapshot after ready", err)
	if !ready || len(manifest.Surfaces) == 0 {
		t.Fatalf("expected published manifest after walk completed: ready=%v surfaces=%d", ready, len(manifest.Surfaces))
	}
}
