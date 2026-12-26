package workspace_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspace"
)

func seedSandbox(t *testing.T, sandboxRoot, primary, jobID string) string {
	t.Helper()
	dir := enginepaths.JobBranchDir(sandboxRoot, primary, jobID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		testutil.FailErr(t, "mkdir sandbox", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "touch.txt"), []byte("x"), 0o644); err != nil {
		testutil.FailErr(t, "write sandbox file", err)
	}
	return dir
}

func retainedJobIDs(ids map[string]struct{}) func(context.Context) (map[string]struct{}, error) {
	return func(context.Context) (map[string]struct{}, error) { return ids, nil }
}

func TestReconcileStaleSandboxesRemovesOrphans(t *testing.T) {
	sandboxRoot := t.TempDir()
	primary := t.TempDir()
	stale := seedSandbox(t, sandboxRoot, primary, "stale-id")
	keep := seedSandbox(t, sandboxRoot, primary, "keep-id")

	retain := map[string]struct{}{"keep-id": {}}
	removed, err := workspace.ReconcileStaleSandboxes(context.Background(), sandboxRoot, primary, nil, retainedJobIDs(retain))
	testutil.FailErr(t, "ReconcileStaleSandboxes", err)
	if removed != 1 {
		t.Fatalf("removed = %d want 1", removed)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatal("stale sandbox should be removed")
	}
	if _, err := os.Stat(keep); err != nil {
		testutil.FailErr(t, "retained sandbox", err)
	}
}

func TestReconcileStaleSandboxesIgnoresConcurrentCreate(t *testing.T) {
	sandboxRoot := t.TempDir()
	primary := t.TempDir()
	stale := seedSandbox(t, sandboxRoot, primary, "stale-id")
	created := ""

	removed, err := workspace.ReconcileStaleSandboxes(
		context.Background(), sandboxRoot, primary, nil,
		func(context.Context) (map[string]struct{}, error) {
			created = seedSandbox(t, sandboxRoot, primary, "new-id")
			return nil, nil
		},
	)
	testutil.FailErr(t, "ReconcileStaleSandboxes", err)
	if removed != 1 {
		t.Fatalf("removed = %d want only the snapshotted stale sandbox", removed)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatal("snapshotted stale sandbox should be removed")
	}
	if _, err := os.Stat(created); err != nil {
		testutil.FailErr(t, "concurrently created sandbox", err)
	}
}

func TestReconcileStaleSandboxesScopedPerProject(t *testing.T) {
	sandboxRoot := t.TempDir()
	projA := t.TempDir()
	projB := t.TempDir()
	other := seedSandbox(t, sandboxRoot, projB, "b-job")
	seedSandbox(t, sandboxRoot, projA, "a-job")

	removed, err := workspace.ReconcileStaleSandboxes(context.Background(), sandboxRoot, projA, nil, retainedJobIDs(nil))
	testutil.FailErr(t, "ReconcileStaleSandboxes", err)
	if removed != 1 {
		t.Fatalf("removed = %d want 1 (project A only)", removed)
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatal("sibling project sandbox must be untouched")
	}
}

func seedSandboxPair(t *testing.T, sandboxRoot, primary, jobID string) (jobDir, metaDir string) {
	t.Helper()
	jobDir = seedSandbox(t, sandboxRoot, primary, jobID)
	metaDir = enginepaths.MetaDirForBranchRoot(jobDir)
	if err := os.MkdirAll(metaDir, 0o700); err != nil {
		testutil.FailErr(t, "mkdir meta", err)
	}
	if err := os.WriteFile(filepath.Join(metaDir, "state.json"), []byte(`{"strategy":"direct_copy"}`), 0o600); err != nil {
		testutil.FailErr(t, "write meta", err)
	}
	return jobDir, metaDir
}

func TestReconcileStaleSandboxesRemovesJobAndMetaTogether(t *testing.T) {
	sandboxRoot := t.TempDir()
	primary := t.TempDir()
	staleJob, staleMeta := seedSandboxPair(t, sandboxRoot, primary, "stale-id")
	keepJob, keepMeta := seedSandboxPair(t, sandboxRoot, primary, "keep-id")

	removed, err := workspace.ReconcileStaleSandboxes(context.Background(), sandboxRoot, primary, nil, retainedJobIDs(map[string]struct{}{"keep-id": {}}))
	testutil.FailErr(t, "ReconcileStaleSandboxes", err)
	if removed != 1 {
		t.Fatalf("removed = %d want 1", removed)
	}
	if _, err := os.Stat(staleJob); !os.IsNotExist(err) {
		t.Fatal("stale job tree should be removed")
	}
	if _, err := os.Stat(staleMeta); !os.IsNotExist(err) {
		t.Fatal("stale job meta should be removed with the tree")
	}
	if _, err := os.Stat(keepJob); err != nil {
		testutil.FailErr(t, "retained job", err)
	}
	if _, err := os.Stat(keepMeta); err != nil {
		testutil.FailErr(t, "retained meta", err)
	}
}

func TestReconcileStaleSandboxesDoesNotTreatMetaAsJob(t *testing.T) {
	sandboxRoot := t.TempDir()
	primary := t.TempDir()
	job, meta := seedSandboxPair(t, sandboxRoot, primary, "81157094-653f-4496-b675-dcf887c2d4b4")

	removed, err := workspace.ReconcileStaleSandboxes(context.Background(), sandboxRoot, primary, nil, retainedJobIDs(map[string]struct{}{
		"81157094-653f-4496-b675-dcf887c2d4b4": {},
	}))
	testutil.FailErr(t, "ReconcileStaleSandboxes", err)
	if removed != 0 {
		t.Fatalf("removed = %d want 0 — live meta is not a job", removed)
	}
	if _, err := os.Stat(job); err != nil {
		testutil.FailErr(t, "live job", err)
	}
	if _, err := os.Stat(meta); err != nil {
		testutil.FailErr(t, "live meta", err)
	}
}

func TestReconcileStaleSandboxesRemovesOrphanMeta(t *testing.T) {
	sandboxRoot := t.TempDir()
	primary := t.TempDir()
	job := seedSandbox(t, sandboxRoot, primary, "gone-job")
	meta := enginepaths.MetaDirForBranchRoot(job)
	if err := os.MkdirAll(meta, 0o700); err != nil {
		testutil.FailErr(t, "mkdir meta", err)
	}
	if err := os.RemoveAll(job); err != nil {
		testutil.FailErr(t, "remove job tree", err)
	}

	removed, err := workspace.ReconcileStaleSandboxes(context.Background(), sandboxRoot, primary, nil, retainedJobIDs(nil))
	testutil.FailErr(t, "ReconcileStaleSandboxes", err)
	if removed != 1 {
		t.Fatalf("removed = %d want 1 orphan meta", removed)
	}
	if _, err := os.Stat(meta); !os.IsNotExist(err) {
		t.Fatal("orphan meta should be removed")
	}
}

func TestSandboxWithAMountBoundaryIsNeverRemoved(t *testing.T) {
	if _, err := os.Stat("/dev"); err != nil {
		t.Skip("no distinct filesystem to stand in for a mount")
	}
	if mounted, err := adapter.MountBoundaryPresent("/dev"); err != nil || !mounted {
		t.Skipf("/dev is not a mount boundary here: mounted=%t err=%v", mounted, err)
	}
	if err := workspace.RefuseMountedBranch("/dev"); !errors.Is(err, workspace.ErrBranchMounted) {
		t.Fatalf("mount boundary at the root: %v", err)
	}
	if err := workspace.RefuseMountedBranch("/"); !errors.Is(err, workspace.ErrBranchMounted) {
		t.Fatalf("mount boundary beneath the root: %v", err)
	}
	plain := t.TempDir()
	if err := workspace.RefuseMountedBranch(plain); err != nil {
		t.Fatalf("plain tree: %v", err)
	}
	if err := workspace.RefuseMountedBranch(filepath.Join(plain, "absent")); err != nil {
		t.Fatalf("absent tree: %v", err)
	}
}

func TestOrphanMetadataRequiresAMissingTree(t *testing.T) {
	for _, step := range []int{1, 2} {
		base, primary := t.TempDir(), t.TempDir()
		job, meta := seedSandboxPair(t, base, primary, "lost")
		testutil.FailErr(t, "evict tree", os.RemoveAll(job))
		testutil.FailErr(t, "keep metadata", os.WriteFile(filepath.Join(meta, "record"), []byte("kept"), 0o600))
		reads := 0
		load := func(context.Context) (map[string]struct{}, error) {
			reads++
			if reads == step {
				testutil.FailErr(t, "replace absent tree", os.WriteFile(job, []byte("new"), 0o600))
			}
			return nil, nil
		}
		removed, err := workspace.ReconcileStaleSandboxes(t.Context(), base, primary, nil, load)
		data, readErr := os.ReadFile(filepath.Join(meta, "record"))
		if removed != 0 || err == nil || readErr != nil || string(data) != "kept" {
			t.Fatalf("unexpected file on read %d: removed=%d err=%v record=%q read=%v", step, removed, err, data, readErr)
		}
	}
}

func TestReconcileStaleSandboxesPreservesEntrySpelling(t *testing.T) {
	sandboxRoot := t.TempDir()
	primary := t.TempDir()
	worker := seedSandbox(t, sandboxRoot, primary, "job")
	other := filepath.Join(filepath.Dir(worker), " job")
	testutil.FailErr(t, "create sibling", os.Mkdir(other, 0o700))
	var settled string
	settle := func(_ context.Context, job, root string) error {
		if job != " job" || root != other {
			t.Fatalf("changed sibling identity: job=%q root=%q", job, root)
		}
		settled = root
		return nil
	}
	n, err := workspace.ReconcileStaleSandboxes(t.Context(), sandboxRoot, primary, settle, retainedJobIDs(map[string]struct{}{"job": {}}))
	testutil.FailErr(t, "sweep exact sibling", err)
	if settled != other || n != 1 {
		t.Fatalf("settled %q and removed %d", settled, n)
	}
	if _, err := os.Lstat(other); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale sibling remains: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(worker, "touch.txt")); err != nil || string(data) != "x" {
		t.Fatalf("retained worker changed: %q err=%v", data, err)
	}
}
