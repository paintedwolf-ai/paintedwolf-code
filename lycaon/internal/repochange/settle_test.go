package repochange_test

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSettleRootFlushesAndFailsClosedWhenUnsettled(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	repochangetest.Watch(t, root)
	repochangetest.Acquire(t)

	wantStatus := repochange.SettleQuiet
	if !repochange.PlatformBarrierOrdered {
		wantStatus = repochange.SettleUnproven
	}
	target := filepath.Join(root, "file.go")
	testutil.FailErr(t, "write initial", os.WriteFile(target, []byte("package p\n"), 0o600))
	if got := repochange.SettleRootStatus(ctx, root, 2*time.Second); got != wantStatus {
		t.Fatalf("SettleRootStatus on quiet tree = %v, want %v", got, wantStatus)
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	unregister := repochange.RegisterObserver(func(_ context.Context, ev repochange.Event) {
		if ev.ProjectDir != root {
			return
		}
		once.Do(func() {
			close(entered)
			<-release
		})
	})
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
		unregister()
	})

	testutil.FailErr(t, "write under blocked observer", os.WriteFile(target, []byte("package p // edited\n"), 0o600))
	repochange.NotifyWorktreeDebounced(ctx, root, []string{"file.go"}, repochange.SourceWatcher)
	settleCtx, cancel := context.WithCancel(ctx)
	statusCh := make(chan repochange.SettleStatus, 1)
	go func() {
		statusCh <- repochange.SettleRootStatus(settleCtx, root, 2*time.Second)
	}()
	repochangetest.AwaitDeliveryHeld(t, entered, func() {
		select {
		case <-release:
		default:
			close(release)
		}
		unregister()
	})
	cancel()
	if got := <-statusCh; got != repochange.SettleUnsettled {
		t.Fatalf("SettleRootStatus while delivery was blocked = %v, want SettleUnsettled", got)
	}

	close(release)
	unregister()
	if got := repochange.SettleRootStatus(ctx, root, 2*time.Second); got != wantStatus {
		t.Fatalf("SettleRootStatus after blocked delivery was released = %v, want %v", got, wantStatus)
	}
}
