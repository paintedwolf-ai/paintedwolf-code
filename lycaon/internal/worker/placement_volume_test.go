//go:build darwin || linux

package worker

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/backup"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/testvolume"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// A claim on a second volume stores only its logical address, survives the
// volume going away and returning, and travels in a backup to another device.
func TestPlacedWorkerSurvivesEjectAndRelocatesThroughBackup(t *testing.T) {
	volume, ran := testvolume.New(t, testvolume.Movable)
	if ran {
		return
	}
	ctx := t.Context()
	project := volume.Dir(t, "project")
	testutil.FailErr(t, "seed source", os.WriteFile(filepath.Join(project, "main.go"), []byte("package before\n"), 0o600))
	database := testdbfixture.Open(t, "store.db")
	services, task := claimPlacedWorker(t, database, project, "")
	dataDir := testbaseline.DataDir(t, database)
	queue := services.Queue
	id := task.ID
	root := task.WorkspaceRoot
	if !strings.HasPrefix(root, volume.Root+string(filepath.Separator)) {
		t.Fatalf("branch is not on the source's volume: %s", root)
	}
	testutil.FailErr(t, "worker edit", os.WriteFile(filepath.Join(root, "main.go"), []byte("package unfinished\n"), 0o600))

	var stored string
	testutil.FailErr(t, "read stored address", database.QueryRowContext(ctx, `SELECT workspace_relpath FROM worker_jobs WHERE id=?`, id).Scan(&stored))
	if !filepath.IsLocal(stored) || !strings.HasPrefix(stored, enginepaths.WorkerBranchesDirName+"/") {
		t.Fatalf("the store holds a volume path: %s", stored)
	}
	read, ok := queue.Get(id)
	if !ok || read.WorkspaceRoot != root {
		t.Fatalf("resolved root = %+v", read)
	}

	volume.Eject(t)
	read, ok = queue.Get(id)
	if !ok || read.WorkspaceRoot != root {
		t.Fatalf("resolved root while ejected = %+v", read)
	}
	if _, _, _, err := queue.Branches.EnsureWorkerBranch(ctx, id); !errors.Is(err, ErrWorkerBranchUnavailable) {
		t.Fatalf("ensure while ejected = %v", err)
	}
	testutil.FailErr(t, "upgrade readiness with an absent volume", backup.ValidateLiveReferences(ctx, database, dataDir))
	createOpts := backup.CreateOpts{ConfigDir: dataDir, DBPath: filepath.Join(dataDir, "store.db"), SQLDB: database, AppVersion: "test", SchemaUserVersion: db.SchemaVersion}
	if _, err := backup.Create(ctx, createOpts, filepath.Join(t.TempDir(), "absent.zip")); !errors.Is(err, backup.ErrCaptureIncomplete) {
		t.Fatalf("backup with an absent unsealed tree = %v", err)
	}

	volume.Remount(t)
	_, lease, _, err := queue.Branches.EnsureWorkerBranch(ctx, id)
	testutil.FailErr(t, "ensure after remount", err)
	body, err := os.ReadFile(filepath.Join(lease.Root, "main.go"))
	lease.Release()
	testutil.FailErr(t, "read after remount", err)
	if string(body) != "package unfinished\n" {
		t.Fatalf("edit after remount = %q", body)
	}

	relocatedServices, _ := relocateWorkerInstallation(t, database, id)
	relocated := relocatedServices.Queue
	moved, ok := relocated.Get(id)
	if !ok || strings.HasPrefix(moved.WorkspaceRoot, volume.Root) {
		t.Fatalf("restored root = %+v", moved)
	}
	body, err = os.ReadFile(filepath.Join(moved.WorkspaceRoot, "main.go"))
	testutil.FailErr(t, "read restored edit", err)
	if string(body) != "package unfinished\n" {
		t.Fatalf("restored edit = %q", body)
	}
	if _, err := workspace.LoadBranchLayout(moved.WorkspaceRoot); err != nil {
		t.Fatalf("restored layout: %v", err)
	}
}

func claimPlacedWorker(t *testing.T, database *db.Store, project, parent string) (SQLServices, *api.WorkerTask) {
	t.Helper()
	ctx := t.Context()
	testdbseed.InsertProjectRootWithID(t, database, testdbseed.DefaultProjectID, "root-id", project)
	dataDir := testbaseline.DataDir(t, database)
	services := NewSQLServices(database, 1)
	queue := services.Queue
	queue.Branches.SetBaselineStore(sourceledger.New(database, filepath.Join(dataDir, "source-content"), sourceledger.Timing{}).Baselines)
	queue.Branches.SetWorkerWorkspaceManager(workspace.NewManager(enginepaths.WorkerBranchesRootUnder(dataDir), platform.NewSelector(platform.Config{}), workspace.Filesystem{CloneFile: testvolume.CopyAsClone}))
	id, err := queue.Enqueue(ctx, api.WorkerTask{ParentSessionID: parent, ProjectID: testdbseed.DefaultProjectID, WorkspacePath: project, WorkspaceRootID: "root-id", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"."}}, AgentType: "implementer", Prompt: "edit", Brief: "edit"})
	testutil.FailErr(t, "enqueue", err)
	claim, err := queue.ClaimNext(ctx, ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim", err)
	task, err := queue.Branches.ClaimWorkerBranch(ctx, id)
	testutil.FailErr(t, "claim branch", err)
	task.ClaimToken = claim.ClaimToken
	return services, task
}

func TestPlacedGitWorkerPublishesAndLands(t *testing.T) {
	volume, ran := testvolume.Shared(t, testvolume.Movable)
	if ran {
		return
	}
	ctx := t.Context()
	project := volume.Dir(t, "git")
	file := filepath.Join(project, "main.go")
	testutil.FailErr(t, "seed project", os.WriteFile(file, []byte("package before\n"), 0o600))
	gittest.InitCommit(t, project, "before")
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, database, "parent", testdbseed.DefaultProjectID)
	services, task := claimPlacedWorker(t, database, project, "parent")
	if !strings.HasPrefix(task.WorkspaceRoot, volume.Root+string(filepath.Separator)) {
		t.Fatalf("worker did not use the project volume: %s", task.WorkspaceRoot)
	}
	const want = "package after\n"
	testutil.FailErr(t, "edit worker file", os.WriteFile(filepath.Join(task.WorkspaceRoot, "main.go"), []byte(want), 0o600))
	gittest.CommitAll(t, task.WorkspaceRoot, "after")
	queue := services.Queue
	if won, err := queue.Complete(ctx, task, api.WorkerResult{Status: "complete"}); err != nil || !won {
		t.Fatalf("publish worker result: won=%v err=%v", won, err)
	}
	service := &MergeService{Queue: queue, Branches: queue.Branches, Store: services.Promotions, DataDir: testbaseline.DataDir(t, database)}
	result, err := service.PromoteOverlay(ctx, "parent", task.ID, api.PromoteOverlayInput{})
	testutil.FailErr(t, "land worker result", err)
	if result.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("promotion = %+v", result)
	}
	body, err := os.ReadFile(file)
	testutil.FailErr(t, "read landed edit", err)
	if string(body) != want {
		t.Fatalf("landed edit = %q, want %q", body, want)
	}
}
