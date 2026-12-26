package worker

import (
	"archive/zip"
	"context"
	"database/sql"
	"errors"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/backup"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

// TestCompletedOverlaySurvivesTreeEviction runs the whole cycle: a write
// worker completes, its overlay is sealed, retention reclaims the tree, and
// the merge still lands because the branch is rebuilt on demand.
func TestCompletedOverlaySurvivesTreeEviction(t *testing.T) {
	for _, relocate := range []bool{false, true} {
		name := "eviction"
		if relocate {
			name = "relocated archive"
		}
		t.Run(name, func(t *testing.T) { testCompletedOverlaySurvivesTreeEviction(t, relocate) })
	}
}

func testCompletedOverlaySurvivesTreeEviction(t *testing.T, relocate bool) {
	ctx := context.Background()
	project := t.TempDir()
	testutil.FailErr(t, "seed main", os.WriteFile(filepath.Join(project, "main.go"), []byte("package main\n"), 0o644))
	testutil.FailErr(t, "seed keep", os.WriteFile(filepath.Join(project, "keep.txt"), []byte("keep\n"), 0o644))
	testutil.FailErr(t, "seed gone", os.WriteFile(filepath.Join(project, "gone.txt"), []byte("gone\n"), 0o644))
	sqlDB := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProjectRootWithID(t, sqlDB, testdbseed.DefaultProjectID, "root-id", project)

	branches := filepath.Join(testbaseline.DataDir(t, sqlDB), "worker-branches")
	mgr := workspace.NewManager(branches, platform.NewSelector(platform.Config{}), workspace.Filesystem{})
	qServices := NewSQLServices(sqlDB, 4)
	q := qServices.Queue
	q.Branches.SetBaselineStore(sourceledger.New(sqlDB, filepath.Join(testbaseline.DataDir(t, sqlDB), "source-content"), sourceledger.Timing{}).Baselines)
	q.Branches.SetWorkerWorkspaceManager(earlierFormatBranches{mgr})

	id, err := q.Enqueue(ctx, api.WorkerTask{ProjectID: testdbseed.DefaultProjectID, WorkspacePath: project, WorkspaceRootID: "root-id",
		Scope:     &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"."}},
		AgentType: "implementer", Prompt: "Change main.go", Brief: "Change main.go",
	})
	testutil.FailErr(t, "enqueue", err)
	provisioning, err := q.Branches.ListBranchJobs(ctx)
	testutil.FailErr(t, "list branch ownership before workspace publication", err)
	if len(provisioning) != 1 || provisioning[0].ID != id || provisioning[0].Sealed {
		t.Fatalf("pending branch ownership = %+v", provisioning)
	}
	claimed, err := q.ClaimNext(ctx, ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim next", err)
	claimed, err = q.Branches.ClaimWorkerBranch(ctx, claimed.ID)
	testutil.FailErr(t, "claim branch", err)
	root := claimed.WorkspaceRoot
	testutil.FailErr(t, "edit", os.WriteFile(filepath.Join(root, "main.go"), []byte("package worker\n"), 0o644))
	testutil.FailErr(t, "add", os.WriteFile(filepath.Join(root, "added.go"), []byte("package added\n"), 0o644))
	testutil.FailErr(t, "delete", os.Remove(filepath.Join(root, "gone.txt")))

	committed, err := q.Complete(ctx, claimed, api.WorkerResult{Status: "complete", Summary: "done"})
	testutil.FailErr(t, "complete", err)
	if !committed {
		t.Fatal("completion was not committed")
	}
	task, ok := q.reads.Get(id)
	if !ok || task.MergeStatus != api.WorkerMergeStatusPending || task.WorkspaceOverlayPath == "" {
		t.Fatalf("task after completion = %+v", task)
	}
	jobs, err := q.Branches.ListBranchJobs(ctx)
	testutil.FailErr(t, "list branch jobs", err)
	if len(jobs) != 1 || !jobs[0].Sealed || jobs[0].ID != id {
		t.Fatalf("branch jobs = %+v", jobs)
	}
	wantChanged, err := session.InspectOverlayChanges(ctx, task, nil, "")
	testutil.FailErr(t, "changes before eviction", err)

	if relocate {
		qServices, mgr = relocateWorkerInstallation(t, sqlDB, id)
		q = qServices.Queue
		task, ok = q.reads.Get(id)
		if !ok {
			t.Fatal("restored worker missing")
		}
		if task.WorkspaceRoot == root {
			t.Fatal("restored branch still names the original installation")
		}
		root = task.WorkspaceRoot
	} else {
		testutil.FailErr(t, "evict", workspace.EvictJobTree(ctx, root, nil))
	}
	if present, err := workspace.BranchTreePresent(root); err != nil || present {
		t.Fatal("tree should be gone")
	}
	if roots := TaskRootRefs(ctx, task, nil); len(roots) != 1 || roots[0].Path != project {
		t.Fatalf("roots after eviction = %+v", roots)
	}

	_, lease, _, err := q.Branches.EnsureWorkerBranch(ctx, id)
	testutil.FailErr(t, "ensure branch", err)
	body, err := os.ReadFile(filepath.Join(root, "main.go"))
	testutil.FailErr(t, "read rebuilt", err)
	if string(body) != "package worker\n" {
		t.Fatalf("rebuilt main.go = %q", body)
	}
	if _, err := os.Stat(filepath.Join(root, "gone.txt")); !os.IsNotExist(err) {
		t.Fatalf("deleted file came back: %v", err)
	}
	gotChanged, err := session.InspectOverlayChanges(ctx, task, nil, "")
	testutil.FailErr(t, "changes after rebuild", err)
	if len(gotChanged) != len(wantChanged) {
		t.Fatalf("changes after rebuild = %v want %v", gotChanged, wantChanged)
	}
	for i := range gotChanged {
		if gotChanged[i] != wantChanged[i] {
			t.Fatalf("changes after rebuild = %v want %v", gotChanged, wantChanged)
		}
	}
	if err := workspace.EvictJobTree(ctx, root, nil); err == nil {
		t.Fatal("eviction must wait for the lease")
	}
	lease.Release()
	testutil.FailErr(t, "evict again", workspace.EvictJobTree(ctx, root, nil))

	svc := &MergeService{Queue: q.reads, Branches: q.Branches, Store: qServices.Promotions, Workspace: mgr, DataDir: t.TempDir()}
	out, err := svc.PromoteOverlay(ctx, "", id, api.PromoteOverlayInput{})
	testutil.FailErr(t, "promote after eviction", err)
	if out.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("promote status = %q conflicts=%+v", out.Status, out.Conflicts)
	}
	merged, err := os.ReadFile(filepath.Join(project, "main.go"))
	testutil.FailErr(t, "read merged", err)
	if string(merged) != "package worker\n" {
		t.Fatalf("merged main.go = %q", merged)
	}
	if _, err := os.Stat(filepath.Join(project, "added.go")); err != nil {
		t.Fatalf("added file not promoted: %v", err)
	}
	if _, err := os.Stat(filepath.Join(project, "gone.txt")); !os.IsNotExist(err) {
		t.Fatalf("deleted file not promoted: %v", err)
	}
	if present, err := workspace.BranchTreePresent(root); err != nil || present {
		t.Fatal("merged overlay must release its tree")
	}
}

func relocateWorkerInstallation(t *testing.T, original db.Handle, jobID string) (SQLServices, *workspace.Manager) {
	t.Helper()
	ctx := t.Context()
	oldRoot := testbaseline.DataDir(t, original)
	archive := filepath.Join(t.TempDir(), "installation.zip")
	_, err := backup.Create(ctx, backup.CreateOpts{ConfigDir: oldRoot, DBPath: filepath.Join(oldRoot, "store.db"), SQLDB: original, AppVersion: "test", SchemaUserVersion: db.SchemaVersion}, archive)
	testutil.FailErr(t, "archive retained worker", err)
	testutil.FailErr(t, "close original installation", original.Close())
	testutil.FailErr(t, "remove original installation", os.RemoveAll(oldRoot))
	newRoot := t.TempDir()
	_, err = backup.Stage(ctx, backup.StageOpts{ConfigDir: newRoot, ArchivePath: archive, SchemaVersion: db.SchemaVersion})
	testutil.FailErr(t, "stage relocated worker archive", err)
	testutil.FailErr(t, "apply relocated worker archive", backup.ApplyPending(t.Context(), newRoot))
	restored := testdbfixture.OpenPath(t, filepath.Join(newRoot, "store.db"))
	// A branch backed by checkpoints has no baseline.
	var branchRel string
	var baselineID, overlayID sql.NullString
	testutil.FailErr(t, "read durable identities", restored.QueryRowContext(ctx, `SELECT workspace_baseline_id,workspace_overlay_id,workspace_relpath FROM worker_jobs WHERE id=?`, jobID).Scan(&baselineID, &overlayID, &branchRel))
	if filepath.IsAbs(baselineID.String) || filepath.IsAbs(overlayID.String) || !filepath.IsLocal(branchRel) {
		t.Fatal("worker persisted installation paths")
	}
	services := NewSQLServices(restored, 4)
	queue := services.Queue
	queue.Branches.SetBaselineStore(sourceledger.New(restored, filepath.Join(newRoot, "source-content"), sourceledger.Timing{}).Baselines)
	manager := workspace.NewManager(filepath.Join(newRoot, "worker-branches"), platform.NewSelector(platform.Config{}), workspace.Filesystem{})
	queue.Branches.SetWorkerWorkspaceManager(earlierFormatBranches{manager})
	return services, manager
}

func TestUnsealedWorkerEditsSurviveRelocatedArchive(t *testing.T) {
	ctx := t.Context()
	project := t.TempDir()
	testutil.FailErr(t, "seed source", os.WriteFile(filepath.Join(project, "main.go"), []byte("package before\n"), 0o600))
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProjectRootWithID(t, database, testdbseed.DefaultProjectID, "root-id", project)
	dataDir := testbaseline.DataDir(t, database)
	queue := NewSQLServices(database, 1).Queue
	queue.Branches.SetBaselineStore(sourceledger.New(database, filepath.Join(dataDir, "source-content"), sourceledger.Timing{}).Baselines)
	queue.Branches.SetWorkerWorkspaceManager(earlierFormatBranches{workspace.NewManager(filepath.Join(dataDir, "worker-branches"), platform.NewSelector(platform.Config{}), workspace.Filesystem{})})
	id, err := queue.Enqueue(ctx, api.WorkerTask{ProjectID: testdbseed.DefaultProjectID, WorkspacePath: project, WorkspaceRootID: "root-id", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"."}}, AgentType: "implementer", Prompt: "edit", Brief: "edit"})
	testutil.FailErr(t, "enqueue unsealed worker", err)
	_, err = queue.ClaimNext(ctx, ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim unsealed worker", err)
	task, err := queue.Branches.ClaimWorkerBranch(ctx, id)
	testutil.FailErr(t, "materialize unsealed worker", err)
	testutil.FailErr(t, "write unsettled branch edit", os.WriteFile(filepath.Join(task.WorkspaceRoot, "main.go"), []byte("package unfinished\n"), 0o600))
	restoredServices, _ := relocateWorkerInstallation(t, database, id)
	restored := restoredServices.Queue
	task, ok := restored.reads.Get(id)
	if !ok || task.WorkspaceOverlayPath != "" {
		t.Fatal("unsealed worker state changed")
	}
	body, err := os.ReadFile(filepath.Join(task.WorkspaceRoot, "main.go"))
	testutil.FailErr(t, "read restored unsealed edit", err)
	if string(body) != "package unfinished\n" {
		t.Fatalf("unsealed edit=%q", body)
	}
	reader, err := workspacebaseline.Open(ctx, task.WorkspaceBaselinePath, workspacebaseline.ContentStore(task.WorkspaceBaselinePath))
	testutil.FailErr(t, "open restored baseline", err)
	defer func() { _ = reader.Close() }()
	original, exists, err := reader.Content(ctx, "main.go")
	testutil.FailErr(t, "read original baseline", err)
	if !exists || original != "package before\n" {
		t.Fatalf("restored baseline=%q exists=%v", original, exists)
	}
	testutil.FailErr(t, "remove unsealed tree fixture", os.RemoveAll(task.WorkspaceRoot))
	restoredRoot := testbaseline.DataDir(t, restored.store.db)
	if err := backup.ValidateLiveReferences(ctx, restored.store.db, restoredRoot); err == nil {
		t.Fatal("upgrade readiness accepted missing unsealed edits")
	}
}

// earlierFormatBranches prepares the branch an earlier release left: a plain tree with metadata that
// names no selection, whose result its baseline and sealed overlay carry. Retained jobs keep that path.
type earlierFormatBranches struct{ *workspace.Manager }

func (e earlierFormatBranches) CreateWorkerBranch(ctx context.Context, roots []projectroot.RootRef, activeRootID, jobID string) (*workspace.Binding, workspace.SandboxLayout, error) {
	return e.CreateWorkerWorkspaceFromSources(ctx, roots, roots, activeRootID, jobID)
}

func (e earlierFormatBranches) CreateWorkerWorkspaceFromSources(_ context.Context, roots, sources []projectroot.RootRef, _, jobID string) (*workspace.Binding, workspace.SandboxLayout, error) {
	root := filepath.Join(e.BranchBase(), enginepaths.ProjectKey(sources[0].Path), jobID)
	if err := os.MkdirAll(root, 0o750); err != nil {
		return nil, workspace.SandboxLayout{}, err
	}
	if err := filepath.WalkDir(sources[0].Path, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return walkErr
		}
		rel, err := filepath.Rel(sources[0].Path, path)
		if err != nil {
			return err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(root, rel), raw, 0o644)
	}); err != nil {
		return nil, workspace.SandboxLayout{}, err
	}
	meta := workspace.JobMeta{SnapshotComplete: true}
	for _, r := range roots {
		meta.Roots = append(meta.Roots, workspace.JobMetaRoot{ID: r.ID, Path: r.Path, Label: r.Label, IsPrimary: r.IsPrimary})
	}
	if err := workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(root), meta); err != nil {
		return nil, workspace.SandboxLayout{}, err
	}
	return &workspace.Binding{ID: jobID, Root: root}, workspace.SandboxLayout{Roots: roots}, nil
}

func TestCompletedMaterializedWorkerSurvivesRelocatedArchive(t *testing.T) {
	for _, tc := range []struct {
		name               string
		evictBeforeBackup  bool
		repackBeforeBackup bool
	}{
		{name: "present_tree", evictBeforeBackup: false, repackBeforeBackup: false},
		{name: "evicted_tree", evictBeforeBackup: true, repackBeforeBackup: false},
		{name: "evicted_tree_packed_git", evictBeforeBackup: true, repackBeforeBackup: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testCompletedMaterializedWorkerSurvivesRelocatedArchive(t, tc.evictBeforeBackup, tc.repackBeforeBackup)
		})
	}
}

func testCompletedMaterializedWorkerSurvivesRelocatedArchive(t *testing.T, evictBeforeBackup, repackBeforeBackup bool) {
	ctx := t.Context()
	project := t.TempDir()
	testutil.FailErr(t, "seed source", os.WriteFile(filepath.Join(project, "main.go"), []byte("package before\n"), 0o644))
	testutil.FailErr(t, "seed untouched", os.WriteFile(filepath.Join(project, "keep.go"), []byte("package keep\n"), 0o644))
	gittest.InitCommit(t, project, "initial")
	initialHead := strings.TrimSpace(gittest.Run(t, project, "rev-parse", "HEAD"))

	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProjectRootWithID(t, database, testdbseed.DefaultProjectID, "root-id", project)
	dataDir := testbaseline.DataDir(t, database)
	initialBranches := filepath.Join(dataDir, "worker-branches")
	initialGit, err := workspace.OpenPrivateGit(initialBranches)
	testutil.FailErr(t, "open initial private Git", err)
	initialManager := workspace.NewManager(initialBranches, platform.NewSelector(platform.Config{}), workspace.Filesystem{}).WithPrivateGit(initialGit).
		WithRecovery(openEngineRecovery(t, dataDir, initialGit))
	queue := NewSQLServices(database, 1).Queue
	queue.Branches.SetBaselineStore(sourceledger.New(database, filepath.Join(dataDir, "source-content"), sourceledger.Timing{}).Baselines)
	queue.Branches.SetWorkerWorkspaceManager(initialManager)
	id, err := queue.Enqueue(ctx, api.WorkerTask{ProjectID: testdbseed.DefaultProjectID, WorkspacePath: project, WorkspaceRootID: "root-id", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"."}}, AgentType: "implementer", Prompt: "edit", Brief: "edit"})
	testutil.FailErr(t, "enqueue", err)
	next, err := queue.ClaimNext(ctx, ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim next", err)
	task, err := queue.Branches.ClaimWorkerBranch(ctx, id)
	testutil.FailErr(t, "claim branch", err)
	task.ClaimToken = next.ClaimToken
	gittest.Run(t, task.WorkspaceRoot, "checkout", "-b", "feature/worker-branch")
	testutil.FailErr(t, "edit", os.WriteFile(filepath.Join(task.WorkspaceRoot, "main.go"), []byte("package after\n"), 0o644))
	gittest.Run(t, task.WorkspaceRoot, "add", "main.go")
	gittest.Run(t, task.WorkspaceRoot, "commit", "-m", "worker commit")
	workerCommit := strings.TrimSpace(gittest.Run(t, task.WorkspaceRoot, "rev-parse", "HEAD"))
	if won, err := queue.Complete(ctx, task, api.WorkerResult{Status: "complete"}); err != nil || !won {
		t.Fatalf("Complete: won=%v err=%v", won, err)
	}
	jobs, err := queue.Branches.ListBranchJobs(ctx)
	testutil.FailErr(t, "list branch jobs", err)
	if len(jobs) != 1 || jobs[0].ID != id || !jobs[0].Sealed {
		t.Fatalf("completed checkpoint worker not sealed: %+v", jobs)
	}
	_, origCheckpointID, ok := workspace.BranchCheckpoint(task.WorkspaceRoot)
	if !ok || origCheckpointID == "" {
		t.Fatal("expected published checkpoint before backup")
	}
	if evictBeforeBackup {
		testutil.FailErr(t, "evict before backup", initialManager.EvictWorkerBranch(ctx, task.WorkspaceRoot))
		if present, err := workspace.BranchTreePresent(task.WorkspaceRoot); err != nil || present {
			t.Fatal("evicted branch tree still present before backup")
		}
	}
	if repackBeforeBackup {
		storeRoot := initialGit.Store().RootDir()
		gittest.Run(t, storeRoot, "update-ref", "refs/heads/repack-pin", workerCommit)
		gittest.Run(t, storeRoot, "repack", "-a", "-d")
		gittest.Run(t, storeRoot, "prune-packed")
		gittest.Run(t, storeRoot, "update-ref", "-d", "refs/heads/repack-pin")
	}

	archive := filepath.Join(t.TempDir(), "installation.zip")
	_, err = backup.Create(ctx, backup.CreateOpts{
		ConfigDir: dataDir, DBPath: filepath.Join(dataDir, "store.db"), SQLDB: database, AppVersion: "test", SchemaUserVersion: db.SchemaVersion,
	}, archive)
	testutil.FailErr(t, "archive retained worker", err)

	// Verify actual archived content: checkpoint manifest, blobs, and retained Git objects are present,
	// while the redundant branch working tree and pristine/stat-manifest are omitted.
	zr, err := zip.OpenReader(archive)
	testutil.FailErr(t, "open archive zip", err)
	hasManifest, hasRetainedGit := false, false
	for _, f := range zr.File {
		name := filepath.ToSlash(f.Name)
		if strings.HasSuffix(name, "/checkpoints/"+origCheckpointID+"/manifest.json") {
			hasManifest = true
		}
		if strings.HasPrefix(name, "worker-branches/.adapter/privategit/retained-store/objects/") {
			hasRetainedGit = true
		}
		if strings.Contains(name, ".meta/pristine/") || strings.HasSuffix(name, ".meta/stat-manifest") {
			_ = zr.Close()
			t.Fatalf("sealed checkpoint-backed worker archive retained redundant materialized base entry: %s", name)
		}
	}
	testutil.FailErr(t, "close archive zip", zr.Close())
	if !hasManifest || !hasRetainedGit {
		t.Fatalf("archive missing checkpoint manifest (%v) or retained Git objects (%v)", hasManifest, hasRetainedGit)
	}

	// Deliberately remove BOTH the original installation AND the original trunk repository before restore.
	testutil.FailErr(t, "close original installation", database.Close())
	testutil.FailErr(t, "remove original installation", os.RemoveAll(dataDir))
	testutil.FailErr(t, "remove original trunk repository", os.RemoveAll(project))

	newRoot := t.TempDir()
	_, err = backup.Stage(ctx, backup.StageOpts{ConfigDir: newRoot, ArchivePath: archive, SchemaVersion: db.SchemaVersion})
	testutil.FailErr(t, "stage relocated worker archive", err)
	testutil.FailErr(t, "apply relocated worker archive", backup.ApplyPending(ctx, newRoot))

	restoredDB := testdbfixture.OpenPath(t, filepath.Join(newRoot, "store.db"))
	restoredServices := NewSQLServices(restoredDB, 4)
	restored := restoredServices.Queue
	restored.Branches.SetBaselineStore(sourceledger.New(restoredDB, filepath.Join(newRoot, "source-content"), sourceledger.Timing{}).Baselines)
	manager := workspace.NewManager(filepath.Join(newRoot, "worker-branches"), platform.NewSelector(platform.Config{}), workspace.Filesystem{})
	restoredGit, err := workspace.OpenPrivateGit(manager.BranchBase())
	testutil.FailErr(t, "open restored private Git", err)
	restored.Branches.SetWorkerWorkspaceManager(manager.WithPrivateGit(restoredGit))
	coordinator := openEngineRecovery(t, newRoot, restoredGit)
	manager.WithRecovery(coordinator)
	_, err = manager.RecoverWorkerViews(ctx)
	testutil.FailErr(t, "startup recovery", err)

	task, ok = restored.reads.Get(id)
	if !ok {
		t.Fatal("restored worker missing")
	}
	_, restoredCheckpointID, ok := workspace.BranchCheckpoint(task.WorkspaceRoot)
	if !ok || restoredCheckpointID != origCheckpointID {
		t.Fatalf("restored checkpoint id = %q (ok=%v), want %q", restoredCheckpointID, ok, origCheckpointID)
	}
	store, manifest, published, err := session.OpenTaskCheckpointStore(task, "")
	testutil.FailErr(t, "open task checkpoint", err)
	if !published || len(manifest.Entries) != 1 || manifest.Entries[0].Path.Rel != "main.go" {
		t.Fatalf("published=%v manifest=%+v", published, manifest)
	}
	base, err := store.ReadBlob(manifest.Entries[0].Base.SHA256)
	testutil.FailErr(t, "read base", err)
	if string(base) != "package before\n" {
		t.Fatalf("restored base = %q", base)
	}
	finalBytes, err := store.ReadBlob(manifest.Entries[0].Final.SHA256)
	testutil.FailErr(t, "read final", err)
	if string(finalBytes) != "package after\n" {
		t.Fatalf("restored final = %q", finalBytes)
	}
	if manifest.PrivateGit.Refs["refs/heads/feature/worker-branch"] != workerCommit {
		t.Fatalf("restored checkpoint lost worker branch ref: refs=%v want %s", manifest.PrivateGit.Refs, workerCommit)
	}
	if !slices.Contains(manifest.PrivateGit.RetainedObjects, initialHead) || !slices.Contains(manifest.PrivateGit.RetainedObjects, workerCommit) {
		t.Fatalf("restored checkpoint missing retained commit history: %v", manifest.PrivateGit.RetainedObjects)
	}

	// Recreate the integration target at project and promote the restored checkpoint (files + Git refs/objects).
	svc := &MergeService{Queue: restored.reads, Branches: restored.Branches, Store: restoredServices.Promotions, Workspace: manager, DataDir: newRoot}
	promoteRestoredCheckpoint(t, svc, project, id, origCheckpointID, workerCommit)
	testutil.FailErr(t, "destroy", manager.DestroyWorkerWorkspace(t.Context(), &workspace.Binding{ID: id, Root: task.WorkspaceRoot}))
}

// promoteRestoredCheckpoint recreates the target repository and promotes the restored checkpoint
// into it, files, refs and objects.
func promoteRestoredCheckpoint(t *testing.T, svc *MergeService, project, id, checkpointID, workerCommit string) {
	t.Helper()
	// Promotion runs inside the coordinator's tool call.
	ctx, origCheckpointID := gitexec.AgentEntry(t.Context()), checkpointID
	testutil.FailErr(t, "mkdir target project", os.MkdirAll(project, 0o755))
	testutil.FailErr(t, "seed target main", os.WriteFile(filepath.Join(project, "main.go"), []byte("package before\n"), 0o644))
	testutil.FailErr(t, "seed target keep", os.WriteFile(filepath.Join(project, "keep.go"), []byte("package keep\n"), 0o644))
	gittest.InitCommit(t, project, "target initial")

	out, err := svc.PromoteOverlay(ctx, "", id, api.PromoteOverlayInput{})
	testutil.FailErr(t, "promote restored checkpoint", err)
	if out.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("promote status = %q conflicts=%+v", out.Status, out.Conflicts)
	}
	mergedMain, err := os.ReadFile(filepath.Join(project, "main.go"))
	testutil.FailErr(t, "read promoted main.go", err)
	if string(mergedMain) != "package after\n" {
		t.Fatalf("promoted main.go = %q", mergedMain)
	}
	for _, importedRef := range []string{
		"refs/lycaon/workers/" + id + "/heads/feature/worker-branch",
		"refs/lycaon/checkpoints/" + origCheckpointID + "/heads/feature/worker-branch",
	} {
		gotOID := strings.TrimSpace(gittest.Run(t, project, "rev-parse", importedRef))
		if gotOID != workerCommit {
			t.Fatalf("promoted git ref %s = %q, want %q", importedRef, gotOID, workerCommit)
		}
	}
	gittest.Run(t, project, "rev-list", "--objects", "-n", "1", workerCommit)
}

func TestUnfinishedMaterializedWorkerGitAndEditsSurviveRelocatedArchiveWithTrunkAbsent(t *testing.T) {
	ctx := t.Context()
	project := t.TempDir()
	testutil.FailErr(t, "seed source", os.WriteFile(filepath.Join(project, "main.go"), []byte("package before\n"), 0o644))
	testutil.FailErr(t, "seed untouched", os.WriteFile(filepath.Join(project, "keep.go"), []byte("package keep\n"), 0o644))
	gittest.InitCommit(t, project, "initial")
	initialHead := strings.TrimSpace(gittest.Run(t, project, "rev-parse", "HEAD"))

	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProjectRootWithID(t, database, testdbseed.DefaultProjectID, "root-id", project)
	dataDir := testbaseline.DataDir(t, database)
	initialBranches := filepath.Join(dataDir, "worker-branches")
	initialGit, err := workspace.OpenPrivateGit(initialBranches)
	testutil.FailErr(t, "open initial private Git", err)
	queue := NewSQLServices(database, 1).Queue
	queue.Branches.SetBaselineStore(sourceledger.New(database, filepath.Join(dataDir, "source-content"), sourceledger.Timing{}).Baselines)
	queue.Branches.SetWorkerWorkspaceManager(workspace.NewManager(initialBranches, platform.NewSelector(platform.Config{}), workspace.Filesystem{}).WithPrivateGit(initialGit))
	id, err := queue.Enqueue(ctx, api.WorkerTask{ProjectID: testdbseed.DefaultProjectID, WorkspacePath: project, WorkspaceRootID: "root-id", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"."}}, AgentType: "implementer", Prompt: "edit", Brief: "edit"})
	testutil.FailErr(t, "enqueue", err)
	_, err = queue.ClaimNext(ctx, ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim next", err)
	task, err := queue.Branches.ClaimWorkerBranch(ctx, id)
	testutil.FailErr(t, "claim branch", err)

	// Worker creates a commit on a new branch before any checkpoint is published.
	gittest.Run(t, task.WorkspaceRoot, "checkout", "-b", "feature/unsealed")
	testutil.FailErr(t, "edit main.go", os.WriteFile(filepath.Join(task.WorkspaceRoot, "main.go"), []byte("package committed\n"), 0o644))
	gittest.Run(t, task.WorkspaceRoot, "add", "main.go")
	gittest.Run(t, task.WorkspaceRoot, "commit", "-m", "worker unsealed commit")
	workerCommit := strings.TrimSpace(gittest.Run(t, task.WorkspaceRoot, "rev-parse", "HEAD"))

	// Archive while the worker is still unfinished (no published checkpoint yet), then delete both oldRoot and project!
	archive := filepath.Join(t.TempDir(), "unfinished.zip")
	_, err = backup.Create(ctx, backup.CreateOpts{
		ConfigDir: dataDir, DBPath: filepath.Join(dataDir, "store.db"), SQLDB: database, AppVersion: "test", SchemaUserVersion: db.SchemaVersion,
	}, archive)
	testutil.FailErr(t, "archive unfinished worker", err)
	testutil.FailErr(t, "close original installation", database.Close())
	testutil.FailErr(t, "remove original installation", os.RemoveAll(dataDir))
	testutil.FailErr(t, "remove original trunk repository", os.RemoveAll(project))

	newRoot := t.TempDir()
	_, err = backup.Stage(ctx, backup.StageOpts{ConfigDir: newRoot, ArchivePath: archive, SchemaVersion: db.SchemaVersion})
	testutil.FailErr(t, "stage unfinished worker archive", err)
	testutil.FailErr(t, "apply unfinished worker archive", backup.ApplyPending(ctx, newRoot))

	restoredDB := testdbfixture.OpenPath(t, filepath.Join(newRoot, "store.db"))
	restoredServices := NewSQLServices(restoredDB, 4)
	restored := restoredServices.Queue
	restored.Branches.SetBaselineStore(sourceledger.New(restoredDB, filepath.Join(newRoot, "source-content"), sourceledger.Timing{}).Baselines)
	manager := workspace.NewManager(filepath.Join(newRoot, "worker-branches"), platform.NewSelector(platform.Config{}), workspace.Filesystem{})
	restoredGit, err := workspace.OpenPrivateGit(manager.BranchBase())
	testutil.FailErr(t, "open restored private Git", err)
	restored.Branches.SetWorkerWorkspaceManager(manager.WithPrivateGit(restoredGit))
	coordinator := openFixtureRecovery(t, manager.BranchBase())
	manager.WithRecovery(coordinator)
	_, err = manager.RecoverWorkerViews(ctx)
	testutil.FailErr(t, "startup recovery with original host and trunk absent", err)

	task, ok := restored.reads.Get(id)
	if !ok {
		t.Fatal("restored unfinished worker missing")
	}
	publishedID, err := workspace.PublishBranchCheckpoint(ctx, task.WorkspaceRoot)
	testutil.FailErr(t, "publish checkpoint after relocated restore", err)
	if publishedID == "" {
		t.Fatal("expected materialized branch to publish checkpoint")
	}
	store, manifest, published, err := session.OpenTaskCheckpointStore(task, "")
	testutil.FailErr(t, "open published checkpoint", err)
	if !published || len(manifest.Entries) != 1 || manifest.Entries[0].Path.Rel != "main.go" {
		t.Fatalf("published=%v manifest=%+v", published, manifest)
	}
	base, err := store.ReadBlob(manifest.Entries[0].Base.SHA256)
	testutil.FailErr(t, "read base", err)
	if string(base) != "package before\n" {
		t.Fatalf("base = %q", base)
	}
	if manifest.PrivateGit.Refs["refs/heads/feature/unsealed"] != workerCommit {
		t.Fatalf("checkpoint lost worker branch ref: refs=%v want %s", manifest.PrivateGit.Refs, workerCommit)
	}
	if !slices.Contains(manifest.PrivateGit.RetainedObjects, initialHead) || !slices.Contains(manifest.PrivateGit.RetainedObjects, workerCommit) {
		t.Fatalf("checkpoint lost commit history: %v", manifest.PrivateGit.RetainedObjects)
	}
	testutil.FailErr(t, "destroy", manager.DestroyWorkerWorkspace(t.Context(), &workspace.Binding{ID: id, Root: task.WorkspaceRoot}))
}

// D58: a round that only commits in private Git without modifying working-tree
// files still counts as changed and seals its checkpoint for the sealed-result rule.
func TestCommitOnlyRoundCountsAsChangedForSealedResult(t *testing.T) {
	ctx := t.Context()
	project := t.TempDir()
	testutil.FailErr(t, "seed source", os.WriteFile(filepath.Join(project, "main.go"), []byte("package before\n"), 0o644))
	gittest.InitCommit(t, project, "initial")

	database := testdbfixture.Open(t, "commit-only.db")
	testdbseed.InsertProjectRootWithID(t, database, testdbseed.DefaultProjectID, "root-id", project)
	dataDir := testbaseline.DataDir(t, database)
	branches := filepath.Join(dataDir, "worker-branches")
	privGit, err := workspace.OpenPrivateGit(branches)
	testutil.FailErr(t, "open private Git", err)
	manager := workspace.NewManager(branches, platform.NewSelector(platform.Config{}), workspace.Filesystem{}).WithPrivateGit(privGit)
	manager.WithRecovery(openFixtureRecovery(t, branches))

	queue := NewSQLServices(database, 1).Queue
	queue.Branches.SetBaselineStore(sourceledger.New(database, filepath.Join(dataDir, "source-content"), sourceledger.Timing{}).Baselines)
	queue.Branches.SetWorkerWorkspaceManager(manager)

	id, err := queue.Enqueue(ctx, api.WorkerTask{
		ProjectID: testdbseed.DefaultProjectID, WorkspacePath: project, WorkspaceRootID: "root-id",
		Scope:     &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"."}},
		AgentType: "implementer", Prompt: "commit only", Brief: "commit only",
	})
	testutil.FailErr(t, "enqueue", err)
	claimed, err := queue.ClaimNext(ctx, ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim next", err)
	task, err := queue.Branches.ClaimWorkerBranch(ctx, id)
	testutil.FailErr(t, "claim branch", err)
	claimed.WorkspaceRoot = task.WorkspaceRoot

	// Worker makes an empty commit without editing any file.
	gittest.Run(t, task.WorkspaceRoot, "commit", "--allow-empty", "-m", "commit only round")

	prepared, err := queue.Branches.prepareCompletion(ctx, claimed, api.WorkerResult{
		Status:           string(api.WorkerSummaryStatusPartial),
		Provenance:       api.WorkerResultProvenanceCompleteLeg,
		CompletionReport: &api.WorkerCompletionReport{LegStatus: "partial"},
	})
	testutil.FailErr(t, "prepareCompletion", err)
	if prepared.mergeStatus != api.WorkerMergeStatusPending {
		t.Fatalf("commit-only round mergeStatus = %q, want %q", prepared.mergeStatus, api.WorkerMergeStatusPending)
	}
	if prepared.teardown {
		t.Fatal("commit-only round requested workspace teardown")
	}
	if prepared.checkpointID == "" {
		t.Fatal("commit-only round was not sealed with a checkpoint")
	}
	testutil.FailErr(t, "destroy", manager.DestroyWorkerWorkspace(ctx, &workspace.Binding{ID: id, Root: task.WorkspaceRoot}))
}

// openEngineRecovery opens the recovery coordinator where the engine keeps it under stateRoot.
func openEngineRecovery(t *testing.T, stateRoot string, privateGit *privategit.Manager) *recovery.Coordinator {
	t.Helper()
	root := enginepaths.WorkerRecoveryRootUnder(stateRoot)
	store, err := checkpoint.NewStore(filepath.Join(root, "checkpoints"))
	testutil.FailErr(t, "open checkpoint store", err)
	coordinator, err := recovery.NewCoordinator(recovery.CoordinatorConfig{
		RootDir: filepath.Join(root, "state"), CheckpointStore: store, GitStore: privateGit.Store(), GitManager: privateGit,
	})
	testutil.FailErr(t, "open coordinator", err)
	return coordinator
}

func TestPromotionRequiresBranchProviderBeforeRecovery(t *testing.T) {
	service := &MergeService{}
	lease, err := service.holdBranch(t.Context(), "job")
	if err == nil || lease != nil {
		t.Fatalf("branch provider absence: lease=%v error=%v", lease, err)
	}
}

func TestBranchEvictionRequiresRecoveryCapability(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "retained.txt")
	testutil.FailErr(t, "seed retained branch", os.WriteFile(path, []byte("retain"), 0o600))
	branches := &BranchService{}
	if err := branches.EvictBranch(t.Context(), root); err == nil {
		t.Fatal("eviction accepted an unconfigured workspace")
	}
	contents, err := os.ReadFile(path)
	testutil.FailErr(t, "read retained branch", err)
	if string(contents) != "retain" {
		t.Fatalf("branch contents = %q", contents)
	}
}

func TestMergePlanPreservesSharedFileAcrossClearAndRebuild(t *testing.T) {
	ctx := t.Context()
	project := t.TempDir()
	testutil.FailErr(t, "seed shared.go", os.WriteFile(filepath.Join(project, "shared.go"), []byte("package p\nconst S = 0\n"), 0o600))
	testutil.FailErr(t, "seed a.go", os.WriteFile(filepath.Join(project, "a.go"), []byte("package p\nconst A = 0\n"), 0o600))
	testutil.FailErr(t, "seed b.go", os.WriteFile(filepath.Join(project, "b.go"), []byte("package p\nconst B = 0\n"), 0o600))

	sqlDB := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, sqlDB, "parent-clear", testdbseed.DefaultProjectID)
	testdbseed.InsertProjectRootWithID(t, sqlDB, testdbseed.DefaultProjectID, "root-id", project)
	dataDir := testbaseline.DataDir(t, sqlDB)
	qServices := NewSQLServices(sqlDB, 8)
	q := qServices.Queue
	mgr := workspace.NewManager(filepath.Join(dataDir, "worker-branches"), platform.NewSelector(platform.Config{}), workspace.Filesystem{})
	q.Branches.SetBaselineStore(sourceledger.New(sqlDB, filepath.Join(dataDir, "source-content"), sourceledger.Timing{}).Baselines)
	q.Branches.SetWorkerWorkspaceManager(earlierFormatBranches{mgr})
	merge := &MergeService{Queue: q.reads, Branches: q.Branches, Store: qServices.Promotions, DataDir: dataDir, Workspace: earlierFormatBranches{mgr}}

	runWorker := func(file, content, shared string) (*api.WorkerTask, string) {
		t.Helper()
		id, err := q.Enqueue(ctx, api.WorkerTask{
			ParentSessionID: "parent-clear", ProjectID: testdbseed.DefaultProjectID, WorkspacePath: project, WorkspaceRootID: "root-id",
			Scope:     &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"."}},
			AgentType: "implementer", Prompt: "edit", Brief: "edit",
		})
		testutil.FailErr(t, "enqueue", err)
		claimed, err := q.ClaimNext(ctx, ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
		testutil.FailErr(t, "claim", err)
		claimed, err = q.Branches.ClaimWorkerBranch(ctx, claimed.ID)
		testutil.FailErr(t, "claim branch", err)
		testutil.FailErr(t, "write "+file, os.WriteFile(filepath.Join(claimed.WorkspaceRoot, file), []byte(content), 0o600))
		testutil.FailErr(t, "write shared.go", os.WriteFile(filepath.Join(claimed.WorkspaceRoot, "shared.go"), []byte(shared), 0o600))
		won, err := q.Complete(ctx, claimed, api.WorkerResult{Status: "complete", Summary: "done"})
		if err != nil || !won {
			t.Fatalf("complete %s: won=%v err=%v", id, won, err)
		}
		task, ok := q.reads.Get(id)
		if !ok || task.WorkspaceOverlayPath == "" {
			t.Fatalf("completed task %s = %+v, want sealed WorkspaceOverlayPath", id, task)
		}
		return task, claimed.WorkspaceRoot
	}

	taskA, rootA := runWorker("a.go", "package p\nconst A = 1\n", "package p\nconst S = 1\n")
	taskB, _ := runWorker("b.go", "package p\nconst B = 2\n", "package p\nconst S = 2\n")

	buildPlan := func(stage string) api.OverlayMergePlan {
		t.Helper()
		plan, err := overlayplan.Build("parent-clear", []api.WorkerTask{*taskA, *taskB}, overlayplan.Inputs{
			Latest: map[string]overlayplan.LatestResult{
				taskA.ID: {WorkerID: "w-a", Worker: "worker-a", Handle: taskA.ID, Ordinal: 1, CanPromote: true},
				taskB.ID: {WorkerID: "w-b", Worker: "worker-b", Handle: taskB.ID, Ordinal: 1, CanPromote: true},
			},
			ResultFiles: func(task api.WorkerTask) (overlayplan.ResultFiles, error) {
				return merge.ResultFiles(ctx, &task)
			},
		})
		testutil.FailErr(t, "build plan "+stage, err)
		return plan
	}
	assertPlan := func(stage string, plan api.OverlayMergePlan) {
		t.Helper()
		pathsByID := map[string][]string{}
		for _, e := range plan.Entries {
			pathsByID[e.OverlayID] = e.ChangedPaths
		}
		if !slices.Equal(pathsByID[taskA.ID], []string{"a.go", "shared.go"}) {
			t.Fatalf("%s: taskA paths = %v, want [a.go shared.go]", stage, pathsByID[taskA.ID])
		}
		if !slices.Equal(pathsByID[taskB.ID], []string{"b.go", "shared.go"}) {
			t.Fatalf("%s: taskB paths = %v, want [b.go shared.go]", stage, pathsByID[taskB.ID])
		}
		if len(plan.SharedPaths) != 1 || plan.SharedPaths[0].Path != "shared.go" || len(plan.SharedPaths[0].OverlayIDs) != 2 {
			t.Fatalf("%s: shared_paths = %+v, want shared.go across both overlays", stage, plan.SharedPaths)
		}
	}

	assertPlan("before_clear", buildPlan("before_clear"))
	previewBefore, err := merge.PreviewForSession(ctx, "parent-clear", taskB.ID, "summary", nil)
	testutil.FailErr(t, "preview taskB before clear", err)
	entriesBefore, err := session.InspectOverlayChangedEntries(ctx, taskA, nil, "")
	testutil.FailErr(t, "entries taskA before clear", err)

	testutil.FailErr(t, "evict taskA", workspace.EvictJobTree(ctx, rootA, nil))
	if present, err := workspace.BranchTreePresent(rootA); err != nil || present {
		t.Fatalf("after eviction: present=%v err=%v", present, err)
	}
	if exists, err := session.OverlayFolderExists(taskA); err != nil || exists {
		t.Fatalf("OverlayFolderExists(cleared) = %v, %v; want false, nil", exists, err)
	}
	if readable, err := session.OverlayChangesReadable(taskA); err != nil || !readable {
		t.Fatalf("OverlayChangesReadable(cleared) = %v, %v; want true, nil", readable, err)
	}
	assertPlan("after_clear", buildPlan("after_clear"))
	previewAfter, err := merge.PreviewForSession(ctx, "parent-clear", taskB.ID, "summary", nil)
	testutil.FailErr(t, "preview taskB after clear", err)
	if !reflect.DeepEqual(previewAfter.CleanPaths, previewBefore.CleanPaths) ||
		!reflect.DeepEqual(previewAfter.Conflicts, previewBefore.Conflicts) ||
		previewAfter.Status != previewBefore.Status {
		t.Fatalf("taskB preview changed after sibling clear:\nbefore=%+v\nafter =%+v", previewBefore, previewAfter)
	}
	entriesAfter, err := session.InspectOverlayChangedEntries(ctx, taskA, nil, "")
	testutil.FailErr(t, "entries taskA after clear", err)
	if !reflect.DeepEqual(entriesAfter, entriesBefore) {
		t.Fatalf("taskA entries changed after clear: got=%+v want=%+v", entriesAfter, entriesBefore)
	}
	if present, err := workspace.BranchTreePresent(rootA); err != nil || present {
		t.Fatalf("planning/entries must not rebuild cleared folder: present=%v err=%v", present, err)
	}

	_, lease, _, err := q.Branches.EnsureWorkerBranch(ctx, taskA.ID)
	testutil.FailErr(t, "rebuild taskA", err)
	defer lease.Release()
	if present, err := workspace.BranchTreePresent(rootA); err != nil || !present {
		t.Fatalf("after rebuild: present=%v err=%v", present, err)
	}
	assertPlan("after_rebuild", buildPlan("after_rebuild"))

	// Missing folder with no sealed overlay and no checkpoint returns ErrOverlayWorkspaceUnavailable,
	// distinct from an empty change list.
	missingTask := &api.WorkerTask{
		ID: "missing-job", ProjectID: testdbseed.DefaultProjectID, WorkspacePath: project,
		WorkspaceRoot: filepath.Join(dataDir, "worker-branches", "missing-job"),
		Scope:         &api.TaskScope{Mode: api.TaskScopeModeWrite},
	}
	if _, err := session.InspectOverlayChanges(ctx, missingTask, nil, ""); !errors.Is(err, session.ErrOverlayWorkspaceUnavailable) {
		t.Fatalf("InspectOverlayChanges(missing) err = %v, want ErrOverlayWorkspaceUnavailable", err)
	}

	// Shelving a dependency makes an earlier preview stale; previewing again omits the
	// shelved sibling and makes the remaining entry recommended again.
	records := workerrecords.New(database)
	actor := workerrecords.Actor{SessionID: "parent-clear", Role: workerrecords.RoleCoordinator, PrincipalID: "parent-clear"}
	seedWorkerResult := func(name, jobID, resID string) {
		t.Helper()
		w, err := records.CreateWorker(ctx, actor, workerrecords.Op{ID: "w-" + name}, workerrecords.WorkerSpec{Name: name, AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite})
		testutil.FailErr(t, "CreateWorker "+name, err)
		_, err = database.ExecContext(ctx, `UPDATE worker_jobs SET status = 'running' WHERE id = ?`, jobID)
		testutil.FailErr(t, "running "+jobID, err)
		_, err = records.AdmitRound(ctx, actor, workerrecords.Op{ID: "r-" + name}, w.WorkerID, workerrecords.RoundSpec{JobID: jobID, ExecutionTarget: "local"})
		testutil.FailErr(t, "AdmitRound "+name, err)
		_, err = database.ExecContext(ctx, `UPDATE worker_jobs SET status = 'complete' WHERE id = ?`, jobID)
		testutil.FailErr(t, "complete "+jobID, err)
		_, err = database.ExecContext(ctx, `INSERT OR IGNORE INTO worker_results (id, worker_job_id, status, created_at) VALUES (?, ?, 'complete', '2026-01-01T00:00:00Z')`, resID, jobID)
		testutil.FailErr(t, "insert result "+resID, err)
		_, err = database.ExecContext(ctx, `UPDATE worker_rounds SET settled_at = '2026-01-01T00:00:00Z', checkpoint_id = ? WHERE job_id = ?`, "cp-"+name, jobID)
		testutil.FailErr(t, "settle round "+name, err)
	}
	seedWorkerResult("worker-a", taskA.ID, "res-a")
	seedWorkerResult("worker-b", taskB.ID, "res-b")

	// Preview B while A is open -> B references A in its preview snapshot.
	prevB1, err := merge.PreviewForSession(ctx, "parent-clear", taskB.ID, "summary", nil)
	testutil.FailErr(t, "preview B before shelve", err)
	snapB := overlayplan.PreviewSnapshot{PromoteOrder: prevB1.PromoteOrder, PromoteAfter: prevB1.PromoteAfter, BlockedBy: prevB1.BlockedBy}
	if len(snapB.PromoteAfter) == 0 && len(snapB.BlockedBy) == 0 {
		// Force a recorded dependency on A when both edit shared.go identically in fixture.
		snapB = overlayplan.PreviewSnapshot{PromoteOrder: api.WorkerPromoteOrderCleanAfter, PromoteAfter: []string{taskA.ID}}
	}

	// Shelve A -> remaining undecided list has only B, and B's old preview is stale.
	_, err = records.SetChange(ctx, actor, workerrecords.Op{ID: "shelve-a"}, "res-a", workerrecords.Change{State: workerrecords.ChangeShelved, ShelveReason: "later"})
	testutil.FailErr(t, "shelve A", err)
	pendingAfterShelve, err := svcs.Tasks.ListPendingOverlayPromote(ctx, "parent-clear")
	testutil.FailErr(t, "ListPendingOverlayPromote after shelve A", err)
	if len(pendingAfterShelve) != 1 || pendingAfterShelve[0].ID != taskB.ID {
		t.Fatalf("pending after shelve A = %+v, want only [%s]", pendingAfterShelve, taskB.ID)
	}
	planStale, err := overlayplan.Build("parent-clear", pendingAfterShelve, overlayplan.Inputs{
		Preview: func(_, id string) (overlayplan.PreviewSnapshot, bool) {
			return snapB, id == taskB.ID
		},
		Latest: map[string]overlayplan.LatestResult{
			taskA.ID: {Worker: "worker-a", Handle: "res-a", Ordinal: 1, CanPromote: false, Dispo: "shelved"},
			taskB.ID: {Worker: "worker-b", Handle: "res-b", Ordinal: 1, CanPromote: true},
		},
		ResultFiles: func(task api.WorkerTask) (overlayplan.ResultFiles, error) {
			paths, err := session.InspectOverlayChanges(ctx, &task, nil, "")
			return overlayplan.ResultFiles{Paths: paths}, err
		},
	})
	testutil.FailErr(t, "Build stale plan after shelve A", err)
	if !planStale.Entries[0].PreviewStale {
		t.Fatalf("expected stale preview after dependency A shelved, got %+v", planStale.Entries[0])
	}

	// Preview B again -> shelved A is omitted, so B is independent and recommended again.
	prevB2, err := merge.PreviewForSession(ctx, "parent-clear", taskB.ID, "summary", nil)
	testutil.FailErr(t, "preview B after shelve A", err)
	if len(prevB2.PromoteAfter) != 0 || len(prevB2.BlockedBy) != 0 {
		t.Fatalf("re-preview B after shelve A still referenced A: order=%s after=%v blocked=%v", prevB2.PromoteOrder, prevB2.PromoteAfter, prevB2.BlockedBy)
	}
	planFresh, err := overlayplan.Build("parent-clear", pendingAfterShelve, overlayplan.Inputs{
		Preview: func(_, id string) (overlayplan.PreviewSnapshot, bool) {
			return overlayplan.PreviewSnapshot{PromoteOrder: prevB2.PromoteOrder, PromoteAfter: prevB2.PromoteAfter, BlockedBy: prevB2.BlockedBy}, id == taskB.ID
		},
		Latest: map[string]overlayplan.LatestResult{
			taskA.ID: {Worker: "worker-a", Handle: "res-a", Ordinal: 1, CanPromote: false, Dispo: "shelved"},
			taskB.ID: {Worker: "worker-b", Handle: "res-b", Ordinal: 1, CanPromote: true},
		},
		ResultFiles: func(task api.WorkerTask) (overlayplan.ResultFiles, error) {
			paths, err := session.InspectOverlayChanges(ctx, &task, nil, "")
			return overlayplan.ResultFiles{Paths: paths}, err
		},
	})
	testutil.FailErr(t, "Build fresh plan after re-preview B", err)
	if planFresh.Entries[0].PreviewStale || !slices.Equal(planFresh.PromoteSequence, []string{"res-b"}) {
		t.Fatalf("fresh plan after re-preview B = %+v, want PreviewStale=false PromoteSequence=[res-b]", planFresh)
	}
}
