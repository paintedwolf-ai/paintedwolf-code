package app

import (
	"context"
	"runtime"
	"testing"
	"weak"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

// heldFileEvent delivers a file event for root to an observer that keeps the
// delivery open until release is closed.
func heldFileEvent(t *testing.T, root string) (release chan struct{}, delivered <-chan struct{}) {
	t.Helper()
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	unregister := repochange.RegisterObserver(func(_ context.Context, event repochange.Event) {
		if len(event.Paths) == 1 && event.Paths[0] == "held.go" {
			close(entered)
			<-release
		}
	})
	t.Cleanup(unregister)
	go func() {
		defer close(done)
		repochange.Notify(context.Background(), repochange.Event{ProjectDir: root, Kind: repochange.WorktreeChanged, Paths: []string{"held.go"}})
	}()
	testutil.AwaitClosed(t, "the delivery is held", entered)
	return release, done
}

func closeBuiltHostDuringDelivery(t *testing.T) (host weak.Pointer[session.Host], release chan struct{}, delivered <-chan struct{}) {
	t.Helper()
	app, err := Build(t.Context(), testBuildConfig(t, configlayout.FindModuleRoot()))
	testutil.FailErr(t, "build", err)
	root := t.TempDir()
	testdbseed.InsertProjectRoot(t, app.DB, testdbseed.DefaultProjectID, root)
	release, delivered = heldFileEvent(t, root)
	host = weak.Make(app.Sessions.Manager)
	testutil.FailErr(t, "close during the delivery", app.Close())
	return host, release, delivered
}

func TestBuildCloseReleasesHostDuringFileEventDelivery(t *testing.T) {
	testutil.SkipIfShort(t, "assembles the full app graph")
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_API_TOKEN", "test-token")
	host, release, delivered := closeBuiltHostDuringDelivery(t)
	runtime.GC()
	retained := host.Value() != nil
	close(release)
	testutil.AwaitClosed(t, "the delivery ends", delivered)
	if retained {
		t.Fatal("a file event under way retained the host after Close")
	}
}

type heldWatches struct {
	entered chan struct{}
	left    chan struct{}
}

func (w heldWatches) NotifyWorkspaceChange(ctx context.Context, _, _ string) error {
	close(w.entered)
	<-ctx.Done()
	close(w.left)
	return ctx.Err()
}

func TestReleaseEndsAReportToTheWatches(t *testing.T) {
	watches := heldWatches{entered: make(chan struct{}), left: make(chan struct{})}
	release := observeWatchedSources(t.Context(), watches)
	delivered := make(chan struct{})
	root := t.TempDir()
	go func() {
		defer close(delivered)
		repochange.Notify(context.Background(), repochange.Event{ProjectDir: root, Kind: repochange.HeadMoved})
	}()
	testutil.AwaitClosed(t, "the report begins", watches.entered)
	testutil.FailErr(t, "release the observers", release(t.Context()))
	select {
	case <-watches.left:
	default:
		t.Fatal("the release returned while a report was still under way")
	}
	testutil.AwaitClosed(t, "the delivery ends", delivered)
}
