package workspace_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspace"
)

func createBranch(t *testing.T, mgr *workspace.Manager, jobID string) (string, string) {
	t.Helper()
	project := t.TempDir()
	testutil.FailErr(t, "seed", os.WriteFile(filepath.Join(project, "main.go"), []byte("package main\n"), 0o644))
	roots := []projectroot.RootRef{{ID: "primary", Label: "primary", Path: project, IsPrimary: true}}
	binding, _, err := mgr.CreateWorkerBranch(context.Background(), roots, "primary", jobID)
	testutil.FailErr(t, "create branch", err)
	return project, binding.Root
}

func TestEvictJobTreeKeepsRecordAndRebuildRestores(t *testing.T) {
	branches := t.TempDir()
	mgr := workspace.NewManager(branches, platform.NewSelector(platform.Config{}), workspace.Filesystem{})
	_, root := createBranch(t, mgr, "job-evict")
	if present, readErr := workspace.BranchTreePresent(root); readErr != nil || !present {
		t.Fatal("fresh branch must read as present")
	}

	testutil.FailErr(t, "evict", workspace.EvictJobTree(context.Background(), filepath.Dir(mgr.BranchBase()), root, nil))
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatalf("tree survived eviction: %v", err)
	}
	if present, readErr := workspace.BranchTreePresent(root); readErr != nil || present {
		t.Fatal("evicted branch must not read as present")
	}
	roots, err := workspace.LoadBranchRoots(root)
	testutil.FailErr(t, "roots after eviction", err)
	if len(roots) != 1 || roots[0].ID != "primary" {
		t.Fatalf("roots = %+v", roots)
	}
	if _, err := workspace.LoadBranchLayout(root); err == nil {
		t.Fatal("layout must require the tree")
	}

	restored := false
	layout, err := mgr.RebuildWorkerWorkspace(context.Background(), root, func(_ context.Context, layout workspace.SandboxLayout, branchRoot string) error {
		restored = true
		if branchRoot != root || len(layout.Roots) != 1 {
			t.Fatalf("restore got %q %+v", branchRoot, layout)
		}
		return os.WriteFile(filepath.Join(branchRoot, "main.go"), []byte("rebuilt\n"), 0o644)
	})
	testutil.FailErr(t, "rebuild", err)
	if !restored || len(layout.Roots) != 1 {
		t.Fatalf("rebuild restored=%v layout=%+v", restored, layout)
	}
	if present, readErr := workspace.BranchTreePresent(root); readErr != nil || !present {
		t.Fatal("rebuilt branch must read as present")
	}
	if _, err := workspace.LoadBranchLayout(root); err != nil {
		testutil.FailErr(t, "layout after rebuild", err)
	}
	if stamp, err := os.Stat(filepath.Join(enginepaths.MetaDirForBranchRoot(root), "LAST_USED")); err != nil || stamp.ModTime().IsZero() {
		t.Fatal("rebuild must stamp last use")
	}
}

// Everybody who finds a branch without its tree may rebuild it. It is rebuilt once, and
// whoever waited gets that tree with what has been written to it since.
func TestACallerThatWaitedForARebuildGetsItsTree(t *testing.T) {
	mgr := workspace.NewManager(t.TempDir(), platform.NewSelector(platform.Config{}), workspace.Filesystem{})
	_, root := createBranch(t, mgr, "job-once")
	testutil.FailErr(t, "evict", workspace.EvictJobTree(t.Context(), filepath.Dir(mgr.BranchBase()), root, nil))
	const callers = 4
	var restores atomic.Int32
	results := make(chan error, callers)
	rebuild := func() {
		_, err := mgr.RebuildWorkerWorkspace(t.Context(), root, func(_ context.Context, _ workspace.SandboxLayout, branchRoot string) error {
			restores.Add(1)
			return os.WriteFile(filepath.Join(branchRoot, "main.go"), []byte("rebuilt\n"), 0o644)
		})
		if err == nil {
			_, err = os.Stat(filepath.Join(root, "main.go"))
		}
		results <- err
	}
	for range callers {
		go rebuild()
	}
	for range callers {
		testutil.FailErr(t, "rebuild", <-results)
	}
	if got := restores.Load(); got != 1 {
		t.Fatalf("the tree was rebuilt %d times", got)
	}
}

func TestEvictJobTreeRefusesWhileLeased(t *testing.T) {
	mgr := workspace.NewManager(t.TempDir(), platform.NewSelector(platform.Config{}), workspace.Filesystem{})
	_, root := createBranch(t, mgr, "job-lease")
	release, err := workspace.AcquireBranchUse(context.Background(), "", root)
	testutil.FailErr(t, "lease", err)
	if err := workspace.EvictJobTree(context.Background(), filepath.Dir(mgr.BranchBase()), root, nil); !errors.Is(err, workspace.ErrBranchInUse) {
		t.Fatalf("evict under lease = %v want ErrBranchInUse", err)
	}
	release()
	testutil.FailErr(t, "evict after release", workspace.EvictJobTree(context.Background(), filepath.Dir(mgr.BranchBase()), root, nil))
}

func TestListJobTreesReportsPresenceSizeAndLastUse(t *testing.T) {
	branches := t.TempDir()
	mgr := workspace.NewManager(branches, platform.NewSelector(platform.Config{}), workspace.Filesystem{})
	_, kept := createBranch(t, mgr, "job-kept")
	_, evicted := createBranch(t, mgr, "job-evicted")
	old := time.Now().Add(-48 * time.Hour)
	workspace.TouchBranchUse("", kept)
	stamp := filepath.Join(enginepaths.MetaDirForBranchRoot(kept), "LAST_USED")
	testutil.FailErr(t, "age stamp", os.Chtimes(stamp, old, old))
	testutil.FailErr(t, "evict", workspace.EvictJobTree(context.Background(), filepath.Dir(mgr.BranchBase()), evicted, nil))

	listed, err := workspace.ListJobTrees(context.Background(), branches)
	testutil.FailErr(t, "list", err)
	if len(listed) != 2 {
		t.Fatalf("listed = %+v", listed)
	}
	byJob := map[string]workspace.MeasuredJobTree{}
	for _, item := range listed {
		tree, err := workspace.MeasureJobTree(context.Background(), branches, item)
		testutil.FailErr(t, "measure", err)
		byJob[tree.JobID] = tree
	}
	if len(byJob) != 2 {
		t.Fatalf("byJob = %+v", byJob)
	}
	if got := byJob["job-kept"]; got.Presence != workspace.TreePresent || !got.Measured || got.AllocatedBytes <= 0 || got.LastUsed.After(old.Add(time.Second)) {
		t.Fatalf("kept = %+v", got)
	}
	if got := byJob["job-evicted"]; got.Presence != workspace.TreeAbsent || !got.Measured || got.AllocatedBytes != 0 {
		t.Fatalf("evicted = %+v", got)
	}
}

func TestEvictVerifiedCheckpointBranchKeepsPhysicalCopyInInventory(t *testing.T) {
	branches := t.TempDir()
	mgr := workspace.NewManager(branches, platform.NewSelector(platform.Config{}), workspace.Filesystem{})
	project, root := createBranch(t, mgr, "job-cp-evict")

	cpStore, err := checkpoint.NewStore(t.TempDir())
	testutil.FailErr(t, "checkpoint.NewStore", err)
	coord, err := recovery.NewCoordinator(recovery.CoordinatorConfig{
		RootDir:         t.TempDir(),
		CheckpointStore: cpStore,
		MountReconciler: recovery.ConnectionReconciler{},
	})
	testutil.FailErr(t, "recovery.NewCoordinator", err)

	adp := adapter.NewEagerCopyAdapter()
	prepReq := adapter.PrepareRequest{
		ViewID:     "view-cp-evict",
		BackingDir: filepath.Join(enginepaths.MetaDirForBranchRoot(root), enginepaths.WorkerBacking.Name()),
		RuntimeDir: t.TempDir(),
		Grants:     []adapter.RootGrant{{RootID: "primary", Label: "primary", SourcePath: project, IsPrimary: true}},
	}
	view, err := adp.Prepare(t.Context(), prepReq)
	testutil.FailErr(t, "adp.Prepare", err)
	defer func() { _, _ = adp.Release(t.Context(), view.ViewID) }()

	_, err = view.Core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "main.go"}, []byte("package main // cp1\n"), 0o644)
	testutil.FailErr(t, "WriteFile", err)

	pub, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{
		Core:             view.Core,
		Store:            cpStore,
		WorkerID:         "job-cp-evict",
		TaskID:           "t-1",
		ProjectID:        "p-1",
		SourceGeneration: "g-1",
		SelectedRoots:    []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: project, IsPrimary: true}},
	})
	testutil.FailErr(t, "NewPublisher", err)
	_, err = pub.Publish(t.Context(), checkpoint.PublishRequest{CheckpointID: "cp-1"})
	testutil.FailErr(t, "Publish cp-1", err)
	testutil.FailErr(t, "SaveWorkerJournal", coord.SaveWorkerJournal(recovery.WorkerLifecycleJournal{
		FormatVersion:             recovery.FormatVersion,
		WorkerID:                  "job-cp-evict",
		ViewID:                    view.ViewID,
		TaskID:                    "t-1",
		ProjectID:                 "p-1",
		AdapterID:                 adp.ID(),
		LastPublishedCheckpointID: "cp-1",
		BackingDir:                view.BackingDir,
	}))

	mgr.WithRecovery(coord)
	// An unsealed mutation must prevent eviction.
	_, err = view.Core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "main.go"}, []byte("package main // unsealed\n"), 0o644)
	testutil.FailErr(t, "WriteFile unsealed", err)
	if err := mgr.EvictWorkerBranch(t.Context(), root, nil); !errors.Is(err, recovery.ErrEvictUnsealedWorkRefused) {
		t.Fatalf("expected ErrEvictUnsealedWorkRefused, got %v", err)
	}

	// Publish the working storage, then change the physical tree.
	_, err = pub.Publish(t.Context(), checkpoint.PublishRequest{CheckpointID: "cp-2"})
	testutil.FailErr(t, "Publish cp-2", err)
	testutil.FailErr(t, "RecordTransition", coord.RecordTransition("job-cp-evict", view.ViewID, recovery.PhasePublication, recovery.StateCommitted, "cp-2", "publish", nil, false))

	_, err = adp.Release(t.Context(), view.ViewID)
	testutil.FailErr(t, "disconnect", err)
	late := filepath.Join(root, "after-publication")
	testutil.FailErr(t, "write after publication", os.WriteFile(late, []byte("late"), 0o600))
	refusal := mgr.EvictWorkerBranch(t.Context(), root, nil)
	if got, err := os.ReadFile(late); refusal == nil || err != nil || string(got) != "late" {
		t.Fatalf("eviction after late edit returned %v, recovered %q (%v)", refusal, got, err)
	}
	testutil.FailErr(t, "withdraw late edit", os.Remove(late))

	for _, body := range []string{"package main\n", "package main // unsealed\n"} {
		file := filepath.Join(root, "main.go")
		testutil.FailErr(t, "set physical file", os.WriteFile(file, []byte(body), 0o644))
		if err := mgr.EvictWorkerBranch(t.Context(), root, nil); !errors.Is(err, workspace.ErrBranchRetained) {
			t.Fatalf("eviction with %q: %v", body, err)
		}
		if got, err := os.ReadFile(file); err != nil || string(got) != body {
			t.Fatalf("physical file after refusal: %q, %v", got, err)
		}
	}

	listed, err := workspace.ListJobTrees(t.Context(), branches)
	testutil.FailErr(t, "ListJobTrees", err)
	for _, item := range listed {
		if item.JobID != "job-cp-evict" || item.Root != root {
			continue
		}
		measured, err := workspace.MeasureJobTree(t.Context(), branches, item)
		testutil.FailErr(t, "MeasureJobTree", err)
		if measured.Presence == workspace.TreePresent && measured.Measured && measured.AllocatedBytes > 0 {
			return
		}
	}
	t.Fatalf("missing worker copy: %+v", listed)
}

func TestRebuildLeavesReplacementAtEvictedAddress(t *testing.T) {
	ctx := t.Context()
	mgr := workspace.NewManager(t.TempDir(), platform.NewSelector(platform.Config{}), workspace.Filesystem{})
	_, root := createBranch(t, mgr, "job-replaced")
	testutil.FailErr(t, "evict", workspace.EvictJobTree(ctx, filepath.Dir(mgr.BranchBase()), root, nil))
	testutil.FailErr(t, "replace with unrelated folder", os.Mkdir(root, 0o700))
	foreign := filepath.Join(root, "foreign")
	testutil.FailErr(t, "write unrelated content", os.WriteFile(foreign, []byte("keep"), 0o600))
	before, err := os.Stat(root)
	testutil.FailErr(t, "identify replacement", err)
	called := false
	_, err = mgr.RebuildWorkerWorkspace(ctx, root, func(context.Context, workspace.SandboxLayout, string) error {
		called = true
		return nil
	})
	after, statErr := os.Stat(root)
	if data, readErr := os.ReadFile(foreign); readErr != nil || string(data) != "keep" {
		t.Fatalf("replacement contents = %q, %v", data, readErr)
	}
	if !errors.Is(err, workspace.ErrBranchRetained) || called || statErr != nil || !os.SameFile(before, after) {
		t.Fatalf("replacement after restore: called=%v stat=%v err=%v", called, statErr, err)
	}
}

func TestUnreadableTreeRecordPreservesWorkerFiles(t *testing.T) {
	mgr := workspace.NewManager(t.TempDir(), platform.NewSelector(platform.Config{}), workspace.Filesystem{})
	_, root := createBranch(t, mgr, "job-damaged-record")
	file := filepath.Join(root, "unpublished.txt")
	testutil.FailErr(t, "write edit", os.WriteFile(file, []byte("unsaved"), 0o600))
	record := filepath.Join(enginepaths.MetaDirForBranchRoot(root), enginepaths.WorkerRecord.Name())
	meta, err := workspace.LoadJobMeta(filepath.Dir(record))
	testutil.FailErr(t, "read metadata", err)
	meta.Settled, meta.SnapshotComplete = true, true
	raw, err := json.Marshal(meta)
	testutil.FailErr(t, "encode contradictory metadata", err)
	testutil.FailErr(t, "write contradictory metadata", os.WriteFile(record, raw, 0o600))
	if present, err := workspace.BranchTreePresent(root); err == nil || present {
		t.Fatalf("contradictory record gave present=%t, err=%v", present, err)
	}
	testutil.FailErr(t, "damage record", os.WriteFile(record, []byte("{"), 0o600))
	if present, err := workspace.BranchTreePresent(root); err == nil || present {
		t.Fatalf("damaged record gave present=%t, err=%v", present, err)
	}
	if err := workspace.EvictJobTree(t.Context(), filepath.Dir(mgr.BranchBase()), root, nil); err == nil {
		t.Fatal("evicted a branch with an unreadable record")
	}
	if got, err := os.ReadFile(file); err != nil || string(got) != "unsaved" {
		t.Fatalf("lost edit after damaged record: %q, %v", got, err)
	}
}
