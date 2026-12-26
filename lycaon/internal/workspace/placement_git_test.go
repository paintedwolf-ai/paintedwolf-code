//go:build darwin || linux

package workspace

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/testvolume"
)

func TestPlacedGitRepositoriesSurviveRebuild(t *testing.T) {
	volume, ran := testvolume.Shared(t, testvolume.Movable)
	if ran {
		return
	}
	f := newPlacementFixture(t, Filesystem{CloneFile: testvolume.CopyAsClone})
	roots := []projectroot.RootRef{
		{ID: "primary", Label: "project", Path: volume.Dir(t, "project"), IsPrimary: true},
		{ID: "library", Label: "library", Path: volume.Dir(t, "library")},
	}
	repos := map[string]string{}
	for _, root := range roots {
		writeTree(t, root.Path, map[string]string{"source": root.ID})
		gittest.InitCommit(t, root.Path, root.ID)
		dir, err := projectroot.BranchDirForID(root.ID)
		testutil.FailErr(t, "resolve worker root", err)
		repos[dir] = root.ID
		if root.IsPrimary {
			nested := filepath.Join(root.Path, "nested")
			writeTree(t, nested, map[string]string{"source": "nested"})
			gittest.InitCommit(t, nested, "nested")
			repos[filepath.Join(dir, "nested")] = "nested"
		}
	}
	ctx := t.Context()
	binding, _, err := f.mgr.CreateWorkerBranch(ctx, roots, "primary", "volume-git")
	testutil.FailErr(t, "prepare repositories", err)
	root := binding.Root
	same, err := fspath.SameFilesystem(root, f.state)
	testutil.FailErr(t, "compare branch and state volumes", err)
	if same {
		t.Fatal("branch was not placed on the second filesystem")
	}
	checkRepos := func() {
		t.Helper()
		for dir, want := range repos {
			repo := filepath.Join(root, dir)
			if got := strings.TrimSpace(gittest.Run(t, repo, "show", "HEAD:source")); got != want {
				t.Fatalf("repository %s contains %q, want %q", dir, got, want)
			}
		}
	}
	checkRepos()
	dir, err := projectroot.BranchDirForID("library")
	testutil.FailErr(t, "resolve library", err)
	edit := filepath.Join(root, dir, "source")
	testutil.FailErr(t, "edit library", os.WriteFile(edit, []byte("changed"), 0o644))
	_, err = PublishBranchCheckpoint(ctx, root)
	testutil.FailErr(t, "publish checkpoint", err)
	testutil.FailErr(t, "evict branch", f.mgr.EvictWorkerBranch(ctx, root))
	rebuilt, err := f.mgr.RebuildRecoveredBranch(ctx, root, binding.ID)
	testutil.FailErr(t, "rebuild branch", err)
	if !rebuilt {
		t.Fatal("checkpoint was not used")
	}
	checkRepos()
	if body, err := os.ReadFile(edit); err != nil || string(body) != "changed" {
		t.Fatalf("recovered library edit = %q, %v", body, err)
	}
	testutil.FailErr(t, "destroy rebuilt branch", f.mgr.DestroyWorkerWorkspace(ctx, &Binding{ID: binding.ID, Root: root}))
}
