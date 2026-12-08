package worker

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// resultStatusInputs enumerates both worker vocabularies plus an empty and an
// unrecognized value.
func resultStatusInputs() []string {
	seen := map[string]bool{}
	var out []string
	add := func(value string) {
		if !seen[value] {
			seen[value] = true
			out = append(out, value)
		}
	}
	for _, status := range api.AllWorkerStatusValues() {
		add(string(status))
	}
	for _, status := range api.AllWorkerSummaryStatusValues() {
		add(string(status))
	}
	add("")
	add("unrecognized")
	return out
}

func TestCompleteSettlesOnlyADeclaredResultStatus(t *testing.T) {
	for _, status := range resultStatusInputs() {
		for _, summary := range []string{"", "The worker wrote text."} {
			t.Run(status+"/"+summary, func(t *testing.T) {
				project := testdbseed.DefaultProjectID
				queue := newTestQueue(t, 1, project, "parent")
				id, err := queue.EnqueueWithProjectID(t.Context(), project, api.WorkerTask{
					ParentSessionID: "parent", ProjectID: project, AgentType: "implementer",
					Prompt: "work", Brief: "work", ExecutionTarget: api.ExecutionTargetLocal,
				})
				testutil.FailErr(t, "enqueue", err)
				claimed, err := queue.ClaimNext(t.Context(), ClaimRequest{ProjectID: project, ClaimedBy: "poller"})
				testutil.FailErr(t, "claim", err)
				if claimed == nil || claimed.ID != id {
					t.Fatalf("claimed %+v, want %s", claimed, id)
				}
				changes := &api.WorkerChangeReport{ChangedPaths: []string{"kept.txt"}}
				sent := api.WorkerResult{
					Status: status, Summary: summary, ChangeReport: changes,
					CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete", Brief: summary},
				}
				committed, err := queue.Complete(t.Context(), claimed, sent)
				declared, ok := api.ParseWorkerSummaryStatus(status)
				if ok && declared == api.WorkerSummaryStatusNeedsDecision {
					// Suspension needs a pending decision; without one the claim stays held.
					if err == nil || committed {
						t.Fatalf("suspension without a decision committed=%v err=%v", committed, err)
					}
					return
				}
				testutil.FailErr(t, "complete", err)
				if !committed {
					t.Fatal("completion did not commit")
				}
				job, found := queue.Get(id)
				if !found || job.Status != api.WorkerStatusComplete || job.Result == nil {
					t.Fatalf("settled job = %+v", job)
				}
				got := *job.Result
				if ok {
					if got.Status != status || got.HintCode != "" || got.Summary != summary || got.CompletionReport == nil {
						t.Fatalf("declared %q stored %+v", status, got)
					}
					return
				}
				if got.Status != string(api.WorkerSummaryStatusFailed) || got.HintCode != WorkerResultStatusMissingCode {
					t.Fatalf("undeclared %q stored status %q code %q", status, got.Status, got.HintCode)
				}
				if got.Summary != "" || got.CompletionReport != nil || got.ChangeReport == nil || len(got.ChangeReport.ChangedPaths) != 1 {
					t.Fatalf("undeclared %q kept %+v", status, got)
				}
			})
		}
	}
}
