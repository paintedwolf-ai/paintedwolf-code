package workspace

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

func TestReopenedCheckpointKeepsEveryIntactRepository(t *testing.T) {
	for _, missing := range []string{"", "p", "s"} {
		t.Run("missing-"+missing, func(t *testing.T) {
			ctx := t.Context()
			branches := t.TempDir()
			open := func() *Manager {
				return newMaterializedManager(t, branches, platform.NewSelector(platform.Config{}), nil)
			}
			first := open()
			var roots []projectroot.RootRef
			for _, id := range []string{"p", "s"} {
				dir := materializedSource(t)
				gittest.InitCommit(t, dir, "base "+id)
				roots = append(roots, projectroot.RootRef{ID: id, Label: id, Path: dir, IsPrimary: id == "p"})
			}
			binding, _, err := first.CreateWorkerBranch(ctx, roots, "p", "job-reopen")
			testutil.FailErr(t, "prepare worker", err)
			root := binding.Root
			folders := make(map[string]string)
			tips := make(map[string]string)
			for _, r := range roots {
				name, err := projectroot.BranchDirForID(r.ID)
				testutil.FailErr(t, "resolve branch folder", err)
				dir := filepath.Join(root, name)
				folders[r.ID] = dir
				gittest.Run(t, dir, "checkout", "-b", "work")
				gittest.Run(t, dir, "commit", "--allow-empty", "-m", "worker "+r.ID)
				tips[r.ID] = strings.TrimSpace(gittest.Run(t, dir, "rev-parse", "HEAD"))
			}
			publish := func() checkpoint.Manifest {
				t.Helper()
				handled, err := PublishBranchCheckpoint(ctx, root)
				testutil.FailErr(t, "publish checkpoint", err)
				storeDir, id, ok := BranchCheckpoint(root)
				if !handled || !ok {
					t.Fatal("worker published no checkpoint")
				}
				store, err := checkpoint.NewStore(storeDir)
				testutil.FailErr(t, "open checkpoint store", err)
				manifest, err := store.LoadManifest(id)
				testutil.FailErr(t, "read checkpoint", err)
				return manifest
			}
			check := func(m checkpoint.Manifest, absent string) {
				t.Helper()
				for id, refs := range map[string]map[string]string{"p": m.PrivateGit.Refs, "s": m.PrivateGit.Roots["s"].Refs} {
					if id != absent && refs["refs/heads/work"] != tips[id] {
						t.Errorf("checkpoint %s lost root %s tip %s, got %v", m.CheckpointID, id, tips[id], refs)
					}
				}
			}
			prior := publish()
			check(prior, "")
			if missing != "" {
				testutil.FailErr(t, "remove repository", os.RemoveAll(filepath.Join(folders[missing], ".git")))
			}
			for range 2 {
				releaseBranchClaimState(root)
				sharedBranchViews.Delete(filepath.Clean(root))
				next := open()
				_, err = next.RecoverWorkerViews(ctx)
				testutil.FailErr(t, "recover worker", err)
				current := publish()
				check(current, missing)
				_, err = next.recovery.CollectGarbage(ctx)
				testutil.FailErr(t, "collect checkpoints", err)
				_, err = next.recovery.CheckpointStore().LoadManifest(prior.CheckpointID)
				t.Logf("previous checkpoint %s after collection: %v", prior.CheckpointID, err)
				prior = current
			}
		})
	}
}
