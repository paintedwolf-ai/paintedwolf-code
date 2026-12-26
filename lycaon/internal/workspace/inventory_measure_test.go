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

func TestMeasureJobTreesPristineAbsentIsZeroComplete(t *testing.T) {
	branches := t.TempDir()
	mgr := NewManager(branches, platform.NewSelector(platform.Config{}), Filesystem{})
	root := createInventoryTestBranch(t, mgr, "job-no-pristine")

	// Ensure pristine tree does not exist.
	pristine := enginepaths.PristineTreeForBranchRoot(root)
	testutil.FailErr(t, "remove pristine", os.RemoveAll(pristine))

	trees, err := MeasureJobTrees(t.Context(), branches)
	testutil.FailErr(t, "MeasureJobTrees", err)
	if len(trees) != 1 {
		t.Fatalf("trees = %+v, want 1", trees)
	}
	got := trees[0]
	if got.Presence != TreePresent || !got.Measured || got.AllocatedBytes <= 0 {
		t.Fatalf("got = %+v, want Presence=TreePresent Measured=true AllocatedBytes>0", got)
	}
}

func TestMeasureJobTreesFileVanishingMidWalkIsIncomplete(t *testing.T) {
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

			prev := beforeMeasureEntry
			beforeMeasureEntry = func(dirName, relPath string) {
				if dirName == targetDirName && relPath == "vanish.txt" {
					_ = os.Remove(vanishPath)
				}
			}
			t.Cleanup(func() { beforeMeasureEntry = prev })

			trees, err := MeasureJobTrees(t.Context(), branches)
			testutil.FailErr(t, "MeasureJobTrees", err)
			if len(trees) != 1 {
				t.Fatalf("trees = %+v, want 1", trees)
			}
			if trees[0].Presence != TreePresent || trees[0].Measured {
				t.Fatalf("got = %+v, want Presence=TreePresent Measured=false", trees[0])
			}
		})
	}
}

func TestListAndMeasureJobTreesHonorCanceledContext(t *testing.T) {
	branches := t.TempDir()
	mgr := NewManager(branches, platform.NewSelector(platform.Config{}), Filesystem{})
	_ = createInventoryTestBranch(t, mgr, "job-cancel")

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if _, err := ListJobTrees(ctx, branches); !errors.Is(err, context.Canceled) {
		t.Fatalf("ListJobTrees(canceled) = %v, want context.Canceled", err)
	}
	if _, err := MeasureJobTrees(ctx, branches); !errors.Is(err, context.Canceled) {
		t.Fatalf("MeasureJobTrees(canceled) = %v, want context.Canceled", err)
	}
}
