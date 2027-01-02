package workspace

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

func TestReopenedCheckpointKeepsEveryIntactRepository(t *testing.T) {
	for _, tc := range []struct{ plain, missing string }{
		{}, {missing: "p"}, {missing: "s"}, {plain: "p"}, {plain: "s"},
	} {
		t.Run("plain-"+tc.plain+"/missing-"+tc.missing, func(t *testing.T) {
			missing := tc.missing
			ctx := t.Context()
			branches := t.TempDir()
			open := func() *Manager {
				return newMaterializedManager(t, branches, platform.NewSelector(platform.Config{}), nil)
			}
			first := open()
			var roots []projectroot.RootRef
			for _, id := range []string{"p", "s"} {
				dir := materializedSource(t)
				if id != tc.plain {
					gittest.InitCommit(t, dir, "base "+id)
				}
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
				if r.ID == tc.plain {
					continue
				}
				gittest.Run(t, dir, "checkout", "-b", "work")
				gittest.Run(t, dir, "commit", "--allow-empty", "-m", "worker "+r.ID)
				tips[r.ID] = strings.TrimSpace(gittest.Run(t, dir, "rev-parse", "HEAD"))
			}
			publish := func() checkpoint.Manifest {
				t.Helper()
				publishedID, err := PublishBranchCheckpoint(ctx, first.placement.stateRoot, root)
				testutil.FailErr(t, "publish checkpoint", err)
				storeDir, id, err := ReadBranchCheckpoint(root)
				if err != nil || publishedID == "" || publishedID != id {
					t.Fatalf("worker published no checkpoint: %v", err)
				}
				store, err := checkpoint.NewStore(storeDir)
				testutil.FailErr(t, "open checkpoint store", err)
				manifest, err := store.LoadManifest(id)
				testutil.FailErr(t, "read checkpoint", err)
				return manifest
			}
			check := func(m checkpoint.Manifest) {
				t.Helper()
				if tc.plain != "" && (m.PrivateGit.HeadRef != "" && tc.plain == "p" || m.PrivateGit.Roots[tc.plain].HeadRef != "") {
					t.Fatalf("plain folder %s acquired a Git HEAD", tc.plain)
				}
				for id, refs := range map[string]map[string]string{"p": m.PrivateGit.Refs, "s": m.PrivateGit.Roots["s"].Refs} {
					if refs["refs/heads/work"] != tips[id] {
						t.Errorf("checkpoint %s lost root %s tip %s, got %v", m.CheckpointID, id, tips[id], refs)
					}
				}
			}
			prior := publish()
			check(prior)
			if missing != "" {
				testutil.FailErr(t, "remove repository", os.RemoveAll(filepath.Join(folders[missing], ".git")))
			}
			refused := func() {
				t.Helper()
				publishedID, err := PublishBranchCheckpoint(ctx, first.placement.stateRoot, root)
				var lost *MissingRepositoryError
				if publishedID != "" || !errors.As(err, &lost) || lost.Repository != folders[missing] || lost.Folder != root {
					t.Fatalf("publish with %s missing: published %v, error %v", missing, publishedID, err)
				}
				if _, id, err := ReadBranchCheckpoint(root); err != nil || id != prior.CheckpointID {
					t.Fatalf("checkpoint after refusal = %q (err=%v), want %q", id, err, prior.CheckpointID)
				}
			}
			if missing != "" {
				refused()
			} else {
				prior = publish()
				check(prior)
			}
			for range 2 {
				releaseBranchClaimState(root)
				sharedBranchViews.Delete(filepath.Clean(root))
				next := open()
				_, err = next.RecoverWorkerViews(ctx)
				testutil.FailErr(t, "recover worker", err)
				if missing == "" {
					prior = publish()
					check(prior)
				} else {
					refused()
					intact := "job-reopen"
					if missing == "p" {
						intact += "-s"
					}
					if _, ok := next.privateGit.RepoMetrics(intact, "."); !ok {
						t.Fatalf("intact view %s not adopted", intact)
					}
				}
				_, err = next.recovery.CollectGarbage(ctx)
				testutil.FailErr(t, "collect checkpoints", err)
				saved, err := next.recovery.CheckpointStore().LoadManifest(prior.CheckpointID)
				testutil.FailErr(t, "load whole checkpoint after collection", err)
				check(saved)
			}
		})
	}
}

func TestReadOnlySurveyNeedsTheRecordedBase(t *testing.T) {
	for _, fault := range []string{"metadata", "parents"} {
		t.Run(fault, func(t *testing.T) {
			ctx := t.Context()
			branches := t.TempDir()
			manager := newMaterializedManager(t, branches, platform.NewSelector(platform.Config{}), nil)
			binding, err := manager.CreateWorkerWorkspace(ctx, materializedSource(t), "read-only")
			testutil.FailErr(t, "prepare branch", err)
			root := binding.Root
			releaseBranchClaimState(root)
			sharedBranchViews.Delete(filepath.Clean(root))
			dir := enginepaths.MetaDirForBranchRoot(root)
			meta, err := LoadJobMeta(dir)
			testutil.FailErr(t, "load original metadata", err)
			switch fault {
			case "metadata":
				testutil.FailErr(t, "damage metadata", os.WriteFile(jobMetaPath(dir), []byte("{"), 0o600))
			case "parents":
				meta.ParentCheckpointIDs = []string{"absent"}
				testutil.FailErr(t, "record unavailable parent", WriteJobMeta(dir, meta))
			}
			if paths, handled, err := viewChanges(ctx, root, ReviewBranch, BranchEvidence{}); !handled || err == nil {
				t.Fatalf("survey without a base returned paths %v, handled %v, err %v", paths, handled, err)
			}
		})
	}
}
