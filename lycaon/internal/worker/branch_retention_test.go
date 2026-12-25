package worker

import (
	"context"
	"database/sql"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/backup"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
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

func RelocateWorkerInstallation(t *testing.T, original db.Handle, jobID string) (SQLServices, *workspace.Manager) {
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
	queue.Branches.SetWorkerWorkspaceManager(EarlierFormatBranches{manager})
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
	queue.Branches.SetWorkerWorkspaceManager(EarlierFormatBranches{workspace.NewManager(filepath.Join(dataDir, "worker-branches"), platform.NewSelector(platform.Config{}), workspace.Filesystem{})})
	id, err := queue.Enqueue(ctx, api.WorkerTask{ProjectID: testdbseed.DefaultProjectID, WorkspacePath: project, WorkspaceRootID: "root-id", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"."}}, AgentType: "implementer", Prompt: "edit", Brief: "edit"})
	testutil.FailErr(t, "enqueue unsealed worker", err)
	_, err = queue.ClaimNext(ctx, ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim unsealed worker", err)
	task, err := queue.Branches.ClaimWorkerBranch(ctx, id)
	testutil.FailErr(t, "materialize unsealed worker", err)
	testutil.FailErr(t, "write unsettled branch edit", os.WriteFile(filepath.Join(task.WorkspaceRoot, "main.go"), []byte("package unfinished\n"), 0o600))
	restoredServices, _ := RelocateWorkerInstallation(t, database, id)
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
type EarlierFormatBranches struct{ *workspace.Manager }

func (e EarlierFormatBranches) CreateWorkerBranch(ctx context.Context, roots []projectroot.RootRef, activeRootID, jobID string) (*workspace.Binding, workspace.SandboxLayout, error) {
	return e.CreateWorkerWorkspaceFromSources(ctx, roots, roots, activeRootID, jobID)
}

func (e EarlierFormatBranches) CreateWorkerWorkspaceFromSources(_ context.Context, roots, sources []projectroot.RootRef, _, jobID string) (*workspace.Binding, workspace.SandboxLayout, error) {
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
	handled, err := workspace.PublishBranchCheckpoint(ctx, task.WorkspaceRoot)
	testutil.FailErr(t, "publish checkpoint after relocated restore", err)
	if !handled {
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
