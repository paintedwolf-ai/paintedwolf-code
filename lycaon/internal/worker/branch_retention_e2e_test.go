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
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/backup"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

func promotionWorkspace(t *testing.T, branches string) *workspace.Manager {
	t.Helper()
	git, err := workspace.OpenPrivateGit(branches)
	testutil.FailErr(t, "open worker Git store", err)
	return workspace.NewManager(branches, platform.NewSelector(platform.Config{}), workspace.Filesystem{}).
		WithPrivateGit(git).WithRecovery(openEngineRecovery(t, filepath.Dir(branches), git))
}

// TestCompletedOverlaySurvivesTreeEviction runs the whole cycle: a write
// worker completes, its overlay is sealed, retention reclaims the tree, and
// the merge still lands from the same capture without rebuilding the tree.
func TestCompletedOverlaySurvivesTreeEviction(t *testing.T) {
	for _, relocate := range []bool{false, true} {
		name := "eviction"
		if relocate {
			name = "relocated archive"
		}
		t.Run(name, func(t *testing.T) { testCompletedOverlaySurvivesTreeEviction(t, relocate, false) })
	}
	t.Run("new executable", func(t *testing.T) { testCompletedOverlaySurvivesTreeEviction(t, false, true) })
}

func testCompletedOverlaySurvivesTreeEviction(t *testing.T, relocate, executable bool) {
	ctx := context.Background()
	project := t.TempDir()
	testutil.FailErr(t, "seed main", os.WriteFile(filepath.Join(project, "main.go"), []byte("package main\n"), 0o644))
	testutil.FailErr(t, "seed keep", os.WriteFile(filepath.Join(project, "keep.txt"), []byte("keep\n"), 0o644))
	testutil.FailErr(t, "seed gone", os.WriteFile(filepath.Join(project, "gone.txt"), []byte("gone\n"), 0o644))
	sqlDB := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProjectRootWithID(t, sqlDB, testdbseed.DefaultProjectID, "root-id", project)

	branches := filepath.Join(testbaseline.DataDir(t, sqlDB), "worker-branches")
	mgr := promotionWorkspace(t, branches)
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
	if len(provisioning) != 0 {
		t.Fatalf("pending branch ownership = %+v", provisioning)
	}
	claimed, err := q.ClaimNext(ctx, ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim next", err)
	claimed, err = q.Branches.ClaimWorkerBranch(ctx, claimed.ID)
	testutil.FailErr(t, "claim branch", err)
	root := claimed.WorkspaceRoot
	testutil.FailErr(t, "edit", os.WriteFile(filepath.Join(root, "main.go"), []byte("package worker\n"), 0o644))
	mode := os.FileMode(0o644)
	if executable {
		mode = 0o755
	}
	testutil.FailErr(t, "add", os.WriteFile(filepath.Join(root, "added.go"), []byte("package added\n"), mode))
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
		testutil.FailErr(t, "evict", q.Branches.EvictBranch(ctx, root))
	}
	if present, readErr := workspace.BranchTreePresent(root); readErr != nil || present {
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
	if err := q.Branches.EvictBranch(ctx, root); err == nil {
		t.Fatal("eviction must wait for the lease")
	}
	lease.Release()
	testutil.FailErr(t, "evict again", q.Branches.EvictBranch(ctx, root))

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
	if _, err := os.Stat(filepath.Join(project, "gone.txt")); !os.IsNotExist(err) {
		t.Fatalf("deleted file not promoted: %v", err)
	}
	landed, err := os.Stat(filepath.Join(project, "added.go"))
	testutil.FailErr(t, "landed file", err)
	if executable && landed.Mode()&0o111 == 0 {
		retained, err := os.Stat(filepath.Join(root, "added.go"))
		testutil.FailErr(t, "unlanded execute mode must stay available", err)
		if retained.Mode()&0o111 == 0 {
			t.Fatalf("worker executable lost its mode: %v", retained.Mode())
		}
	} else if present, readErr := workspace.BranchTreePresent(root); readErr != nil || present {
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
	manager := promotionWorkspace(t, filepath.Join(newRoot, "worker-branches"))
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

func (e earlierFormatBranches) CreateWorkerBranch(_ context.Context, roots []projectroot.RootRef, _, jobID string) (*workspace.Binding, workspace.SandboxLayout, error) {
	root := filepath.Join(e.BranchBase(), enginepaths.ProjectKey(roots[0].Path), jobID)
	if err := os.MkdirAll(root, 0o750); err != nil {
		return nil, workspace.SandboxLayout{}, err
	}
	if err := filepath.WalkDir(roots[0].Path, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(roots[0].Path, path)
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.MkdirAll(filepath.Join(root, rel), 0o750)
		}
		if d.Type()&os.ModeSymlink != 0 {
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			return os.Symlink(target, filepath.Join(root, rel))
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		dst := filepath.Join(root, rel)
		if err := os.WriteFile(dst, raw, info.Mode().Perm()); err != nil {
			return err
		}
		return os.Chmod(dst, info.Mode().Perm())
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
	_, origCheckpointID, err := workspace.ReadBranchCheckpoint(task.WorkspaceRoot)
	if err != nil || origCheckpointID == "" {
		t.Fatalf("expected published checkpoint before backup: %v", err)
	}
	if evictBeforeBackup {
		testbaseline.StageCopyEviction(t, initialManager, task.WorkspaceRoot)
		testutil.FailErr(t, "evict before backup", initialManager.EvictWorkerBranch(ctx, task.WorkspaceRoot, nil))
		if present, readErr := workspace.BranchTreePresent(task.WorkspaceRoot); readErr != nil || present {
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

	task, ok := restored.reads.Get(id)
	if !ok {
		t.Fatal("restored worker missing")
	}
	_, restoredCheckpointID, err := workspace.ReadBranchCheckpoint(task.WorkspaceRoot)
	if err != nil || restoredCheckpointID != origCheckpointID {
		t.Fatalf("restored checkpoint id = %q (err=%v), want %q", restoredCheckpointID, err, origCheckpointID)
	}
	store, manifest, published, err := session.OpenTaskCheckpointStore(t.Context(), task, "")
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
	_, err = manager.RecoverWorkerViews(ctx)
	testutil.FailErr(t, "startup recovery with original host and trunk absent", err)

	task, ok := restored.reads.Get(id)
	if !ok {
		t.Fatal("restored unfinished worker missing")
	}
	publishedID, err := workspace.PublishBranchCheckpoint(ctx, task.WorkspaceStateRoot, task.WorkspaceRoot)
	testutil.FailErr(t, "publish checkpoint after relocated restore", err)
	if publishedID == "" {
		t.Fatal("expected materialized branch to publish checkpoint")
	}
	store, manifest, published, err := session.OpenTaskCheckpointStore(t.Context(), task, "")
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
	err = manager.DestroyWorkerWorkspace(t.Context(), &workspace.Binding{ID: id, Root: task.WorkspaceRoot})
	if !errors.Is(err, workspace.ErrBranchRetained) {
		t.Fatalf("destroy without project copy: %v", err)
	}
	kept, err := os.ReadFile(filepath.Join(task.WorkspaceRoot, "keep.go"))
	testutil.FailErr(t, "read retained project file", err)
	if string(kept) != "package keep\n" {
		t.Fatalf("restored file changed: %q", kept)
	}
}

// openEngineRecovery opens the recovery coordinator where the engine keeps it under stateRoot.
func openEngineRecovery(t *testing.T, stateRoot string, privateGit *privategit.Manager) *recovery.Coordinator {
	t.Helper()
	root := enginepaths.WorkerRecoveryRootUnder(stateRoot)
	store, err := checkpoint.NewStore(filepath.Join(root, "checkpoints"))
	testutil.FailErr(t, "open checkpoint store", err)
	coordinator, err := recovery.NewCoordinator(recovery.CoordinatorConfig{
		RootDir: filepath.Join(root, "state"), CheckpointStore: store, GitStore: privateGit.Store(), GitManager: privateGit,
		ProcessCtrl: recovery.RecordedProcessController{}, MountReconciler: recovery.ConnectionReconciler{},
	})
	testutil.FailErr(t, "open coordinator", err)
	return coordinator
}

func TestPromotionRequiresBranchProviderBeforeRecovery(t *testing.T) {
	service := &MergeService{}
	lease, err := service.holdBranch(t.Context(), ChatResults{}, &api.WorkerTask{ID: "job"})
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

func TestOnlyRecoverableRepositoryStateAllowsRemoval(t *testing.T) {
	for _, change := range []string{"status", "commit", "another branch", "detached", "tag", "stash", "index", "new repo", "hook", "info", "private file", "unknown object", "symbolic ref", "missing project object"} {
		t.Run(change, func(t *testing.T) {
			selector := platform.NewSelector(platform.Config{})
			selector.Confinement = nil
			f := newLayeredWorkerFixture(t, selector)
			job := f.claim(t)
			root := job.WorkspaceRoot
			git := func(args ...string) string { return gittest.Run(t, root, args...) }
			git("status", "--porcelain")
			before := strings.TrimSpace(git("rev-parse", "HEAD"))
			main := filepath.Join(root, "main.go")
			write := func(path string) {
				testutil.FailErr(t, "parent", os.MkdirAll(filepath.Dir(path), 0o700))
				testutil.FailErr(t, "write unique bytes", os.WriteFile(path, []byte(job.ID), 0o600))
			}
			var read func() string
			switch change {
			case "commit", "another branch", "detached":
				if change == "another branch" {
					git("branch", "other")
				}
				if change == "detached" {
					git("checkout", "--detach")
				}
				write(main)
				gittest.CommitAll(t, root, "preserve work")
				ref := "HEAD"
				if change == "another branch" {
					ref = "saved"
					git("branch", ref)
					git("checkout", "other")
				} else {
					git("restore", "--source="+before, "--worktree", "main.go")
				}
				read = func() string { return git("show", ref+":main.go") }
			case "tag":
				git("tag", "saved")
				read = func() string { return git("rev-parse", "refs/tags/saved") }
			case "stash":
				write(main)
				git("stash", "push")
				read = func() string { return git("show", "stash:main.go") }
			case "index":
				write(main)
				git("add", "main.go")
				git("restore", "--source=HEAD", "--worktree", "main.go")
				read = func() string { return git("show", ":main.go") }
			case "new repo":
				dir := filepath.Join(root, "second")
				write(filepath.Join(dir, "file"))
				gittest.InitCommit(t, dir, "independent")
				testutil.FailErr(t, "keep only repository", os.Remove(filepath.Join(dir, "file")))
				read = func() string { return gittest.Run(t, dir, "show", "HEAD:file") }
			case "missing project object":
				path := filepath.Join(f.source, ".git", "objects", before[:2], before[2:])
				testutil.FailErr(t, "remove source commit", os.Rename(path, filepath.Join(t.TempDir(), "removed")))
				read = func() string { return git("show", "HEAD:main.go") }
			case "symbolic ref":
				git("symbolic-ref", "refs/heads/alias", "refs/heads/target")
				read = func() string { return git("symbolic-ref", "refs/heads/alias") }
			case "hook", "info", "private file", "unknown object":
				path := filepath.Join(root, ".git", map[string]string{"hook": "hooks/post-commit", "info": "info/only", "private file": "notes.txt", "unknown object": "objects/notes"}[change])
				write(path)
				read = func() string {
					b, err := os.ReadFile(path)
					testutil.FailErr(t, "read unique bytes", err)
					return string(b)
				}
			}
			var want string
			if read != nil {
				want = read()
			}
			err := f.manager.DestroyWorkerWorkspace(t.Context(), &workspace.Binding{ID: job.ID, Root: root})
			if read == nil {
				testutil.FailErr(t, "release after status", err)
				if _, err := os.Lstat(root); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("working tree remains after status: %v", err)
				}
			} else if err == nil || want == "" || read() != want {
				t.Fatalf("unpublished %s was not kept intact: %v", change, err)
			}
		})
	}
}

// The repository of a linked worktree lies outside the project folder.
func TestAWorkerOfALinkedWorktreeIsRemovedLikeAnyOther(t *testing.T) {
	for _, change := range []string{"none", "tag", "foreign repository"} {
		t.Run(change, func(t *testing.T) {
			parent, err := filepath.EvalSymlinks(t.TempDir())
			testutil.FailErr(t, "resolve", err)
			repository, linked := filepath.Join(parent, "repository"), filepath.Join(parent, "linked")
			testutil.FailErr(t, "make repository", os.Mkdir(repository, 0o755))
			testutil.FailErr(t, "write readme", os.WriteFile(filepath.Join(repository, "README"), []byte("shared\n"), 0o644))
			gittest.InitCommit(t, repository, "initial")
			gittest.Run(t, repository, "worktree", "add", "-q", "-b", "topic", linked)
			selector := platform.NewSelector(platform.Config{})
			selector.Confinement = nil
			f := layeredWorkerAt(t, selector, linked, workspace.Filesystem{})
			gittest.CommitAll(t, linked, "project files")
			head := gittest.Run(t, linked, "rev-parse", "HEAD")
			job := f.claim(t)
			root := job.WorkspaceRoot
			switch change {
			case "tag":
				gittest.Run(t, root, "tag", "saved")
			case "foreign repository":
				testutil.FailErr(t, "point the project elsewhere", os.WriteFile(filepath.Join(linked, ".git"),
					[]byte("gitdir: "+filepath.Join(repository, ".git")+"\n"), 0o644))
			}
			err = f.manager.DestroyWorkerWorkspace(t.Context(), &workspace.Binding{ID: job.ID, Root: root})
			_, statErr := os.Lstat(root)
			switch change {
			case "none":
				testutil.FailErr(t, "release an unchanged worker", err)
				if !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("worker folder remains: %v", statErr)
				}
				if got := gittest.Run(t, linked, "rev-parse", "HEAD"); got != head || gittest.Run(t, linked, "status", "--porcelain") != "" {
					t.Fatalf("cleanup changed the project's worktree: HEAD %q, want %q", got, head)
				}
			case "tag":
				if !errors.Is(err, workspace.ErrBranchRetained) || gittest.Run(t, root, "rev-parse", "refs/tags/saved") != head {
					t.Fatalf("a tag only the worker has was not kept: %v", err)
				}
			case "foreign repository":
				if !errors.Is(err, checkpoint.ErrUnauthorizedGitDir) || statErr != nil {
					t.Fatalf("an unproven link released the worker: %v, folder %v", err, statErr)
				}
			}
		})
	}
}

func TestReleaseNeedsEverySavedGitBranch(t *testing.T) {
	for _, object := range []string{"topic", "topic:main.go"} {
		t.Run(object, func(t *testing.T) {
			ctx := t.Context()
			selector := platform.NewSelector(platform.Config{})
			selector.Confinement = nil
			f := newLayeredWorkerFixture(t, selector)
			job := f.claim(t)
			root := job.WorkspaceRoot
			git := func(args ...string) string { return strings.TrimSpace(gittest.Run(t, root, args...)) }
			branch := git("branch", "--show-current")
			git("checkout", "-b", "topic")
			file := filepath.Join(root, "main.go")
			testutil.FailErr(t, "write topic", os.WriteFile(file, []byte(job.ID), 0o644))
			gittest.CommitAll(t, root, "save on topic")
			git("checkout", branch)
			job = f.completeWithChange(t, job, func() {
				testutil.FailErr(t, "edit main", os.WriteFile(file, []byte("package saved\n"), 0o644))
			})
			oid := git("rev-parse", object)
			var moved []string
			for _, store := range workspace.BranchGitObjectStores(job.WorkspaceStateRoot, root) {
				path := filepath.Join(store, oid[:2], oid[2:])
				if err := os.Rename(path, path+".lost"); !os.IsNotExist(err) {
					testutil.FailErr(t, "damage retained history", err)
					moved = append(moved, path)
				}
			}
			if len(moved) == 0 || git("show", "topic:main.go") != job.ID {
				t.Fatal("expected only the worker to have the topic object in its repository")
			}
			_, err := newMergeServiceForFixture(t, f).RejectOverlay(ctx, job.ParentSessionID, job.ID, "discard")
			testutil.FailErr(t, "reject published result", err)
			if got, ok := f.queue.reads.Get(job.ID); !ok || got.WorkspaceRoot != root || git("show", "topic:main.go") != job.ID {
				t.Fatal("released a repository without all its retained objects")
			}
			for _, path := range moved {
				testutil.FailErr(t, "restore history", os.Rename(path+".lost", path))
			}
			removed, err := f.queue.Branches.ReleaseDisposedBranches(ctx)
			if err != nil || removed != 0 || git("show", "topic:main.go") != job.ID {
				t.Fatalf("retained publication after repair: removed=%d err=%v", removed, err)
			}
		})
	}
}

func TestReleaseNeedsObjectsUsedOnlyByProjectMetadata(t *testing.T) {
	for _, kind := range []string{"tag", "index", "stash"} {
		t.Run(kind, func(t *testing.T) {
			selector := platform.NewSelector(platform.Config{})
			selector.Confinement = nil
			f := newLayeredWorkerFixture(t, selector)
			project := func(args ...string) string { return strings.TrimSpace(gittest.Run(t, f.source, args...)) }
			testutil.FailErr(t, "prepare separate blob", os.WriteFile(filepath.Join(f.source, "main.go"), []byte(kind), 0o644))
			project("add", "main.go")
			oid := project("rev-parse", ":main.go")
			ref := ":main.go"
			switch kind {
			case "stash":
				project("stash", "push", "--", "main.go")
				ref = "stash:main.go"
			case "tag":
				project("tag", "saved", oid)
				project("restore", "--staged", "--worktree", "main.go")
				ref = "refs/tags/saved"
			case "index":
				project("restore", "--source=HEAD", "--worktree", "main.go")
			}
			job := f.claim(t)
			root := job.WorkspaceRoot
			read := func() string { return strings.TrimSpace(gittest.Run(t, root, "cat-file", "blob", ref)) }
			if got := read(); got != kind {
				t.Fatalf("prepared %s holds %q", ref, got)
			}
			release := func() error {
				return f.manager.DestroyWorkerWorkspace(t.Context(), &workspace.Binding{ID: job.ID, Root: root})
			}
			path := filepath.Join(f.source, ".git", "objects", oid[:2], oid[2:])
			testutil.FailErr(t, "lose project object", os.Rename(path, path+".lost"))
			if err := release(); err == nil || read() != kind {
				t.Fatalf("missing %s object did not protect worker: %v", kind, err)
			}
			testutil.FailErr(t, "repair project object", os.Rename(path+".lost", path))
			err := release()
			if kind == "stash" {
				if err == nil || read() != kind {
					t.Fatalf("released unverified stash history: %v", err)
				}
				return
			}
			testutil.FailErr(t, "release after object repair", err)
			if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("worker after release: %v", err)
			}
		})
	}
}
