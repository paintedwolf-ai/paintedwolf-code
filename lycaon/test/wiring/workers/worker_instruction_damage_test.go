package workers

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/worker/jobstate"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

func TestWorkerDamagedRecordStopsClaimsAndModel(t *testing.T) {
	ctx := t.Context()
	rec := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{
		{Pattern: ".", Text: wiring.MockWorkerCompletionJSON("complete", "Surveyed.", []string{"survey"})},
	}}))
	h := wiring.BuildForTest(t, wiring.WithLLMClient(rec), wiring.WithoutCoordinatorLoop())
	dir := t.TempDir()
	parent, err := h.CreateHarnessSession(t, api.CreateSessionRequest{}, dir)
	testutil.FailErr(t, "create session", err)
	child, err := h.Sessions.Manager.Workers.SpawnChild(ctx, parent.ID, api.SpawnChildRequest{AgentType: orchestration.ProfileRepoResearcher, Prompt: "survey"})
	testutil.FailErr(t, "spawn worker", err)
	q := h.Workers.Queue
	id, err := q.Enqueue(ctx, api.WorkerTask{
		ProjectID: child.ProjectID, ParentSessionID: parent.ID, ChildSessionID: child.ID,
		WorkspacePath: dir, AgentType: child.AgentType, Scope: &api.TaskScope{Mode: api.TaskScopeModeRead, Paths: []string{"."}},
		Files: []string{"job.go"}, Prompt: "Survey the project.", Brief: "Survey.",
	})
	testutil.FailErr(t, "enqueue job", err)
	actor := workerrecords.Actor{SessionID: parent.ID, Role: workerrecords.RoleCoordinator, PrincipalID: parent.ID}
	records := h.Workers.Records
	w, err := records.CreateWorker(ctx, actor, workerrecords.Op{ID: "survey"}, workerrecords.WorkerSpec{
		Name: "survey", ChildSessionID: child.ID, AgentType: child.AgentType, ScopeMode: workerrecords.ScopeRead,
		Files: []string{"plan.go"}, Criteria: []string{"survey"}, Charter: api.WorkerTaskCharter{Goal: "Survey."},
	})
	testutil.FailErr(t, "create worker", err)
	_, err = records.AdmitRound(ctx, actor, workerrecords.Op{ID: "round"}, w.WorkerID, workerrecords.RoundSpec{JobID: id, ExecutionTarget: "local"})
	testutil.FailErr(t, "admit round", err)
	claim := worker.ClaimRequest{ProjectID: parent.ProjectID, ExecutionTarget: api.ExecutionTargetLocal, ClaimedBy: "survey"}
	exec := wiring.WiringWorkerExecutor(h)
	loader := h.Workers.ContextLoader
	var observed []string
	loader.AgentsMDChain = func(_ context.Context, _, _ string, paths []string) (api.Message, error) {
		observed = slices.Clone(paths)
		return api.Message{}, nil
	}
	for _, column := range []string{"files_json", "criteria_json", "charter_json"} {
		task, err := q.ClaimNext(ctx, claim)
		testutil.FailErr(t, "claim healthy job", err)
		if task == nil || task.WorkerRecordID != w.WorkerID {
			t.Fatalf("unexpected job %+v", task)
		}
		var original string
		err = h.DB.QueryRowContext(ctx, "SELECT "+column+" FROM workers WHERE id=?", w.WorkerID).Scan(&original)
		testutil.FailErr(t, "read instructions", err)
		set := func(raw string) {
			t.Helper()
			_, err := h.DB.ExecContext(ctx, "UPDATE workers SET "+column+"=? WHERE id=?", raw, w.WorkerID)
			testutil.FailErr(t, "store instructions", err)
		}
		set("[null]")
		_, runErr := exec.Execute(ctx, *task, worker.RunContextForTask(*task, dir))
		if !errors.Is(runErr, db.ErrDamaged) || len(rec.AllRequests()) != 0 || observed != nil {
			t.Fatalf("%s execution err=%v, requests=%d, paths=%q", column, runErr, len(rec.AllRequests()), observed)
		}
		won, err := q.Retry(ctx, task, runErr)
		testutil.FailErr(t, "return damaged job", err)
		if !won {
			t.Fatal("lost damaged job claim")
		}
		if _, err := q.Branches.ClaimWorkerBranch(ctx, id); !errors.Is(err, db.ErrDamaged) {
			t.Fatalf("%s branch claim err=%v", column, err)
		}
		if next, err := q.ClaimNext(ctx, claim); next != nil || !errors.Is(err, jobstate.ErrUnreadableAssignment) {
			t.Fatalf("%s claim=%+v err=%v", column, next, err)
		}
		set(original)
	}
	task, err := q.ClaimNext(ctx, claim)
	testutil.FailErr(t, "claim repaired job", err)
	_, err = exec.Execute(ctx, *task, worker.RunContextForTask(*task, dir))
	testutil.FailErr(t, "execute repaired job", err)
	if len(rec.AllRequests()) == 0 || !slices.Equal(observed, []string{"job.go"}) {
		t.Fatalf("repaired requests=%d paths=%q", len(rec.AllRequests()), observed)
	}
	leg, err := loader.BuildWorkerPromptContext(workercontext.WithJob(ctx, id), child.ID, child)
	testutil.FailErr(t, "read repaired worker", err)
	if !slices.Equal(leg.CompletionCriteria, []string{"survey"}) {
		t.Fatalf("criteria=%v", leg.CompletionCriteria)
	}
}
