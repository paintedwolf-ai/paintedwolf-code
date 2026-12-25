package harnessfixture

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPreparedOverlaysUseRealQueueAndConflict(t *testing.T) {
	database := testdbfixture.Open(t, "fixture.db")
	projects := project.NewSQLRegistry(database)
	root := t.TempDir()
	testutil.FailErr(t, "write baseline", os.WriteFile(filepath.Join(root, "catalog.py"), []byte("value = 'base'\n"), 0o600))
	testutil.FailErr(t, "write preference", os.WriteFile(filepath.Join(root, "preferences.json"), []byte("amber"), 0o600))
	project, err := projects.Create(t.Context(), project.CreateParams{Roots: []project.AttachRootParams{{Path: root}}})
	testutil.FailErr(t, "create project", err)
	sessions := store.NewSQL(database)
	parent, err := sessions.Sessions.Create(t.Context(), api.CreateSessionRequest{WorkspaceRootID: project.Roots[0].ID}, project.ID)
	testutil.FailErr(t, "create parent", err)
	services := worker.NewSQLServices(database, 2)
	queue := &fixtureQueue{SQLQueue: services.Queue, TaskReads: services.Tasks}
	records := workerrecords.New(database)
	manager := workspace.NewManager(filepath.Join(testbaseline.DataDir(t, database), "worker-branches"), platform.NewSelector(platform.Config{}), workspace.Filesystem{})
	ledger := sourceledger.New(database, filepath.Join(testbaseline.DataDir(t, database), "source-content"), sourceledger.Timing{})
	queue.Branches.SetBaselineStore(ledger.Baselines)
	queue.Branches.SetProjectStore(projects)
	queue.Branches.SetWorkerWorkspaceManager(manager)
	lanes := &worker.WorkerLanes{Lanes: workerlane.New(manager, records), Records: records, State: workerlane.NewM14State(services.Tasks)}
	queue.Branches.SetWorkerLanes(lanes)
	setup := Setup{Overlays: []Overlay{
		{Label: "Filter", Files: map[string]string{"catalog.py": "value = 'filter'\n"}},
		{Label: "Page", ResultStatus: "partial", Files: map[string]string{"catalog.py": "value = 'page'\n"}},
	}, IntegrationFiles: map[string]string{"preferences.json": "violet"}}
	evidence, err := Prepare(t.Context(), queue, queue.TaskReads, records, queue.Branches, sessions.Sessions, parent, project.Roots[0], sessions.Transcript, setup, nil)
	testutil.FailErr(t, "prepare overlays", err)
	if queue.pendingOutcomes != 0 {
		t.Fatal("fixture exposed outcomes to the automatic coordinator wake path")
	}
	if len(evidence.Overlays) != 2 || evidence.Overlays[0].BaselineSHA256 != evidence.Overlays[1].BaselineSHA256 {
		t.Fatalf("baseline evidence: %+v", evidence)
	}
	for index, prepared := range evidence.Overlays {
		task, ok := queue.Get(prepared.JobID)
		if !ok || task.Status != api.WorkerStatusComplete || task.MergeStatus != api.WorkerMergeStatusPending || task.ChildSessionID == "" {
			t.Fatalf("fixture job: %+v", task)
		}
		wantStatus := "complete"
		if index == 1 {
			wantStatus = "partial"
		}
		if task.Result == nil || task.Result.Status != wantStatus || task.Result.CompletionReport == nil || string(task.Result.CompletionReport.LegStatus) != wantStatus || prepared.ResultStatus != wantStatus {
			t.Fatalf("worker return did not preserve %s: %+v", wantStatus, task.Result)
		}
		child, err := sessions.Sessions.Get(t.Context(), task.ChildSessionID)
		testutil.FailErr(t, "get child", err)
		if child.ParentSessionID != parent.ID {
			t.Fatalf("child parent: %s", child.ParentSessionID)
		}
		round, held, err := records.RoundByJob(t.Context(), prepared.JobID)
		testutil.FailErr(t, "read the round of a prepared job", err)
		if !held {
			t.Fatalf("job %s belongs to no worker", prepared.JobID)
		}
		coordinator := workerrecords.Actor{SessionID: parent.ID, Role: workerrecords.RoleCoordinator, PrincipalID: parent.ID}
		recorded, err := records.Worker(t.Context(), coordinator, round.WorkerID)
		testutil.FailErr(t, "read the worker of a prepared job", err)
		if recorded.ChildSessionID != task.ChildSessionID || recorded.AgentType != task.AgentType {
			t.Fatalf("worker %+v does not hold child chat %s", recorded, task.ChildSessionID)
		}
		settled, result, found, err := records.LatestSettledResult(t.Context(), coordinator, round.WorkerID)
		testutil.FailErr(t, "read the settled result of a prepared worker", err)
		if !found || settled.JobID != prepared.JobID || result.AccountedAt != "" {
			t.Fatalf("result of %s does not await the coordinator: settled %+v, result %+v", prepared.JobID, settled, result)
		}
	}
	service := &worker.MergeService{Lanes: lanes, Queue: queue, Branches: queue.Branches, Store: worker.NewSQLStore(database), Projects: projects, Workspace: manager, DataDir: t.TempDir(), SourceLedger: ledger, SourceHistory: ledger.Walk}
	first := evidence.Overlays[0].JobID
	landed, err := service.PromoteOverlay(t.Context(), parent.ID, first, api.PromoteOverlayInput{})
	testutil.FailErr(t, "promote first overlay", err)
	if landed.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("first promotion: %+v", landed)
	}
	second := evidence.Overlays[1].JobID
	preview, err := service.PreviewForSession(t.Context(), parent.ID, second, "", []string{"catalog.py"})
	testutil.FailErr(t, "preview second overlay", err)
	if len(preview.Conflicts) != 1 {
		t.Fatalf("expected actual conflict: %+v", preview)
	}
	resolved, err := service.PromoteOverlay(t.Context(), parent.ID, second, api.PromoteOverlayInput{
		Resolutions: []api.WorkerPromoteResolution{{Path: "catalog.py", Content: "value = 'filter-then-page'\n"}},
	})
	testutil.FailErr(t, "resolve second overlay", err)
	if resolved.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("second promotion: %+v", resolved)
	}
	body, err := os.ReadFile(filepath.Join(root, "catalog.py"))
	testutil.FailErr(t, "read integration", err)
	if string(body) != "value = 'filter-then-page'\n" {
		t.Fatalf("integrated source: %q", body)
	}
	body, err = os.ReadFile(filepath.Join(root, "preferences.json"))
	testutil.FailErr(t, "read user preference", err)
	if string(body) != "violet" {
		t.Fatalf("user edit lost: %q", body)
	}
	if _, err := Prepare(t.Context(), queue, queue.TaskReads, records, queue.Branches, sessions.Sessions, parent, project.Roots[0], sessions.Transcript, setup, nil); err == nil {
		t.Fatal("fixture reused an existing project")
	}
}

func TestSetupRejectsUnsafePaths(t *testing.T) {
	for _, path := range []string{"../escape", "/absolute", "a/../escape", ".paintedwolf/settings", ".git/config"} {
		setup := Setup{Overlays: []Overlay{{Label: "a", Files: map[string]string{path: "bad"}}, {Label: "b", Files: map[string]string{"ok": "ok"}}}}
		if err := setup.Validate(); err == nil {
			t.Errorf("accepted unsafe fixture path %q", path)
		}
	}
}

type fixtureQueue struct {
	*worker.SQLQueue
	*worker.TaskReads
	pendingOutcomes int
}

func (q *fixtureQueue) Complete(ctx context.Context, claimed *api.WorkerTask, result api.WorkerResult) (bool, error) {
	completed, err := q.SQLQueue.Complete(ctx, claimed, result)
	if err != nil {
		return completed, err
	}
	pending, err := q.ListPendingOutcomes(ctx)
	q.pendingOutcomes += len(pending)
	return completed, err
}
