package worker

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type assignmentHistoryRunner struct {
	fakePromptRunner
	messages []api.Message
	err      error
	childID  string
	jobID    string
}

func (r *assignmentHistoryRunner) GetWorkerJobMessages(ctx context.Context, childID, jobID string) ([]api.Message, error) {
	r.childID, r.jobID = childID, jobID
	if r.err != nil {
		return nil, r.err
	}
	reports, err := r.fakePromptRunner.GetWorkerJobMessages(ctx, childID, jobID)
	return append(append([]api.Message(nil), r.messages...), reports...), err
}

func TestExecuteRetrySendsTheAssignmentUnlessItsRowIsDeclared(t *testing.T) {
	const prompt = "assignment rendered on retry"
	for _, kind := range append([]api.MessageKind{""}, api.AllMessageKindValues()...) {
		for _, attempt := range []int{1, 2} {
			runner := &assignmentHistoryRunner{messages: []api.Message{
				{ID: "row", Role: api.MessageRoleUser, Kind: kind, WorkerID: "job-1", Content: "earlier row"},
				{ID: "tool-result", Role: api.MessageRoleTool, WorkerID: "job-1", Content: "done"},
			}}
			exec := newTestWorkerExecutor(t, runner)
			_, err := exec.Execute(t.Context(), api.WorkerTask{
				ID: "job-1", ParentSessionID: "parent-1", ChildSessionID: "child-1",
				Prompt: prompt, Brief: "fixture", AgentType: "implementer", WorkerExecutionState: api.WorkerExecutionState{Attempt: attempt},
			}, WorkerRunContext{ProjectDir: "/p"})
			testutil.FailErr(t, "execute worker retry", err)
			if runner.childID != "child-1" || runner.jobID != "job-1" {
				t.Fatalf("assignment history scope = %q/%q", runner.childID, runner.jobID)
			}
			if len(runner.spawnCalls) != 0 || len(runner.promptCalls) != 1 {
				t.Fatalf("kind %q attempt %d: spawns=%v prompts=%+v", kind, attempt, runner.spawnCalls, runner.promptCalls)
			}
			sent := runner.promptCalls[0].text != ""
			if want := kind != api.MessageKindWorkerAssignment; sent != want {
				t.Errorf("kind %q attempt %d: assignment sent %v, want %v", kind, attempt, sent, want)
			}
		}
	}
}

func TestExecuteAssignmentHistoryFailureStopsPrompt(t *testing.T) {
	failure := errors.New("transcript unavailable")
	runner := &assignmentHistoryRunner{err: failure}
	exec := newTestWorkerExecutor(t, runner)
	_, err := exec.Execute(t.Context(), api.WorkerTask{
		ID: "job-1", ParentSessionID: "parent-1", ChildSessionID: "child-1",
		Prompt: "assignment", Brief: "fixture", AgentType: "implementer",
	}, WorkerRunContext{ProjectDir: "/p"})
	if !errors.Is(err, failure) || len(runner.promptCalls) != 0 {
		t.Fatalf("history failure: err=%v prompts=%+v", err, runner.promptCalls)
	}
}

// A job is claimed again when the host ended before it settled. Its accepted
// report is the result: the model gets no further turn. Another job's report,
// or one that was refused, delivers nothing for this job.
func TestExecuteSettlesAReclaimedJobFromItsAcceptedReport(t *testing.T) {
	statuses := map[api.CompletionLegStatus]api.WorkerSummaryStatus{
		api.CompletionLegStatusComplete: api.WorkerSummaryStatusComplete,
		api.CompletionLegStatusPartial:  api.WorkerSummaryStatusPartial,
		api.CompletionLegStatusBlocked:  api.WorkerSummaryStatusPartial,
	}
	for leg, want := range statuses {
		for _, reporter := range []string{"job-1", "earlier-job"} {
			for _, outcome := range api.AllToolResultOutcomeValues() {
				runner := &outcomeRunner{msgs: []api.Message{
					{ID: "assignment", Role: api.MessageRoleUser, Kind: api.MessageKindWorkerAssignment, WorkerID: "job-1", Content: "inspect"},
					{ID: "report", Role: api.MessageRoleTool, WorkerID: "job-1", ToolResult: &api.ToolResult{
						Tool: "complete_leg", Outcome: outcome,
						WorkerReport: &api.WorkerReportAcceptance{
							WorkerID: reporter, Report: &api.WorkerCompletionReport{LegStatus: leg, Brief: "delivered before the restart"},
							Grounding: &api.CitationGrounding{Traced: true},
						},
					}},
				}}
				result, err := newTestWorkerExecutor(t, runner).Execute(t.Context(), api.WorkerTask{
					ID: "job-1", ParentSessionID: "parent-1", ChildSessionID: "child-1",
					Prompt: "inspect", Brief: "fixture", AgentType: "path-explorer", WorkerExecutionState: api.WorkerExecutionState{Attempt: 2},
				}, WorkerRunContext{ProjectDir: t.TempDir()})
				testutil.FailErr(t, "execute reclaimed job", err)
				delivered := reporter == "job-1" && outcome == api.ToolResultOutcomeCompleted
				if got := len(runner.promptCalls) == 0; got != delivered {
					t.Fatalf("%s report of %s, outcome %s: prompts=%+v", leg, reporter, outcome, runner.promptCalls)
				}
				if delivered && (result.Status != string(want) || result.CompletionReport == nil || result.CompletionReport.Brief != "delivered before the restart") {
					t.Fatalf("%s report settled as %+v", leg, result)
				}
			}
		}
	}
}
