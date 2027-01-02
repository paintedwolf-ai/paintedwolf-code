package harnessfixture

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestScriptedParentNeverFallsBackForUnplannedChildren(t *testing.T) {
	h := newScriptedHarness(t, map[string]string{"app.py": "baseline"})
	controller := h.workers()
	setup := Setup{Policy: WorkerPolicyScripted, Overlays: []Overlay{{Label: "Existing", Files: map[string]string{"app.py": "prepared"}}}}
	evidence, err := Prepare(t.Context(), h.queue, h.tasks, h.queue.Branches, workerrecords.NewStore(h.database), h.sessions.Sessions, h.parent, h.attached.Roots[0], h.sessions.Transcript, setup, nil)
	testutil.FailErr(t, "prepare", err)
	testutil.FailErr(t, "install", controller.Install(h.parent.ID, setup, evidence))
	scope := api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"app.py"}}
	for _, child := range []string{evidence.Overlays[0].ChildSessionID, ""} {
		job := h.dispatch(child, scope, nil)
		_, err := controller.Execute(t.Context(), *job, worker.WorkerRunContext{ProjectDir: h.root})
		if err == nil || h.outcome(job.ID).Code != FailureDispatchUnplanned {
			t.Fatalf("unplanned execution: %v", err)
		}
		bound, _ := h.tasks.Get(job.ID)
		_, err = controller.Execute(t.Context(), *bound, worker.WorkerRunContext{ProjectDir: h.root})
		if err == nil || h.fallback.calls != 0 {
			t.Fatalf("resumed unplanned child reached fallback: %v", err)
		}
	}
}

func TestScriptedCancellationDoesNotConsumeDelivery(t *testing.T) {
	h := newScriptedHarness(t, map[string]string{"app.py": "baseline"})
	controller := h.workers()
	setup := Setup{Dispatches: []DispatchScript{{Label: "App", Mode: "write", Paths: []string{"app.py"}, Stages: []WorkerStage{{Kind: StageComplete, Files: map[string]string{"app.py": "complete"}, Verify: "checks"}}}}}
	testutil.FailErr(t, "install", controller.Install(h.parent.ID, setup, Evidence{}))
	job := h.dispatch("", api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"./app.py", "app.py"}}, nil)
	verify := controller.verify
	controller.verify = func(context.Context, *api.Session, *api.WorkerTask, string) (*tools.SourceRunCapture, error) {
		return nil, context.Canceled
	}
	_, err := controller.Execute(t.Context(), *job, worker.WorkerRunContext{ProjectDir: h.root})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled execution: %v", err)
	}
	if _, err := os.Stat(filepath.Join(controller.root, "outcomes", job.ID+".json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("canceled delivery recorded a successful outcome")
	}
	bound, _ := h.tasks.Get(job.ID)
	controller.verify = verify
	_, err = controller.Execute(t.Context(), *bound, worker.WorkerRunContext{ProjectDir: h.root})
	testutil.FailErr(t, "retry canceled delivery", err)
	if h.outcome(job.ID).Kind != string(StageComplete) {
		t.Fatal("retry did not deliver the original stage")
	}
}

func TestScriptedDeliveryErrorIsPrivateAndCannotReportComplete(t *testing.T) {
	h := newScriptedHarness(t, map[string]string{"app.py": "baseline"})
	controller := h.workers()
	setup := Setup{Dispatches: []DispatchScript{{Label: "App", Mode: "write", Paths: []string{"app.py"}, Stages: []WorkerStage{{Kind: StageComplete, Files: map[string]string{"app.py": "complete"}, Verify: "checks"}}}}}
	testutil.FailErr(t, "install", controller.Install(h.parent.ID, setup, Evidence{}))
	controller.verify = func(context.Context, *api.Session, *api.WorkerTask, string) (*tools.SourceRunCapture, error) {
		return nil, errors.New("private fixture verification failed")
	}
	job := h.dispatch("", api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"app.py"}}, nil)
	_, err := controller.Execute(t.Context(), *job, worker.WorkerRunContext{ProjectDir: h.root})
	if err == nil || err.Error() != ScriptedFailureMessage {
		t.Fatalf("leaked delivery error: %v", err)
	}
	outcome := h.outcome(job.ID)
	if outcome.Kind != "error" || outcome.Code != FailureExecution || outcome.Detail != "private fixture verification failed" {
		t.Fatalf("dishonest receipt: %+v", outcome)
	}
}

func TestAnsweredDecisionDeliveryErrorDoesNotBecomeComplete(t *testing.T) {
	h := newScriptedHarness(t, map[string]string{"app.py": "baseline"})
	controller := h.workers()
	delivery := Delivery{Files: map[string]string{"app.py": "complete"}, Verify: "checks"}
	setup := Setup{Dispatches: []DispatchScript{{Label: "App", Mode: "write", Paths: []string{"app.py"}, Stages: []WorkerStage{{
		Kind: StageNeedsDecision, Question: "Which option?", Options: []string{"first", "second"},
		Outcomes: map[string]Delivery{"first": delivery, "second": delivery},
	}}}}}
	testutil.FailErr(t, "install decision fixture", controller.Install(h.parent.ID, setup, Evidence{}))
	job := h.dispatch("", api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"app.py"}}, nil)
	result, err := controller.Execute(t.Context(), *job, worker.WorkerRunContext{ProjectDir: h.root})
	testutil.FailErr(t, "reach decision", err)
	bound, _ := h.tasks.Get(job.ID)
	job.ChildSessionID = bound.ChildSessionID
	_, err = h.queue.Complete(t.Context(), job, result)
	testutil.FailErr(t, "hold decision job", err)
	testutil.FailErr(t, "answer decision", h.sessions.Transcript.AppendMessages(t.Context(), bound.ChildSessionID, answerMessage(t, api.WorkerDecisionRequest{Question: "Which option?", Options: []string{"first", "second"}}, "first", worker.DecisionResolvedByCoordinator)))
	controller.verify = func(context.Context, *api.Session, *api.WorkerTask, string) (*tools.SourceRunCapture, error) {
		return nil, errors.New("decision delivery verification failed")
	}
	_, err = controller.Execute(t.Context(), *job, worker.WorkerRunContext{ProjectDir: h.root})
	if err == nil || err.Error() != ScriptedFailureMessage {
		t.Fatalf("decision delivery error = %v", err)
	}
	outcome := h.outcome(job.ID)
	if outcome.Kind != "error" || outcome.Code != FailureExecution || outcome.Detail != "decision delivery verification failed" {
		t.Fatalf("failed delivery receipt = %+v", outcome)
	}
}

func TestIndependentScriptedLegsVerifyConcurrently(t *testing.T) {
	h := newScriptedHarness(t, map[string]string{"app.py": "baseline", "lib.py": "baseline"})
	controller := h.workers()
	setup := Setup{}
	for _, path := range []string{"app.py", "lib.py"} {
		setup.Dispatches = append(setup.Dispatches, DispatchScript{Label: path, Mode: "write", Paths: []string{path}, Stages: []WorkerStage{{Kind: StageComplete, Files: map[string]string{path: "complete"}, Verify: "checks"}}})
	}
	testutil.FailErr(t, "install", controller.Install(h.parent.ID, setup, Evidence{}))
	var entered atomic.Int32
	release := make(chan struct{})
	controller.verify = func(ctx context.Context, _ *api.Session, _ *api.WorkerTask, _ string) (*tools.SourceRunCapture, error) {
		if entered.Add(1) == 2 {
			close(release)
		}
		select {
		case <-release:
			return &tools.SourceRunCapture{Verdict: api.SourceVerdictPassed}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	ctx := t.Context()
	results := make(chan error, 2)
	for _, path := range []string{"app.py", "lib.py"} {
		job := h.dispatch("", api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{path}}, nil)
		go func() {
			_, err := controller.Execute(ctx, *job, worker.WorkerRunContext{ProjectDir: h.root})
			results <- err
		}()
	}
	for range 2 {
		testutil.FailErr(t, "independent leg delivery", <-results)
	}
}

func TestOutcomeHistoryRetainsTheDecisionTransition(t *testing.T) {
	h := newScriptedHarness(t, map[string]string{"app.py": "baseline"})
	w := h.workers()
	for _, kind := range []string{"needs_decision", "delivered"} {
		testutil.FailErr(t, "record transition", w.record(Outcome{JobID: "job", ChildSessionID: "child", Kind: kind}))
	}
	body, err := os.ReadFile(filepath.Join(w.root, "outcomes", "job.json"))
	testutil.FailErr(t, "read history", err)
	var history []Outcome
	testutil.FailErr(t, "decode history", json.Unmarshal(body, &history))
	if len(history) != 2 || history[0].Kind != "needs_decision" || history[1].Kind != "delivered" {
		t.Fatalf("lost decision history: %+v", history)
	}
}

func TestAnsweredOptionTiesAnswerToPendingQuestion(t *testing.T) {
	h := newScriptedHarness(t, map[string]string{"app.py": "baseline"})
	controller := h.workers()
	deliveryA := Delivery{Files: map[string]string{"app.py": "alpha"}, Verify: "checks"}
	deliveryB := Delivery{Files: map[string]string{"app.py": "beta"}, Verify: "checks"}
	setup := Setup{Dispatches: []DispatchScript{{
		Label: "TwoQuestions", Mode: "write", Paths: []string{"app.py"},
		Stages: []WorkerStage{
			{
				Kind: StageNeedsDecision, Question: "First choice?", Options: []string{"alpha", "beta"},
				Outcomes: map[string]Delivery{"alpha": deliveryA, "beta": deliveryB},
			},
			{
				Kind: StageNeedsDecision, Question: "Second choice?", Options: []string{"alpha", "beta"},
				Outcomes: map[string]Delivery{"alpha": deliveryA, "beta": deliveryB},
			},
		},
	}}}
	testutil.FailErr(t, "install", controller.Install(h.parent.ID, setup, Evidence{}))

	job1 := h.dispatch("", api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"app.py"}}, nil)
	res1, err := controller.Execute(t.Context(), *job1, worker.WorkerRunContext{ProjectDir: h.root})
	testutil.FailErr(t, "stage 1 ask", err)
	bound, _ := h.tasks.Get(job1.ID)
	job1.ChildSessionID = bound.ChildSessionID
	_, err = h.queue.Complete(t.Context(), job1, res1)
	testutil.FailErr(t, "hold stage 1", err)

	// Answer Q1 with "alpha" and complete Q1's delivery.
	first, _, err := h.decisions.Get(t.Context(), bound.ChildSessionID)
	testutil.FailErr(t, "load Q1", err)
	testutil.FailErr(t, "answer Q1", worker.NewSQLDecisionResolver(h.sessions, h.queue).Resolve(t.Context(), first,
		answerMessage(t, first, "alpha", worker.DecisionResolvedByCoordinator)))
	job1, err = h.queue.ClaimNext(t.Context(), worker.ClaimRequest{ProjectID: h.attached.ID, ClaimedBy: "local", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim answered job", err)
	res1Done, err := controller.Execute(t.Context(), *job1, worker.WorkerRunContext{ProjectDir: h.root})
	testutil.FailErr(t, "stage 1 deliver", err)
	if res1Done.Status != string(api.WorkerSummaryStatusComplete) || h.outcome(job1.ID).Option != "alpha" {
		t.Fatalf("stage 1 delivery = %+v outcome=%+v", res1Done, h.outcome(job1.ID))
	}

	settled, err := h.queue.Complete(t.Context(), job1, res1Done)
	if err != nil || !settled {
		t.Fatalf("settle stage 1: %v, %v", settled, err)
	}

	// Stage 2 asks Q2; Q1's earlier "alpha" answer must not satisfy Q2.
	job2 := h.dispatch(bound.ChildSessionID, api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"app.py"}}, nil)
	res2, err := controller.Execute(t.Context(), *job2, worker.WorkerRunContext{ProjectDir: h.root})
	testutil.FailErr(t, "stage 2 ask", err)
	if res2.Status != string(api.WorkerSummaryStatusNeedsDecision) {
		t.Fatalf("stage 2 status = %q, want needs_decision", res2.Status)
	}
	// Replaying job2 before Q2 is answered must keep needs_decision, not deliver Q1's answer.
	replay2, err := controller.Execute(t.Context(), *job2, worker.WorkerRunContext{ProjectDir: h.root})
	testutil.FailErr(t, "stage 2 replay unanswered", err)
	if replay2.Status != string(api.WorkerSummaryStatusNeedsDecision) {
		t.Fatalf("unanswered stage 2 replay = %+v, want needs_decision", replay2)
	}

	// Answering Q2 with "beta" delivers Q2's chosen option.
	testutil.FailErr(t, "answer Q2", h.sessions.Transcript.AppendMessages(t.Context(), bound.ChildSessionID,
		answerMessage(t, api.WorkerDecisionRequest{Question: "Second choice?", Options: []string{"alpha", "beta"}}, "beta", worker.DecisionResolvedByCoordinator)))
	res2Done, err := controller.Execute(t.Context(), *job2, worker.WorkerRunContext{ProjectDir: h.root})
	testutil.FailErr(t, "stage 2 deliver", err)
	if res2Done.Status != string(api.WorkerSummaryStatusComplete) || h.outcome(job2.ID).Option != "beta" {
		t.Fatalf("stage 2 delivery = %+v outcome=%+v", res2Done, h.outcome(job2.ID))
	}
}

func TestExcerptLineUsesObservedLinesNotDisk(t *testing.T) {
	h := newScriptedHarness(t, map[string]string{"app.py": "disk line 1\ndisk line 2\n"})
	controller := h.workers()
	controller.read = func(context.Context, *api.Session, *api.WorkerTask, string) (string, string, error) {
		return "read#1", "[read#1]\n{\"stdout\":\"observed line 1\\nobserved line 2\\n\",\"exit_code\":0}", nil
	}
	setup := Setup{Dispatches: []DispatchScript{{
		Label: "ReadObserved", Mode: "read", Paths: []string{"app.py"},
		Stages: []WorkerStage{{Kind: StageComplete, Findings: []Finding{{Path: "app.py", Line: 2, Note: "seen"}}}},
	}}}
	testutil.FailErr(t, "install", controller.Install(h.parent.ID, setup, Evidence{}))
	job := h.dispatch("", api.TaskScope{Mode: api.TaskScopeModeRead, Paths: []string{"app.py"}}, nil)
	res, err := controller.Execute(t.Context(), *job, worker.WorkerRunContext{ProjectDir: h.root})
	testutil.FailErr(t, "execute read", err)
	if res.CompletionReport == nil || len(res.CompletionReport.Findings) != 1 || res.CompletionReport.Findings[0].Excerpt != "observed line 2" {
		t.Fatalf("read findings = %+v, want observed line 2", res.CompletionReport)
	}
	// Requesting a line beyond the observed content must fail even though disk has 2 lines.
	if _, err := excerptLine("app.py", 2, "[read#1]\n{\"stdout\":\"only line 1\\n\"}"); err == nil {
		t.Fatal("excerptLine quoted a line beyond observed content")
	}
}

func TestFailedStageRefusesExtraOptionsAndOutcomes(t *testing.T) {
	delivery := Delivery{Files: map[string]string{"app.py": "x"}, Verify: "checks"}
	for _, stage := range []WorkerStage{
		{Kind: StageFailed, Code: "E", Options: []string{"a"}},
		{Kind: StageFailed, Code: "E", Outcomes: map[string]Delivery{"a": delivery}},
	} {
		if err := (WorkerScript{Stages: []WorkerStage{stage}}).Validate(); err == nil {
			t.Fatalf("failed stage with extra fields accepted: %+v", stage)
		}
	}
}
