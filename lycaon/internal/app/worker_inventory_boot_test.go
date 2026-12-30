package app

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/branchretention"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspace"
)

func TestBuildAndSweepSurviveUnreadableWorkerFolder(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses mode 0000 permissions")
	}

	cases := []struct {
		name   string
		damage func(t *testing.T, damagedRoot string)
	}{
		{
			name: "closed_subfolder",
			damage: func(t *testing.T, damagedRoot string) {
				sub := filepath.Join(damagedRoot, "sub")
				testutil.FailErr(t, "mkdir sub", os.MkdirAll(sub, 0o755))
				testutil.FailErr(t, "write sub/inner.txt", os.WriteFile(filepath.Join(sub, "inner.txt"), []byte("secret\n"), 0o600))
				testutil.FailErr(t, "chmod sub 0000", os.Chmod(sub, 0o000))
				t.Cleanup(func() { _ = os.Chmod(sub, 0o755) })
			},
		},
		{
			name: "closed_worker_folder",
			damage: func(t *testing.T, damagedRoot string) {
				testutil.FailErr(t, "chmod worker folder 0000", os.Chmod(damagedRoot, 0o000))
				t.Cleanup(func() { _ = os.Chmod(damagedRoot, 0o755) })
			},
		},
		{
			name: "unreadable_record",
			damage: func(t *testing.T, damagedRoot string) {
				metaDir := enginepaths.MetaDirForBranchRoot(damagedRoot)
				testutil.FailErr(t, "chmod meta dir 0000", os.Chmod(metaDir, 0o000))
				t.Cleanup(func() { _ = os.Chmod(metaDir, 0o755) })
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("LYCAON_LLM_MOCK", "1")
			t.Setenv("LYCAON_API_TOKEN", "test-token")
			t.Setenv("LYCAON_TEST", "1")

			cfg := recoveryTestConfig(t)
			seedStore, err := db.Open(cfg.DBPath)
			testutil.FailErr(t, "seed store", err)
			testutil.FailErr(t, "close seed store", seedStore.Close())
			stateRoot := filepath.Dir(cfg.DBPath)
			branchRoot := enginepaths.WorkerBranchesRootUnder(stateRoot)
			mgr := workspace.NewManager(branchRoot, platform.NewSelector(platform.Config{}), workspace.Filesystem{})

			project := t.TempDir()
			testutil.FailErr(t, "seed project", os.WriteFile(filepath.Join(project, "main.go"), []byte("package main\n"), 0o644))
			roots := []projectroot.RootRef{{ID: "primary", Label: "primary", Path: project, IsPrimary: true}}

			healthy, _, err := mgr.CreateWorkerBranch(t.Context(), roots, "primary", "job-healthy")
			testutil.FailErr(t, "create healthy branch", err)
			damaged, _, err := mgr.CreateWorkerBranch(t.Context(), roots, "primary", "job-damaged")
			testutil.FailErr(t, "create damaged branch", err)

			old := time.Now().Add(-48 * time.Hour)
			for _, root := range []string{healthy.Root, damaged.Root} {
				workspace.TouchBranchUse(stateRoot, root)
				stamp := filepath.Join(enginepaths.MetaDirForBranchRoot(root), "LAST_USED")
				testutil.FailErr(t, "age stamp", os.Chtimes(stamp, old, old))
			}

			tc.damage(t, damaged.Root)

			// 1. App startup through Build must succeed and serve healthy status.
			built, err := Build(t.Context(), cfg)
			testutil.FailErr(t, "Build with damaged worker folder", err)
			t.Cleanup(func() { _ = built.Close() })
			if body := getHealth(t, built.Server); body["status"] != "ok" {
				t.Fatalf("health status = %v, want ok", body["status"])
			}

			// 2. Listing must find both workers without failing.
			listed, err := workspace.ListJobTrees(t.Context(), branchRoot)
			testutil.FailErr(t, "ListJobTrees", err)
			found := map[string]bool{}
			for _, tree := range listed {
				found[tree.JobID] = true
			}
			if !found["job-healthy"] || !found["job-damaged"] {
				t.Fatalf("listed jobs = %v, want both job-healthy and job-damaged", found)
			}

			// 3. Healthy worker remains usable/resumable.
			if _, err := workspace.LoadBranchLayout(healthy.Root); err != nil {
				t.Fatalf("healthy worker layout unreadable: %v", err)
			}

			// 4. Settings inventory must answer and count the unmeasurable folder as unavailable.
			inv, err := branchretention.Inventory(t.Context(), branchRoot)
			testutil.FailErr(t, "Settings Inventory", err)
			if !inv.Present || inv.Unavailable < 1 {
				t.Fatalf("Settings Inventory = %+v, want Present=true Unavailable>=1", inv)
			}

			// 5. Sweep must reclaim the healthy sealed worker and keep the unmeasurable one.
			rep, err := branchretention.Sweep(t.Context(), branchretention.Deps{
				BranchRoot: branchRoot,
				Jobs: func(context.Context) (map[string]branchretention.JobState, error) {
					return map[string]branchretention.JobState{
						"job-healthy": {Sealed: true},
						"job-damaged": {Sealed: true},
					}, nil
				},
				Evict: func(ctx context.Context, root string) error {
					return workspace.EvictJobTree(ctx, stateRoot, root, nil)
				},
			}, branchretention.Config{IdleAge: 24 * time.Hour, BudgetBytes: 1 << 30})
			testutil.FailErr(t, "Sweep", err)
			if rep.EvictedIdle != 1 || rep.Skipped < 1 {
				t.Fatalf("Sweep report = %+v, want EvictedIdle=1 Skipped>=1", rep)
			}
			if _, err := os.Lstat(healthy.Root); !os.IsNotExist(err) {
				t.Fatalf("healthy sealed tree was not reclaimed: %v", err)
			}
			if _, err := os.Lstat(damaged.Root); err != nil {
				t.Fatalf("unmeasurable tree was not kept: %v", err)
			}
		})
	}
}
