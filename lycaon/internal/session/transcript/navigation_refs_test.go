package transcript

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubProjects struct {
	proj *project.Project
}

func (s stubProjects) Get(_ context.Context, id string) (*project.Project, error) {
	if s.proj != nil && s.proj.ID == id {
		return s.proj, nil
	}
	return nil, os.ErrNotExist
}

type stubWorkers struct {
	tasks map[string]*api.WorkerTask
}

func (s stubWorkers) ReadTask(_ context.Context, id string) (*api.WorkerTask, bool, error) {
	if id == "unreadable" {
		return nil, false, os.ErrPermission
	}
	task, ok := s.tasks[id]
	return task, ok, nil
}

type stubWorkspace struct{}

func (stubWorkspace) Roots(context.Context, *api.Session) ([]projectroot.RootRef, error) {
	return nil, nil
}

func (stubWorkspace) Binding(context.Context, *api.Session) (project.Binding, bool, error) {
	return project.Binding{}, false, nil
}

func TestNavigationRefsResolvesWorkerSummaryQueueFallbackParentAndMissingAreas(t *testing.T) {
	ctx := t.Context()
	data := storetest.New(t, testdbseed.DefaultProjectID)
	folders := scratch.New(t.TempDir())
	folders.BindNames(data.Sessions)

	parent, err := data.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent", err)
	worker, err := data.Sessions.CreateChild(ctx, parent, api.SpawnChildRequest{AgentType: "implementer"})
	testutil.FailErr(t, "create worker", err)

	parentAreas, err := folders.SessionAreasFor(ctx, parent.ID)
	testutil.FailErr(t, "parent areas", err)
	workerAreas, err := folders.SessionAreasFor(ctx, worker.ID)
	testutil.FailErr(t, "worker areas", err)

	parentRel, ok := parentAreas.ToOutsideRel("$scratch/x")
	if !ok {
		t.Fatalf("parent ToOutsideRel failed: %+v", parentAreas)
	}
	workerRel, ok := workerAreas.ToOutsideRel("$scratch/x")
	if !ok {
		t.Fatalf("worker ToOutsideRel failed: %+v", workerAreas)
	}

	branchDir := filepath.Join(t.TempDir(), "branch-ws")
	branchFile := filepath.Join(branchDir, "src", "branch.go")
	testutil.FailErr(t, "mkdir branch src", os.MkdirAll(filepath.Dir(branchFile), 0700))
	testutil.FailErr(t, "write branch file", os.WriteFile(branchFile, []byte("package branch\n"), 0600))
	testutil.FailErr(t, "write branch job meta", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(branchDir), workspace.JobMeta{
		FormatVersion:    1,
		SnapshotComplete: true,
		Roots:            []workspace.JobMetaRoot{{ID: "branch-root", Path: branchDir, Label: "branch", IsPrimary: true}},
	}))

	svc := New(data.Sessions, data.Transcript, data.Turns, data.People, stubWorkspace{})
	svc.SetScratch(folders)
	svc.SetProjects(stubProjects{proj: &project.Project{
		ID:      testdbseed.DefaultProjectID,
		Outside: project.Root{ID: "outside"},
	}})
	svc.SetWorkers(stubWorkers{tasks: map[string]*api.WorkerTask{
		"job-fallback": {
			ID:             "job-fallback",
			ProjectID:      testdbseed.DefaultProjectID,
			ChildSessionID: worker.ID,
			Scope:          &api.TaskScope{Mode: api.TaskScopeModeWrite},
			WorkspaceKind:  api.WorkerWorkspaceKindOwnFolder,
			WorkerFolders:  api.WorkerFolders{WorkspaceRoot: branchDir},
		},
	}})

	parentTarget := api.NavigationTarget{ProjectID: testdbseed.DefaultProjectID, RootID: "outside", Path: parentRel, EntryKind: api.NavigationEntryKindFile, FileID: "fid-parent"}
	workerTarget := api.NavigationTarget{ProjectID: testdbseed.DefaultProjectID, RootID: "outside", Path: workerRel, EntryKind: api.NavigationEntryKindFile, FileID: "fid-worker"}
	branchTarget := api.NavigationTarget{ProjectID: testdbseed.DefaultProjectID, RootID: "branch-root", Path: "src/branch.go", EntryKind: api.NavigationEntryKindFile, FileID: "fid-branch"}

	msgs := []api.Message{
		{
			ID:            "m-summary",
			Role:          api.MessageRoleAssistant,
			Content:       "Persisted summary $scratch/x and @scratch/x",
			WorkerSummary: &api.WorkerSummaryMeta{ChildSessionID: worker.ID, WorkerID: "job-persisted"},
			SourceContext: &api.SourceContext{Locations: []api.NavigationTarget{workerTarget}},
		},
		{
			ID:            "m-queue-fallback",
			Role:          api.MessageRoleAssistant,
			Content:       "Queue fallback $scratch/x and " + branchFile,
			WorkerID:      "job-fallback",
			SourceContext: &api.SourceContext{Locations: []api.NavigationTarget{workerTarget, branchTarget}},
		},
		{
			ID:            "m-parent",
			Role:          api.MessageRoleAssistant,
			Content:       "Parent reply $scratch/x",
			SourceContext: &api.SourceContext{Locations: []api.NavigationTarget{parentTarget}},
		},
		{
			ID:            "m-missing",
			Role:          api.MessageRoleAssistant,
			Content:       "Missing child $scratch/x",
			WorkerSummary: &api.WorkerSummaryMeta{ChildSessionID: "missing-session", WorkerID: "job-missing"},
			SourceContext: &api.SourceContext{Locations: []api.NavigationTarget{workerTarget}},
		},
	}

	// Without the worker binding, a scratch reference must not be
	// interpreted as belonging to the parent, even if that file exists.
	unread, absent := msgs[2], msgs[2]
	unread.ID, unread.WorkerID = "m-unreadable", "unreadable"
	absent.ID, absent.WorkerID = "m-absent", "absent"
	msgs = append(msgs, unread, absent)
	svc.NavigationRefs(ctx, parent.ID, msgs)
	if len(msgs[4].NavigationRefs) != 0 || len(msgs[5].NavigationRefs) != 1 || msgs[5].NavigationRefs[0].FileID != parentTarget.FileID {
		t.Fatalf("unreadable refs = %+v, absent refs = %+v", msgs[4].NavigationRefs, msgs[5].NavigationRefs)
	}

	if len(msgs[0].NavigationRefs) != 2 {
		t.Fatalf("persisted summary refs = %+v, want 2", msgs[0].NavigationRefs)
	}
	for _, ref := range msgs[0].NavigationRefs {
		if ref.Status != api.NavigationResolved || ref.FileID != workerTarget.FileID || ref.Path != workerRel {
			t.Fatalf("persisted summary ref = %+v, want worker %+v", ref, workerTarget)
		}
	}

	if len(msgs[1].NavigationRefs) != 2 {
		t.Fatalf("queue fallback refs = %+v, want 2 (scratch + branch)", msgs[1].NavigationRefs)
	}
	if ref := msgs[1].NavigationRefs[0]; ref.Status != api.NavigationResolved || ref.FileID != workerTarget.FileID || ref.Path != workerRel {
		t.Fatalf("queue fallback scratch ref = %+v, want worker %+v", ref, workerTarget)
	}
	if ref := msgs[1].NavigationRefs[1]; ref.Status != api.NavigationResolved || ref.FileID != branchTarget.FileID || ref.RootID != "branch-root" || ref.Path != "src/branch.go" {
		t.Fatalf("queue fallback branch ref = %+v, want branch %+v", ref, branchTarget)
	}

	if len(msgs[2].NavigationRefs) != 1 || msgs[2].NavigationRefs[0].Status != api.NavigationResolved || msgs[2].NavigationRefs[0].FileID != parentTarget.FileID || msgs[2].NavigationRefs[0].Path != parentRel {
		t.Fatalf("parent reply refs = %+v, want parent %+v", msgs[2].NavigationRefs, parentTarget)
	}

	if len(msgs[3].NavigationRefs) != 0 {
		t.Fatalf("missing child refs = %+v, want unresolved/empty", msgs[3].NavigationRefs)
	}
}
