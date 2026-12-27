package session_test

import (
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/worker/workertest"
	"github.com/lycaon/lycaon/internal/workflow"
	"github.com/lycaon/lycaon/internal/workflow/persistence"
	"github.com/lycaon/lycaon/pkg/api"
)

type currentWorkerSettings struct {
	reads       []string
	budgetReads int
}

func (s *currentWorkerSettings) VerifyTestCommand(dir string) string {
	s.reads = append(s.reads, dir)
	return "go test ./..."
}

func (s *currentWorkerSettings) GetForProjectRoots([]string) (llm.ModelPolicy, error) {
	s.budgetReads++
	return llm.ModelPolicy{}, errors.New("receiver policy is unavailable")
}

func TestRecoverWorkerWithoutSettledObservation(t *testing.T) {
	code := policycode.WorkerSummaryTooLong.String()
	for _, tc := range []struct {
		name        string
		result      api.WorkerResult
		budgetReads int
	}{
		{"unevaluated", api.WorkerResult{Status: "complete"}, 1},
		{"evaluated", api.WorkerResult{Status: "complete", ReportEvaluated: true}, 0},
		{"feedback", api.WorkerResult{Status: "partial", HintCode: code, PolicyFeedback: &api.WorkerPolicyFeedback{Code: code, Effect: "block", Copy: map[string]string{"what": "Summary exceeds the limit."}}}, 0},
		{"failed", api.WorkerResult{Status: "failed"}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) { recoverStoredWorkerSummary(t, tc.result, tc.budgetReads) })
	}
}

func recoverStoredWorkerSummary(t *testing.T, result api.WorkerResult, wantBudgetReads int) {
	ctx := t.Context()
	db := testdbfixture.Open(t, "recovered-worker.db")
	dir := t.TempDir()
	testdbseed.InsertProjectRoot(t, db, testdbseed.DefaultProjectID, dir)
	sessions := store.NewSQL(db).Sessions
	parent, err := sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent", err)
	child, err := sessions.CreateChild(ctx, parent, api.SpawnChildRequest{AgentType: "implementer", Prompt: "write a file"})
	testutil.FailErr(t, "create child", err)
	queue, tasks := workertest.OnDatabase(t, db, 4)
	id := claimLoopWorker(t, queue, api.WorkerTask{
		ParentSessionID: parent.ID, ChildSessionID: child.ID, ProjectID: testdbseed.DefaultProjectID,
		WorkspacePath: dir, AgentType: "implementer", Prompt: "write a file", Brief: "write a file",
	})
	claimed, ok := tasks.Get(id)
	if !ok {
		t.Fatal("missing claim")
	}
	result.Summary = "Wrote the file."
	won, err := queue.Complete(ctx, claimed, result)
	testutil.FailErr(t, "commit outcome", err)
	if !won {
		t.Fatal("lost claim")
	}

	// Rebuild the delivery services with only the persisted result.
	q, reads := workertest.OnDatabase(t, db, 4)
	pending, err := reads.ListPendingOutcomes(ctx)
	testutil.FailErr(t, "read pending outcomes", err)
	if len(pending) != 1 || pending[0].ID != id || pending[0].Result == nil || pending[0].Result.ChangeReport != nil {
		t.Fatalf("want one result without an observation, got %+v", pending)
	}
	st := store.NewSQL(db)
	mgr := session.NewHost(st, session.Models{Client: llm.NewMockProvider(&llm.MockConfig{}), Limits: settings.DefaultSessionLimits()}, toolstest.NewRegistry())
	wf := workflow.NewManager(persistence.New(db), st, nil, nil)
	mgr.Workers.Results.SetProofs(wf.Fanout)
	mgr.Workers.Results.SetWorkflowSource(wf.Policy)
	mgr.SetWorkerQueue(reads, q, nil, q.Branches)
	current := &currentWorkerSettings{}
	mgr.Verification.SetVerifyConfig(current)
	mgr.Limits.SetModelSources(current, nil)
	bridge := worker.SessionOutcomeBridge{Results: mgr.Workers.Results}
	testutil.FailErr(t, "deliver stored outcome", bridge.OnWorkerComplete(ctx, id, *pending[0].Result))
	messages, err := st.Transcript.GetMessages(ctx, parent.ID)
	testutil.FailErr(t, "read parent transcript", err)
	var summaries int
	for _, msg := range messages {
		summary := msg.WorkerSummary
		if summary == nil || summary.WorkerID != id {
			continue
		}
		summaries++
		if wantBudgetReads == 0 {
			continue
		}
		if summary.Grounding == nil {
			t.Fatal("missing worker audit")
		}
		var status api.CitationGroundingCheckStatus
		for _, check := range summary.Grounding.Checks {
			if check.ID == "implementer_artifact" {
				status = check.Status
			}
		}
		if status != api.CitationGroundingCheckStatusAdvisory {
			t.Fatalf("artifact audit = %q, want unknown", status)
		}
	}
	if summaries != 1 {
		t.Fatalf("got %d summaries for the recovered job", summaries)
	}
	testutil.FailErr(t, "acknowledge delivery", q.MarkOutcomeDelivered(ctx, id))
	pending, err = reads.ListPendingOutcomes(ctx)
	testutil.FailErr(t, "check acknowledgement", err)
	if len(pending) != 0 {
		t.Fatalf("still pending: %+v", pending)
	}
	if current.budgetReads != wantBudgetReads {
		t.Fatalf("receiver policy read %d times, want %d", current.budgetReads, wantBudgetReads)
	}
	if len(current.reads) != 0 {
		t.Fatalf("read current settings for a historical gap: %v", current.reads)
	}
}
