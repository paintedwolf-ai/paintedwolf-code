package sourcetree

import (
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerworkspace"
)

func installTestWorker(t *testing.T, view *View) (*stubWorkerResolver, string, string, string) {
	t.Helper()
	key := uuid.NewString()
	rootID := uuid.NewString()
	wsDir := t.TempDir()
	testutil.FailErr(t, "write worker file", os.WriteFile(filepath.Join(wsDir, "file.go"), []byte("worker\n"), 0o600))

	resolver := &stubWorkerResolver{byKey: map[string]struct {
		branchRoot  string
		incarnation string
		roots       []projectroot.RootRef
		marks       *workerworkspace.ChangeMarks
		computeErr  error
	}{
		key: {
			branchRoot:  wsDir,
			incarnation: "inc_1",
			roots:       []projectroot.RootRef{{ID: rootID, Label: "repo", Path: wsDir, IsPrimary: true}},
		},
	}}
	view.SetWorkerWorkspaceResolver(resolver)

	_, err := view.ReplaceWorkerWorkspaces(t.Context(), "chat", []WorkerWorkspace{{
		WorkspaceKey: key,
		Label:        "worker-collapsed",
		State:        workerworkspace.StateReady,
		Incarnation:  "inc_1",
		Roots:        []workerworkspace.Root{{CapturedRootID: rootID, Label: "repo", IsPrimary: true}},
	}})
	testutil.FailErr(t, "install collapsed worker", err)
	return resolver, key, rootID, wsDir
}

func TestWorkerRefreshDuringDirectoryPublication(t *testing.T) {
	view, _ := viewFixture(t)
	_, key, rootID, wsDir := installTestWorker(t, view)

	// Trigger another write after the catalog commits the first listing but
	// before the observer returns to the view.
	var published atomic.Bool
	stop := view.catalog.Directories.SubscribeNavigation(sourcecatalog.Root{Path: wsDir}, func() {
		if !published.CompareAndSwap(false, true) {
			return
		}
		if err := os.WriteFile(filepath.Join(wsDir, "later.go"), []byte("later"), 0o600); err != nil {
			t.Errorf("write during publication: %v", err)
			return
		}
		view.RefreshWorkerWorkspace(key, rootID, []string{"."})
		view.RefreshWorkerWorkspace(key, "", nil)
	})
	defer stop()
	testutil.FailErr(t, "open worker", view.Toggle(t.Context(), nil, Address{WorkspaceKey: key, Root: key, Path: "."}, false))
	testutil.WaitFor(t, "worker observations settled", func() bool { return view.LoadingDirectories() == 0 })
	if !published.Load() {
		t.Fatal("worker listing was never published")
	}
	frame, err := frameForTest(t, view, t.Context(), FrameRequest{Limit: 50})
	testutil.FailErr(t, "read worker frame", err)
	for _, name := range []string{"file.go", "later.go"} {
		found := false
		for _, row := range frame.Rows {
			if row.Address == (Address{WorkspaceKey: key, Root: rootID, Path: name}) {
				found = true
			}
		}
		if !found {
			t.Errorf("settled worker listing omitted %s", name)
		}
	}
}

func TestWorkerReplacementGetsIndependentDirectoryRead(t *testing.T) {
	view, _ := viewFixture(t)
	resolver, key, rootID, wsDir := installTestWorker(t, view)
	published, resume := make(chan struct{}), make(chan struct{})
	var first atomic.Bool
	stop := view.catalog.Directories.SubscribeNavigation(sourcecatalog.Root{Path: wsDir}, func() {
		if first.CompareAndSwap(false, true) {
			close(published)
			<-resume
		}
	})
	defer stop()
	defer close(resume)
	testutil.FailErr(t, "open worker", view.Toggle(t.Context(), nil, Address{WorkspaceKey: key, Root: key, Path: "."}, false))
	testutil.AwaitClosed(t, "publish original listing", published)
	view.RefreshWorkerWorkspace(key, "", nil)

	next := t.TempDir()
	testutil.FailErr(t, "write replacement file", os.WriteFile(filepath.Join(next, "replacement.go"), []byte("new"), 0o600))
	resolver.mu.Lock()
	entry := resolver.byKey[key]
	entry.branchRoot, entry.incarnation = next, "inc_2"
	entry.roots = []projectroot.RootRef{{ID: rootID, Label: "repo", Path: next, IsPrimary: true}}
	resolver.byKey[key] = entry
	resolver.mu.Unlock()
	_, err := view.ReplaceWorkerWorkspaces(t.Context(), "chat", []WorkerWorkspace{{
		WorkspaceKey: key, Label: "replacement", State: workerworkspace.StateReady, Incarnation: entry.incarnation,
		Roots: []workerworkspace.Root{{CapturedRootID: rootID, Label: "repo", IsPrimary: true}},
	}})
	testutil.FailErr(t, "replace workspace", err)
	view.RefreshWorkerWorkspace(key, "", nil)
	testutil.WaitFor(t, "replacement settled before original read returned", func() bool { return view.LoadingDirectories() == 0 })
	frame, err := frameForTest(t, view, t.Context(), FrameRequest{Limit: 50})
	testutil.FailErr(t, "read replacement", err)
	for _, row := range frame.Rows {
		if row.Address == (Address{WorkspaceKey: key, Root: rootID, Path: "replacement.go"}) {
			return
		}
	}
	t.Fatal("old directory read suppressed replacement listing")
}
