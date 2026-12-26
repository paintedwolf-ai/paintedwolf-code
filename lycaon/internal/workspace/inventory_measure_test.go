package workspace

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
)

func createInventoryTestBranch(t *testing.T, mgr *Manager, jobID string) string {
	t.Helper()
	project := t.TempDir()
	testutil.FailErr(t, "seed", os.WriteFile(filepath.Join(project, "main.go"), []byte("package main\n"), 0o644))
	roots := []projectroot.RootRef{{ID: "primary", Label: "primary", Path: project, IsPrimary: true}}
	binding, _, err := mgr.CreateWorkerBranch(t.Context(), roots, "primary", jobID)
	testutil.FailErr(t, "create branch", err)
	return binding.Root
}

func TestMeasureJobTreePristineAbsentIsZeroComplete(t *testing.T) {
	branches := t.TempDir()
	mgr := NewManager(branches, platform.NewSelector(platform.Config{}), Filesystem{})
	root := createInventoryTestBranch(t, mgr, "job-no-pristine")

	// Ensure pristine tree does not exist.
	pristine := enginepaths.PristineTreeForBranchRoot(root)
	testutil.FailErr(t, "remove pristine", os.RemoveAll(pristine))

	listed, err := ListJobTrees(t.Context(), branches)
	testutil.FailErr(t, "ListJobTrees", err)
	if len(listed) != 1 {
		t.Fatalf("listed = %+v, want 1", listed)
	}
	got, err := MeasureJobTree(t.Context(), branches, listed[0])
	testutil.FailErr(t, "MeasureJobTree", err)
	if got.Presence != TreePresent || !got.Measured || got.AllocatedBytes <= 0 {
		t.Fatalf("got = %+v, want Presence=TreePresent Measured=true AllocatedBytes>0", got)
	}
}

func TestMeasureJobTreeFileVanishingMidWalkIsIncomplete(t *testing.T) {
	for _, target := range []string{"worker_tree", "pristine_tree"} {
		t.Run(target, func(t *testing.T) {
			branches := t.TempDir()
			mgr := NewManager(branches, platform.NewSelector(platform.Config{}), Filesystem{})
			root := createInventoryTestBranch(t, mgr, "job-vanish")

			var vanishPath, targetDirName string
			if target == "worker_tree" {
				vanishPath = filepath.Join(root, "vanish.txt")
				targetDirName = "job-vanish"
			} else {
				pristine := enginepaths.PristineTreeForBranchRoot(root)
				testutil.FailErr(t, "mkdir pristine", os.MkdirAll(pristine, 0o755))
				vanishPath = filepath.Join(pristine, "vanish.txt")
				targetDirName = filepath.Base(pristine)
			}
			testutil.FailErr(t, "write vanish.txt", os.WriteFile(vanishPath, []byte("vanishing\n"), 0o600))

			listed, err := ListJobTrees(t.Context(), branches)
			testutil.FailErr(t, "ListJobTrees", err)
			if len(listed) != 1 {
				t.Fatalf("listed = %+v, want 1", listed)
			}
			project, err := openBranchProject(filepath.Dir(branches), listed[0].Root, false)
			testutil.FailErr(t, "openBranchProject", err)
			defer func() { _ = project.Close() }()

			got, err := measureJobTree(t.Context(), project, listed[0], func(dirName, relPath string) {
				if dirName == targetDirName && relPath == "vanish.txt" {
					_ = os.Remove(vanishPath)
				}
			})
			testutil.FailErr(t, "measureJobTree", err)
			if got.Presence != TreePresent || got.Measured {
				t.Fatalf("got = %+v, want Presence=TreePresent Measured=false", got)
			}
		})
	}
}

func TestListAndMeasureJobTreeHonorCanceledContext(t *testing.T) {
	branches := t.TempDir()
	mgr := NewManager(branches, platform.NewSelector(platform.Config{}), Filesystem{})
	_ = createInventoryTestBranch(t, mgr, "job-cancel")

	listed, err := ListJobTrees(t.Context(), branches)
	testutil.FailErr(t, "ListJobTrees", err)
	if len(listed) != 1 {
		t.Fatalf("listed = %+v, want 1", listed)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if _, err := ListJobTrees(ctx, branches); !errors.Is(err, context.Canceled) {
		t.Fatalf("ListJobTrees(canceled) = %v, want context.Canceled", err)
	}
	if _, err := MeasureJobTree(ctx, branches, listed[0]); !errors.Is(err, context.Canceled) {
		t.Fatalf("MeasureJobTree(canceled) = %v, want context.Canceled", err)
	}
}
