package sourcetree

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerworkspace"
)

func setupSingleWorkerRefreshFixture(t *testing.T, inc, initialFile string) (*View, *stubWorkerResolver, string, string, string) {
	t.Helper()
	view, _ := viewFixture(t)
	wsDir := t.TempDir()
	testutil.FailErr(t, "write initial worker file", os.WriteFile(filepath.Join(wsDir, initialFile), []byte("initial\n"), 0o600))

	key := uuid.NewString()
	rootID := uuid.NewString()
	resolver := &stubWorkerResolver{byKey: map[string]struct {
		branchRoot  string
		incarnation string
		roots       []projectroot.RootRef
		marks       *workerworkspace.ChangeMarks
		computeErr  error
	}{
		key: {
			branchRoot:  wsDir,
			incarnation: inc,
			roots:       []projectroot.RootRef{{ID: rootID, Label: "repo", Path: wsDir, IsPrimary: true}},
		},
	}}
	view.SetWorkerWorkspaceResolver(resolver)

	_, err := view.ReplaceWorkerWorkspaces(t.Context(), []WorkerWorkspace{{
		WorkspaceKey: key,
		Label:        "worker-refresh",
		State:        workerworkspace.StateReady,
		Incarnation:  inc,
		Roots:        []workerworkspace.Root{{CapturedRootID: rootID, Label: "repo", IsPrimary: true}},
	}})
	testutil.FailErr(t, "install worker workspace", err)
	return view, resolver, key, rootID, wsDir
}

func waitForChan(t *testing.T, label string, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", label)
	}
}

func frameHasAddress(t *testing.T, view *View, target Address) bool {
	t.Helper()
	frame, err := frameForTest(t, view, t.Context(), FrameRequest{Limit: 50})
	if err != nil {
		return false
	}
	for _, r := range frame.Rows {
		if r.Address == target {
			return true
		}
	}
	return false
}

func TestWorkerRefreshDuringInFlightInitialLoadReobservesAfterPublication(t *testing.T) {
	view, _, key, rootID, wsDir := setupSingleWorkerRefreshFixture(t, "inc-refresh-1", "initial.txt")

	firstPublished := make(chan struct{})
	releaseFirst := make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseFirst) })
	t.Cleanup(release)
	secondDone := make(chan struct{})
	var calls atomic.Int32

	view.observeWorkerDir = func(ctx context.Context, projectID string, surrogate sourcecatalog.Root, dir string, read sourcecatalog.DirectoryRead) (sourcecatalog.DirectoryObservation, error) {
		n := calls.Add(1)
		obs, err := view.catalog.Directories.ObserveDirectory(ctx, projectID, surrogate, dir, read)
		if n == 1 {
			close(firstPublished)
			<-releaseFirst
		} else if n == 2 {
			close(secondDone)
		}
		return obs, err
	}

	testutil.FailErr(t, "expand worker", view.Toggle(t.Context(), nil, Address{WorkspaceKey: key, Root: key, Path: "."}, false))
	waitForChan(t, "initial observation publication", firstPublished)

	// Confirm the initial file is already visible while the first load still owns v.loading[address].
	testutil.WaitFor(t, "initial.txt visible while initial load still held", func() bool {
		return frameHasAddress(t, view, Address{WorkspaceKey: key, Root: rootID, Path: "initial.txt"})
	})
	if got := view.LoadingDirectories(); got != 1 {
		t.Fatalf("LoadingDirectories() while initial load held = %d, want 1", got)
	}

	// Write shell-output.txt and deliver lifecycle refreshes while initial load is still in flight.
	testutil.FailErr(t, "write shell-output.txt", os.WriteFile(filepath.Join(wsDir, "shell-output.txt"), []byte("from shell\n"), 0o600))
	view.RefreshWorkerWorkspace(key, "", nil)
	view.RefreshWorkerWorkspace(key, "", nil)

	// Release the initial load; the coalesced follow-up observation must run without another event.
	release()
	waitForChan(t, "follow-up observation", secondDone)

	testutil.WaitFor(t, "shell-output.txt visible without another event", func() bool {
		return frameHasAddress(t, view, Address{WorkspaceKey: key, Root: rootID, Path: "shell-output.txt"})
	})
	testutil.WaitFor(t, "loading cleared", func() bool {
		return view.LoadingDirectories() == 0
	})
	if got := calls.Load(); got != 2 {
		t.Fatalf("observeWorkerDir calls = %d, want 2 (initial + coalesced refresh)", got)
	}
}

func TestWorkerRefreshDuringInFlightLoadStopsOnCancel(t *testing.T) {
	view, _, key, _, wsDir := setupSingleWorkerRefreshFixture(t, "inc-cancel-1", "initial.txt")

	firstPublished := make(chan struct{})
	releaseFirst := make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseFirst) })
	t.Cleanup(release)
	var calls atomic.Int32
	var mu sync.Mutex
	var firstCtx context.Context

	view.observeWorkerDir = func(ctx context.Context, projectID string, surrogate sourcecatalog.Root, dir string, read sourcecatalog.DirectoryRead) (sourcecatalog.DirectoryObservation, error) {
		n := calls.Add(1)
		obs, err := view.catalog.Directories.ObserveDirectory(ctx, projectID, surrogate, dir, read)
		if n == 1 {
			mu.Lock()
			firstCtx = ctx
			mu.Unlock()
			close(firstPublished)
			<-releaseFirst
		}
		return obs, err
	}

	testutil.FailErr(t, "expand worker", view.Toggle(t.Context(), nil, Address{WorkspaceKey: key, Root: key, Path: "."}, false))
	waitForChan(t, "initial observation publication", firstPublished)

	testutil.FailErr(t, "write shell-output.txt", os.WriteFile(filepath.Join(wsDir, "shell-output.txt"), []byte("from shell\n"), 0o600))
	view.RefreshWorkerWorkspace(key, "", nil)

	closedDone := make(chan struct{})
	go func() {
		view.Close()
		close(closedDone)
	}()

	mu.Lock()
	ctx1 := firstCtx
	mu.Unlock()
	waitForChan(t, "in-flight observation context canceled on Close", ctx1.Done())

	release()
	waitForChan(t, "view.Close() completes", closedDone)

	if got := calls.Load(); got != 1 {
		t.Fatalf("observeWorkerDir calls after Close = %d, want 1", got)
	}
	if got := view.LoadingDirectories(); got != 0 {
		t.Fatalf("LoadingDirectories() after Close = %d, want 0", got)
	}
}

func TestWorkerRefreshDuringInFlightLoadSkipsClosedMount(t *testing.T) {
	view, _, key, _, wsDir := setupSingleWorkerRefreshFixture(t, "inc-close-mount-1", "initial.txt")

	firstPublished := make(chan struct{})
	releaseFirst := make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseFirst) })
	t.Cleanup(release)
	var calls atomic.Int32
	var mu sync.Mutex
	var firstCtx context.Context

	view.observeWorkerDir = func(ctx context.Context, projectID string, surrogate sourcecatalog.Root, dir string, read sourcecatalog.DirectoryRead) (sourcecatalog.DirectoryObservation, error) {
		n := calls.Add(1)
		obs, err := view.catalog.Directories.ObserveDirectory(ctx, projectID, surrogate, dir, read)
		if n == 1 {
			mu.Lock()
			firstCtx = ctx
			mu.Unlock()
			close(firstPublished)
			<-releaseFirst
		}
		return obs, err
	}

	addr := Address{WorkspaceKey: key, Root: key, Path: "."}
	testutil.FailErr(t, "expand worker", view.Toggle(t.Context(), nil, addr, false))
	waitForChan(t, "initial observation publication", firstPublished)

	testutil.FailErr(t, "write shell-output.txt", os.WriteFile(filepath.Join(wsDir, "shell-output.txt"), []byte("from shell\n"), 0o600))
	view.RefreshWorkerWorkspace(key, "", nil)

	// Collapse workspace while initial load is held, closing the mount.
	testutil.FailErr(t, "collapse worker", view.Toggle(t.Context(), nil, addr, false))

	mu.Lock()
	ctx1 := firstCtx
	mu.Unlock()
	waitForChan(t, "in-flight observation context canceled on mount close", ctx1.Done())

	release()
	testutil.WaitFor(t, "loading cleared after mount close", func() bool {
		return view.LoadingDirectories() == 0
	})
	if got := calls.Load(); got != 1 {
		t.Fatalf("observeWorkerDir calls after mount close = %d, want 1", got)
	}
}

func TestWorkerRefreshDuringInFlightLoadIncarnationReplacement(t *testing.T) {
	t.Run("refresh_targets_new_incarnation", func(t *testing.T) {
		view, resolver, key, rootID, _ := setupSingleWorkerRefreshFixture(t, "inc-1", "inc1.txt")
		dir2 := t.TempDir()
		testutil.FailErr(t, "write inc2 file", os.WriteFile(filepath.Join(dir2, "inc2.txt"), []byte("inc2\n"), 0o600))

		firstPublished := make(chan struct{})
		releaseFirst := make(chan struct{})
		release := sync.OnceFunc(func() { close(releaseFirst) })
		t.Cleanup(release)
		secondDone := make(chan struct{})
		var calls atomic.Int32
		var mu sync.Mutex
		var firstCtx context.Context
		var observed []sourcecatalog.Root
		var secondCtxErr error

		view.observeWorkerDir = func(ctx context.Context, projectID string, surrogate sourcecatalog.Root, dir string, read sourcecatalog.DirectoryRead) (sourcecatalog.DirectoryObservation, error) {
			n := calls.Add(1)
			mu.Lock()
			observed = append(observed, surrogate)
			if n == 1 {
				firstCtx = ctx
			} else if n == 2 {
				secondCtxErr = ctx.Err()
			}
			mu.Unlock()
			obs, err := view.catalog.Directories.ObserveDirectory(ctx, projectID, surrogate, dir, read)
			if n == 1 {
				close(firstPublished)
				<-releaseFirst
			} else if n == 2 {
				close(secondDone)
			}
			return obs, err
		}

		testutil.FailErr(t, "expand worker", view.Toggle(t.Context(), nil, Address{WorkspaceKey: key, Root: key, Path: "."}, false))
		waitForChan(t, "inc-1 observation publication", firstPublished)

		// Replace incarnation while inc-1 observation is still held.
		resolver.mu.Lock()
		entry := resolver.byKey[key]
		entry.branchRoot = dir2
		entry.incarnation = "inc-2"
		entry.roots = []projectroot.RootRef{{ID: rootID, Label: "repo", Path: dir2, IsPrimary: true}}
		resolver.byKey[key] = entry
		resolver.mu.Unlock()

		_, err := view.ReplaceWorkerWorkspaces(t.Context(), []WorkerWorkspace{{
			WorkspaceKey: key,
			Label:        "worker-refresh",
			State:        workerworkspace.StateReady,
			Incarnation:  "inc-2",
			Roots:        []workerworkspace.Root{{CapturedRootID: rootID, Label: "repo", IsPrimary: true}},
		}})
		testutil.FailErr(t, "replace worker incarnation", err)

		mu.Lock()
		ctx1 := firstCtx
		mu.Unlock()
		waitForChan(t, "inc-1 observation context canceled on replacement", ctx1.Done())

		// Trigger refresh for the new incarnation while inc-1's goroutine still owns v.loading[address].
		view.RefreshWorkerWorkspace(key, "", nil)
		release()
		waitForChan(t, "inc-2 follow-up observation", secondDone)

		mu.Lock()
		gotObserved := append([]sourcecatalog.Root(nil), observed...)
		gotSecondErr := secondCtxErr
		mu.Unlock()
		if len(gotObserved) != 2 {
			t.Fatalf("observed count = %d, want 2", len(gotObserved))
		}
		if gotObserved[0].ID == gotObserved[1].ID {
			t.Fatalf("expected distinct surrogate IDs across incarnations, both were %q", gotObserved[0].ID)
		}
		if gotObserved[1].Path != dir2 {
			t.Fatalf("second observation path = %q, want %q", gotObserved[1].Path, dir2)
		}
		if gotSecondErr != nil {
			t.Fatalf("second observation context err = %v, want nil", gotSecondErr)
		}

		testutil.WaitFor(t, "inc2.txt visible without another event", func() bool {
			return frameHasAddress(t, view, Address{WorkspaceKey: key, Root: rootID, Path: "inc2.txt"})
		})
		testutil.WaitFor(t, "loading cleared", func() bool {
			return view.LoadingDirectories() == 0
		})
	})

	t.Run("stale_pending_refresh_not_run_after_incarnation_replacement", func(t *testing.T) {
		view, resolver, key, rootID, _ := setupSingleWorkerRefreshFixture(t, "inc-stale-1", "inc1.txt")
		dir2 := t.TempDir()
		testutil.FailErr(t, "write inc2 file", os.WriteFile(filepath.Join(dir2, "inc2.txt"), []byte("inc2\n"), 0o600))

		firstPublished := make(chan struct{})
		releaseFirst := make(chan struct{})
		release := sync.OnceFunc(func() { close(releaseFirst) })
		t.Cleanup(release)
		var calls atomic.Int32

		view.observeWorkerDir = func(ctx context.Context, projectID string, surrogate sourcecatalog.Root, dir string, read sourcecatalog.DirectoryRead) (sourcecatalog.DirectoryObservation, error) {
			n := calls.Add(1)
			obs, err := view.catalog.Directories.ObserveDirectory(ctx, projectID, surrogate, dir, read)
			if n == 1 {
				close(firstPublished)
				<-releaseFirst
			}
			return obs, err
		}

		testutil.FailErr(t, "expand worker", view.Toggle(t.Context(), nil, Address{WorkspaceKey: key, Root: key, Path: "."}, false))
		waitForChan(t, "inc-stale-1 observation publication", firstPublished)

		// Queue a refresh against the old mount, then replace the incarnation without refreshing again.
		view.RefreshWorkerWorkspace(key, "", nil)

		resolver.mu.Lock()
		entry := resolver.byKey[key]
		entry.branchRoot = dir2
		entry.incarnation = "inc-stale-2"
		entry.roots = []projectroot.RootRef{{ID: rootID, Label: "repo", Path: dir2, IsPrimary: true}}
		resolver.byKey[key] = entry
		resolver.mu.Unlock()

		_, err := view.ReplaceWorkerWorkspaces(t.Context(), []WorkerWorkspace{{
			WorkspaceKey: key,
			Label:        "worker-refresh",
			State:        workerworkspace.StateReady,
			Incarnation:  "inc-stale-2",
			Roots:        []workerworkspace.Root{{CapturedRootID: rootID, Label: "repo", IsPrimary: true}},
		}})
		testutil.FailErr(t, "replace worker incarnation", err)

		release()
		testutil.WaitFor(t, "loading cleared", func() bool {
			return view.LoadingDirectories() == 0
		})
		if got := calls.Load(); got != 1 {
			t.Fatalf("observeWorkerDir calls = %d, want 1 (stale mount pending refresh must be discarded)", got)
		}
	})
}
