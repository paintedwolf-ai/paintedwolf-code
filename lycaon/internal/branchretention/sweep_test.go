package branchretention

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workcount/workcounttest"
	"github.com/lycaon/lycaon/internal/workspace"
)

type fixtureTree struct {
	jobID    string
	lastUsed time.Time
	bytes    int
}

func plantTrees(t *testing.T, branchRoot, project string, trees []fixtureTree) map[string]string {
	t.Helper()
	mgr := workspace.NewManager(branchRoot, platform.NewSelector(platform.Config{}), workspace.Filesystem{})
	paths := map[string]string{}
	for _, tree := range trees {
		source := filepath.Join(project, tree.jobID)
		testutil.FailErr(t, "create project", os.Mkdir(source, 0o755))
		roots := []projectroot.RootRef{{ID: "primary", Label: "primary", Path: source, IsPrimary: true}}
		testutil.FailErr(t, "seed project", os.WriteFile(filepath.Join(source, "payload.bin"), make([]byte, tree.bytes), 0o644))
		binding, _, err := mgr.CreateWorkerBranch(context.Background(), roots, "primary", tree.jobID)
		testutil.FailErr(t, "create "+tree.jobID, err)
		workspace.TouchBranchUse(binding.StateRoot, binding.Root)
		stamp := filepath.Join(enginepaths.MetaDirForBranchRoot(binding.Root), "LAST_USED")
		testutil.FailErr(t, "age "+tree.jobID, os.Chtimes(stamp, tree.lastUsed, tree.lastUsed))
		paths[tree.jobID] = binding.Root
	}
	return paths
}

func allocatedByJob(t *testing.T, branchRoot string) map[string]int64 {
	t.Helper()
	listed, err := workspace.ListJobTrees(t.Context(), branchRoot)
	testutil.FailErr(t, "list trees", err)
	out := map[string]int64{}
	for _, item := range listed {
		tree, err := workspace.MeasureJobTree(t.Context(), branchRoot, item)
		testutil.FailErr(t, "measure tree", err)
		out[tree.JobID] = tree.AllocatedBytes
	}
	return out
}

func TestSweepReclaimsIdleThenBudgetOldestFirst(t *testing.T) {
	branchRoot := t.TempDir()
	project := t.TempDir()
	now := time.Now()
	paths := plantTrees(t, branchRoot, project, []fixtureTree{
		{jobID: "idle-sealed", lastUsed: now.Add(-10 * 24 * time.Hour), bytes: 64 << 10},
		{jobID: "idle-unsealed", lastUsed: now.Add(-10 * 24 * time.Hour), bytes: 64 << 10},
		{jobID: "fresh-old", lastUsed: now.Add(-2 * time.Hour), bytes: 256 << 10},
		{jobID: "fresh-new", lastUsed: now.Add(-time.Minute), bytes: 256 << 10},
	})
	var evicted []string
	deps := Deps{
		BranchRoot: branchRoot,
		Jobs: func(context.Context) (map[string]JobState, error) {
			return map[string]JobState{
				"idle-sealed": {Sealed: true}, "idle-unsealed": {Sealed: false},
				"fresh-old": {Sealed: true}, "fresh-new": {Sealed: true},
			}, nil
		},
		Evict: func(ctx context.Context, root string) error {
			evicted = append(evicted, filepath.Base(root))
			return workspace.EvictJobTree(ctx, filepath.Dir(branchRoot), root, nil)
		},
		Now: func() time.Time { return now },
	}
	// The budget holds the trees that stay with room to spare, and not the oldest fresh tree on top;
	// the idle unsealed tree is never a candidate.
	allocated := allocatedByJob(t, branchRoot)
	budget := allocated["idle-unsealed"] + allocated["fresh-new"] + allocated["fresh-old"]/2
	cfg := Config{IdleAge: 7 * 24 * time.Hour, BudgetBytes: budget, SweepInterval: time.Hour}
	report, err := Sweep(context.Background(), deps, cfg)
	testutil.FailErr(t, "sweep", err)
	if report.EvictedIdle != 1 || report.EvictedBudget != 1 {
		t.Fatalf("report = %+v evicted=%v", report, evicted)
	}
	if len(evicted) != 2 || evicted[0] != "idle-sealed" || evicted[1] != "fresh-old" {
		t.Fatalf("evicted = %v want idle-sealed then fresh-old", evicted)
	}
	for _, kept := range []string{"idle-unsealed", "fresh-new"} {
		if present, readErr := workspace.BranchTreePresent(paths[kept]); readErr != nil || !present {
			t.Fatalf("%s should have been kept", kept)
		}
	}
	for _, gone := range []string{"idle-sealed", "fresh-old"} {
		if present, readErr := workspace.BranchTreePresent(paths[gone]); readErr != nil || present {
			t.Fatalf("%s should have been reclaimed", gone)
		}
	}
}

func TestSweepSkipsLeasedTrees(t *testing.T) {
	branchRoot := t.TempDir()
	now := time.Now()
	paths := plantTrees(t, branchRoot, t.TempDir(), []fixtureTree{
		{jobID: "held", lastUsed: now.Add(-30 * 24 * time.Hour), bytes: 1024},
	})
	release, err := workspace.AcquireBranchUse(context.Background(), filepath.Dir(branchRoot), paths["held"])
	testutil.FailErr(t, "lease", err)
	defer release()
	deps := Deps{
		BranchRoot: branchRoot,
		Jobs: func(context.Context) (map[string]JobState, error) {
			return map[string]JobState{"held": {Sealed: true}}, nil
		},
		Evict: func(ctx context.Context, root string) error {
			return workspace.EvictJobTree(ctx, filepath.Dir(branchRoot), root, nil)
		},
		Now: func() time.Time { return now },
	}
	report, err := Sweep(context.Background(), deps, Config{IdleAge: time.Hour, BudgetBytes: 1, SweepInterval: time.Hour})
	testutil.FailErr(t, "sweep", err)
	if present, readErr := workspace.BranchTreePresent(paths["held"]); readErr != nil || report.Skipped != 1 || report.EvictedIdle != 0 || !present {
		t.Fatalf("report = %+v", report)
	}
}

func TestDefaultConfigIsBounded(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.IdleAge != 7*24*time.Hour || cfg.BudgetBytes != 4<<30 || cfg.SweepInterval != time.Hour {
		t.Fatalf("bundled config = %+v", cfg)
	}
}

func TestSweepLoopCountsScheduledWakes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		passes := 0
		deps := Deps{BranchRoot: root, Jobs: func(context.Context) (map[string]JobState, error) {
			passes++
			return nil, nil
		}}
		workcounttest.CheckPeriodic(t, "branchretention.Run", time.Hour, func(ctx context.Context) error {
			return Run(ctx, deps, Config{SweepInterval: time.Hour})
		})
		if passes != 3 {
			t.Fatalf("sweeps = %d, want startup and two periodic passes", passes)
		}
	})
}

func TestSweepRequiresKnownAge(t *testing.T) {
	base, project := t.TempDir(), t.TempDir()
	now := time.Now()
	old := now.Add(-48 * time.Hour)
	tree := plantTrees(t, base, project, []fixtureTree{{jobID: "sealed", lastUsed: now, bytes: 16}})["sealed"]
	stamp := filepath.Join(enginepaths.MetaDirForBranchRoot(tree), "LAST_USED")
	testutil.FailErr(t, "age tree", os.Chtimes(tree, old, old))
	testutil.FailErr(t, "remove stamp", os.Remove(stamp))
	testutil.FailErr(t, "substitute invalid stamp", os.Symlink("LAST_USED", stamp))
	deps := Deps{
		BranchRoot: base,
		Jobs: func(context.Context) (map[string]JobState, error) {
			return map[string]JobState{"sealed": {Sealed: true}}, nil
		},
		Evict: func(ctx context.Context, root string) error {
			return workspace.EvictJobTree(ctx, filepath.Dir(base), root, nil)
		},
		Now: func() time.Time { return now },
	}
	cfg := Config{IdleAge: time.Hour, BudgetBytes: 1 << 20, SweepInterval: time.Hour}
	report, err := Sweep(t.Context(), deps, cfg)
	if present, readErr := workspace.BranchTreePresent(tree); readErr != nil || err != nil || report.Skipped != 1 || report.EvictedIdle != 0 || !present {
		t.Fatalf("unknown age: %+v err=%v", report, err)
	}
	testutil.FailErr(t, "restore absence", os.Remove(stamp))
	report, err = Sweep(t.Context(), deps, cfg)
	if present, readErr := workspace.BranchTreePresent(tree); readErr != nil || err != nil || report.EvictedIdle != 1 || present {
		t.Fatalf("unstamped tree: %+v err=%v", report, err)
	}
}

func TestSweepKeepsUnmeasuredTreeWithoutClearingHealthyTrees(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses mode 0000 permissions")
	}

	t.Run("under_budget_both_stay", func(t *testing.T) {
		base, project := t.TempDir(), t.TempDir()
		now := time.Now()
		trees := plantTrees(t, base, project, []fixtureTree{
			{jobID: "healthy", lastUsed: now, bytes: 64},
			{jobID: "closed", lastUsed: now, bytes: 64},
		})
		sub := filepath.Join(trees["closed"], "locked")
		testutil.FailErr(t, "mkdir locked", os.MkdirAll(sub, 0o755))
		testutil.FailErr(t, "write locked/a.txt", os.WriteFile(filepath.Join(sub, "a.txt"), []byte("x"), 0o600))
		testutil.FailErr(t, "chmod locked 0000", os.Chmod(sub, 0o000))
		t.Cleanup(func() { _ = os.Chmod(sub, 0o755) })

		deps := Deps{
			BranchRoot: base,
			Jobs: func(context.Context) (map[string]JobState, error) {
				return map[string]JobState{
					"healthy": {Sealed: true},
					"closed":  {Sealed: true},
				}, nil
			},
			Evict: func(ctx context.Context, root string) error {
				return workspace.EvictJobTree(ctx, filepath.Dir(base), root, nil)
			},
			Now: func() time.Time { return now },
		}
		cfg := Config{IdleAge: 24 * time.Hour, BudgetBytes: 1 << 30, SweepInterval: time.Hour}
		report, err := Sweep(t.Context(), deps, cfg)
		testutil.FailErr(t, "Sweep under budget with unmeasured tree", err)
		if report.EvictedIdle != 0 || report.EvictedBudget != 0 || report.Skipped != 1 {
			t.Fatalf("report = %+v, want EvictedIdle=0 EvictedBudget=0 Skipped=1", report)
		}
		if present, readErr := workspace.BranchTreePresent(trees["healthy"]); readErr != nil || !present {
			t.Fatal("healthy recent tree under budget must stay")
		}
		if present, readErr := workspace.BranchTreePresent(trees["closed"]); readErr != nil || !present {
			t.Fatal("unmeasured tree must be kept")
		}
	})

	t.Run("over_budget_by_measured_evicts_oldest_healthy", func(t *testing.T) {
		base, project := t.TempDir(), t.TempDir()
		now := time.Now()
		trees := plantTrees(t, base, project, []fixtureTree{
			{jobID: "older-healthy", lastUsed: now.Add(-2 * time.Hour), bytes: 64 << 10},
			{jobID: "newer-healthy", lastUsed: now.Add(-time.Minute), bytes: 64 << 10},
			{jobID: "closed", lastUsed: now.Add(-3 * time.Hour), bytes: 64 << 10},
		})
		sizes := allocatedByJob(t, base)
		sub := filepath.Join(trees["closed"], "locked")
		testutil.FailErr(t, "mkdir locked", os.MkdirAll(sub, 0o755))
		testutil.FailErr(t, "write locked/a.txt", os.WriteFile(filepath.Join(sub, "a.txt"), []byte("x"), 0o600))
		testutil.FailErr(t, "chmod locked 0000", os.Chmod(sub, 0o000))
		t.Cleanup(func() { _ = os.Chmod(sub, 0o755) })

		deps := Deps{
			BranchRoot: base,
			Jobs: func(context.Context) (map[string]JobState, error) {
				return map[string]JobState{
					"older-healthy": {Sealed: true},
					"newer-healthy": {Sealed: true},
					"closed":        {Sealed: true},
				}, nil
			},
			Evict: func(ctx context.Context, root string) error {
				return workspace.EvictJobTree(ctx, filepath.Dir(base), root, nil)
			},
			Now: func() time.Time { return now },
		}
		// Budget holds one healthy tree but not both measured healthy trees.
		cfg := Config{IdleAge: 24 * time.Hour, BudgetBytes: sizes["newer-healthy"], SweepInterval: time.Hour}
		report, err := Sweep(t.Context(), deps, cfg)
		testutil.FailErr(t, "Sweep over budget with unmeasured tree", err)
		if report.EvictedBudget != 1 || report.Skipped != 1 {
			t.Fatalf("report = %+v, want EvictedBudget=1 Skipped=1", report)
		}
		if present, readErr := workspace.BranchTreePresent(trees["older-healthy"]); readErr != nil || present {
			t.Fatal("oldest healthy sealed tree should be evicted when measured bytes exceed budget")
		}
		if present, readErr := workspace.BranchTreePresent(trees["newer-healthy"]); readErr != nil || !present {
			t.Fatal("newer healthy tree within budget must stay")
		}
		if present, readErr := workspace.BranchTreePresent(trees["closed"]); readErr != nil || !present {
			t.Fatal("unmeasured tree must be kept")
		}
	})
}
