package contract

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/tools/toolstest"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

// A worker's child session delegates in the parent's project directory, never in
// the overlay its write task stages into.
func TestWorkerChildDelegationProjectDirInvariantContract(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	overlay := filepath.Join(dir, settingsoverlay.DirName(), "overlays", "job-write")
	sqlDB := testdbfixture.Open(t, "child-delegation.db")
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dir)
	sessions := store.NewSQL(sqlDB)
	parent, err := sessions.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	contractcheck.FailErr(t, "create parent", err)
	if parent.WorkspacePath != dir {
		t.Fatalf("parent workspace = %q, want the project root %q", parent.WorkspacePath, dir)
	}

	task := api.WorkerTask{
		Prompt: "fixture", Brief: "fixture",
		ID: "job-write", ParentSessionID: parent.ID, ProjectID: testdbseed.DefaultProjectID, WorkspacePath: dir,
		AgentType: orchestration.ProfileImplementer, Status: api.WorkerStatusPending,
		WorkerFolders: api.WorkerFolders{WorkspaceRoot: overlay}, Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"**"}},
	}
	projScope := project.ProjectScope{ProjectID: testdbseed.DefaultProjectID, WorkspacePath: dir, HasRoots: true}
	contractcheck.FailErr(t, "enqueue defaults", worker.ApplyEnqueueDefaults(&task, projScope, worker.DefaultWorkersConfig()))
	_, err = worker.NewSQLServices(sqlDB, 4).Queue.Enqueue(ctx, task)
	contractcheck.FailErr(t, "enqueue", err)

	mgr := session.NewHost(sessions, session.Models{Client: llm.NewMockProvider(nil), Limits: settings.DefaultSessionLimits()}, toolstest.NewRegistry())
	child, err := mgr.Workers.SpawnChild(ctx, parent.ID, api.SpawnChildRequest{
		AgentType: orchestration.ProfileImplementer, Prompt: "write", WorkerJobID: task.ID,
	})
	contractcheck.FailErr(t, "spawn child", err)
	if child.WorkspacePath != dir {
		t.Fatalf("child delegation dir = %q, want the project root %q", child.WorkspacePath, dir)
	}
	if child.WorkspacePath == overlay {
		t.Fatal("child delegation dir is the overlay workspace root")
	}
}
