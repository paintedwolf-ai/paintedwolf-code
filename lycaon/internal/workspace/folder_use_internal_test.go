package workspace

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

// restartedFolder is a copied worker folder with one edit, as the next engine finds it.
func restartedFolder(t *testing.T) (*Manager, string) {
	t.Helper()
	source := materializedSource(t)
	gittest.InitCommit(t, source, "initial")
	branches := t.TempDir()
	first := newMaterializedManager(t, branches, platform.NewSelector(platform.Config{}), nil)
	binding, err := first.CreateWorkerWorkspace(t.Context(), source, "job-restart")
	testutil.FailErr(t, "create", err)
	root := filepath.Clean(binding.Root)
	testutil.FailErr(t, "edit", os.WriteFile(filepath.Join(root, "main.go"), []byte("package edited\n"), 0o644))
	_, err = PublishBranchCheckpoint(t.Context(), first.placement.stateRoot, root)
	testutil.FailErr(t, "capture before the restart", err)

	releaseBranchClaimState(root)
	sharedBranchViews.Delete(root)
	next := newMaterializedManager(t, branches, platform.NewSelector(platform.Config{}), nil)
	_, err = next.RecoverWorkerViews(t.Context())
	testutil.FailErr(t, "startup recovery", err)
	if !recordedFolder(root).closed() {
		t.Fatal("recovery did not offer the folder")
	}
	return next, root
}

// However many want a folder that an earlier engine left, one opens it and all of them use that view.
func TestEveryUserOfARestartedFolderGetsOneView(t *testing.T) {
	m, root := restartedFolder(t)
	const users = 4
	views := make([]*branchLayeredView, users)
	errs := make([]error, 2*users)
	var wg sync.WaitGroup
	for i := range users {
		wg.Go(func() {
			rec, leave, err := enterFolder(t.Context(), root, sharedUse)
			if errs[i] = err; err == nil {
				views[i] = rec.layered
				leave()
			}
		})
		wg.Go(func() { _, errs[users+i] = PublishBranchCheckpoint(t.Context(), m.placement.stateRoot, root) })
	}
	wg.Wait()
	testutil.FailErr(t, "use the folder", errors.Join(errs...))
	for i, view := range views {
		if view == nil || view != views[0] {
			t.Fatalf("user %d has a view of its own", i)
		}
	}
	storeDir, checkpointID, err := ReadBranchCheckpoint(root)
	if err != nil || checkpointID == "" {
		t.Fatalf("no checkpoint after restart: %v", err)
	}
	store, err := checkpoint.NewStore(storeDir)
	testutil.FailErr(t, "open store", err)
	if entries := manifestByPath(t, store, checkpointID); len(entries) != 1 || !entries["main.go"].ContentChanged {
		t.Fatalf("captured %+v, want the edited file", entries)
	}
}

// No step that opens, holds still or gives up a folder's view runs while the folder is being reopened
// or its view is used. A caller that cannot wait is told so, and what is in use stays as it was.
func TestOneStepAtATimeOwnsAFolder(t *testing.T) {
	steps := map[string]func(context.Context, *Manager, string) error{
		"settle": func(ctx context.Context, m *Manager, root string) error {
			return m.settleMaterializedRuntime(ctx, root)
		},
		"release for removal": func(ctx context.Context, m *Manager, root string) error {
			_, err := m.PrepareFolderRelease(ctx, &Binding{ID: "job-restart", Root: root, SkipMaterializedSettle: true})
			return err
		},
		"compare with the last round": func(ctx context.Context, m *Manager, root string) error {
			meta, err := ReadBranchMeta(m.placement.stateRoot, root)
			testutil.FailErr(t, "read the folder's record", err)
			_, err = changesSincePublication(ctx, m.placement.stateRoot, root, meta.LastPublishedCheckpointID)
			return err
		},
	}
	for name, step := range steps {
		t.Run(name, func(t *testing.T) {
			m, root := restartedFolder(t)
			gone, leave := context.WithCancel(t.Context())
			leave()
			mustWait := func(when string, step func() error) {
				t.Helper()
				if err := step(); !errors.Is(err, context.Canceled) {
					t.Errorf("%s: did not wait: %v", when, err)
				}
			}

			opened := 0
			branchClaimsMu.Lock()
			rec := branchClaimStates[root]
			reopen := rec.reopen
			rec.reopen = func(ctx context.Context) (*branchLayeredView, error) {
				if opened++; opened > 1 {
					return nil, errors.New("the folder is being reopened already")
				}
				mustWait("while reopening", func() error { return step(gone, m, root) })
				mustWait("another reopening", func() error {
					_, _, err := enterFolder(gone, root, sharedUse)
					return err
				})
				return reopen(ctx)
			}
			branchClaimStates[root] = rec
			branchClaimsMu.Unlock()

			view, ok, err := branchView(t.Context(), m.placement.stateRoot, root, sharedUse)
			if err != nil || !ok {
				t.Fatalf("open the folder: %t, %v", ok, err)
			}
			mustWait("while in use", func() error { return step(gone, m, root) })
			if entries, _, err := view.liveChanges(t.Context(), root); err != nil || len(entries) != 1 {
				t.Errorf("the view in use reads %+v, %v", entries, err)
			}
			view.close(t.Context(), &err)
			testutil.FailErr(t, "close the view", err)
			testutil.FailErr(t, "take the step once the folder is free", step(t.Context(), m, root))
		})
	}
}

// Eviction and removal must not remove a worker's folder while a reader holds
// the folder gate.
func TestRemovalAndEvictionRefuseWhileFolderGateIsHeld(t *testing.T) {
	t.Run("evict", func(t *testing.T) {
		m, root := restartedFolder(t)
		view, ok, err := branchView(t.Context(), m.placement.stateRoot, root, sharedUse)
		if err != nil || !ok {
			t.Fatalf("open the folder: %t, %v", ok, err)
		}
		if err := EvictJobTree(t.Context(), m.placement.stateRoot, root, nil); !errors.Is(err, ErrBranchInUse) {
			t.Fatalf("EvictJobTree while folder gate held = %v, want ErrBranchInUse", err)
		}
		if _, err := os.Stat(root); err != nil {
			t.Fatalf("folder disappeared while gate was held: %v", err)
		}
		var closeErr error
		view.close(t.Context(), &closeErr)
		testutil.FailErr(t, "close the view", closeErr)
	})

	t.Run("evict checkpoint branch", func(t *testing.T) {
		m, root := restartedFolder(t)
		view, ok, err := branchView(t.Context(), m.placement.stateRoot, root, sharedUse)
		if err != nil || !ok {
			t.Fatalf("open the folder: %t, %v", ok, err)
		}
		if err := m.EvictWorkerBranch(t.Context(), root, nil); !errors.Is(err, ErrBranchRetained) || !errors.Is(err, ErrBranchInUse) {
			t.Fatalf("EvictWorkerBranch while folder gate held = %v, want ErrBranchRetained wrapping ErrBranchInUse", err)
		}
		if _, err := os.Stat(root); err != nil {
			t.Fatalf("folder disappeared while gate was held: %v", err)
		}
		var closeErr error
		view.close(t.Context(), &closeErr)
		testutil.FailErr(t, "close the view", closeErr)
		if err := m.EvictWorkerBranch(t.Context(), root, nil); errors.Is(err, ErrBranchInUse) {
			t.Fatalf("EvictWorkerBranch still blocked by folder gate after close: %v", err)
		}
	})

	t.Run("remove", func(t *testing.T) {
		m, root := restartedFolder(t)
		view, ok, err := branchView(t.Context(), m.placement.stateRoot, root, sharedUse)
		if err != nil || !ok {
			t.Fatalf("open the folder: %t, %v", ok, err)
		}
		project, err := openBranchProject(m.placement.stateRoot, root, false)
		testutil.FailErr(t, "open project", err)
		defer func() { _ = project.Close() }()
		var losses releaseLosses
		_, err = releaseFolder(t.Context(), m.placement.stateRoot, project, nil, &Binding{ID: BranchName(root), Root: root}, &losses)
		if !errors.Is(err, ErrBranchInUse) {
			t.Fatalf("releaseFolder while folder gate held = %v, want ErrBranchInUse", err)
		}
		if _, err := os.Stat(root); err != nil {
			t.Fatalf("folder disappeared while gate was held: %v", err)
		}
		var closeErr error
		view.close(t.Context(), &closeErr)
		testutil.FailErr(t, "close the view", closeErr)
	})
}
