package wiring

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// A round that ends on an open question reports the question, not a result.
func TestAnOpenQuestionIsReportedToTheCoordinator(t *testing.T) {
	h := BuildForTest(t)
	ctx := context.Background()
	dir := t.TempDir()

	sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{}, dir)
	testutil.FailErr(t, "create session", err)

	task := wire.WorkerTask{
		ParentSessionID: sess.ID,
		AgentType:       "implementer",
		Prompt:          "Wire the parser",
		Brief:           "fixture",
		Status:          wire.WorkerStatusPending,
		SpawnReason:     wire.SpawnReasonHumanRequest,
	}
	testutil.FailErr(t, "enqueue defaults", worker.ApplyEnqueueDefaults(&task, project.ProjectScope{ProjectID: testdbseed.DefaultProjectID, WorkspacePath: dir}, worker.DefaultWorkersConfig()))
	jobID, err := h.Workers.Queue.Enqueue(ctx, task)
	testutil.FailErr(t, "enqueue", err)
	child, err := h.Store.Sessions.CreateChild(ctx, sess, wire.SpawnChildRequest{AgentType: "implementer", Prompt: "Wire the parser"})
	testutil.FailErr(t, "create child", err)
	testutil.FailErr(t, "set child", h.Workers.Queue.SetChildSessionID(ctx, jobID, child.ID))
	records := workerrecords.New(h.DB)
	coord := workerrecords.Actor{SessionID: sess.ID, Role: workerrecords.RoleCoordinator, PrincipalID: sess.ID}
	w, err := records.CreateWorker(ctx, coord, workerrecords.Op{ID: "create-parser"}, workerrecords.WorkerSpec{
		Name: "parser", AgentType: "implementer", ScopeMode: "write", Charter: wire.WorkerTaskCharter{Goal: "fixture"}, ChildSessionID: child.ID,
	})
	testutil.FailErr(t, "create worker", err)
	_, err = records.AdmitRound(ctx, coord, workerrecords.Op{ID: "admit-parser"}, w.WorkerID, workerrecords.RoundSpec{JobID: jobID, ExecutionTarget: "local"})
	testutil.FailErr(t, "admit round", err)
	claimed, err := h.Workers.Queue.ClaimNext(ctx, worker.ClaimRequest{
		ProjectID:       sess.ProjectID,
		ExecutionTarget: wire.ExecutionTargetLocal,
		ClaimedBy:       "needs-decision-test",
	})
	testutil.FailErr(t, "claim worker", err)

	_, err = h.Sessions.Manager.Decisions.Put(ctx, wire.WorkerDecisionRequest{
		ChildSessionID: child.ID, WorkerID: jobID, BlockerClass: wire.WorkerBlockerDecision,
		Question: "Use the existing parser or write a new one?", Options: []string{"reuse internal/parse", "write a new parser"},
	})
	testutil.FailErr(t, "ask", err)

	status, err := h.Sessions.Manager.Workers.Summaries.Append(ctx, sess.ID, workeroutcomes.SummaryInput{
		JobID:          jobID,
		Attempt:        claimed.Attempt,
		ChildSessionID: child.ID,
		AgentType:      "implementer",
		Status:         "complete",
	})
	testutil.FailErr(t, "append worker summary", err)
	if status != "needs_decision" {
		t.Fatalf("status = %q want needs_decision", status)
	}
	completed, err := h.Workers.Queue.Complete(ctx, claimed, wire.WorkerResult{Status: status})
	testutil.FailErr(t, "complete worker", err)
	if !completed {
		t.Fatal("worker completion claim lost")
	}
	parentMsgs, err := h.Store.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "parent messages", err)
	if !AnyMessageContains(parentMsgs, "decision_request_json") {
		t.Fatal("parent envelope missing structured decision")
	}
	var envelope string
	for _, m := range parentMsgs {
		if m.WorkerSummary != nil && strings.Contains(m.WorkerSummary.Envelope, "decision_request_json") {
			envelope = m.WorkerSummary.Envelope
			break
		}
	}
	env, ok := workercompletion.ParseWorkerCompletionEnvelope(envelope)
	if !ok || env.DecisionRequest == nil {
		t.Fatalf("structured decision missing: ok=%v", ok)
	}
	if env.DecisionRequest.Question != "Use the existing parser or write a new one?" {
		t.Fatalf("decision question = %q", env.DecisionRequest.Question)
	}
	if env.DecisionRequest.BlockerClass != wire.WorkerBlockerDecision {
		t.Fatalf("blocker_class = %q", env.DecisionRequest.BlockerClass)
	}

}
