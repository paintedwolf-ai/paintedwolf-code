package surface

import (
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

// Which worker finished comes from the worker records; the transcript only
// says where its result was reported.
func TestFinishedWorkerSinceReadsTheRecords(t *testing.T) {
	report := func(jobID string) api.Message {
		return api.Message{Role: api.MessageRoleAssistant, WorkerSummary: &api.WorkerSummaryMeta{
			WorkerID: jobID, AgentType: "implementer", Status: api.WorkerSummaryStatusComplete,
		}}
	}
	history := []api.Message{report("earlier"), {Role: api.MessageRoleUser, Content: "go on"}, report("part"), report("last")}
	earlier := FinishedWorkerJob{JobID: "earlier", AgentType: "path-explorer"}
	last := FinishedWorkerJob{JobID: "last", AgentType: "repo-researcher"}
	for _, tc := range []struct {
		name     string
		since    int
		finished []FinishedWorkerJob
		want     FinishedWorkerJob
	}{
		{"none finished", 0, nil, FinishedWorkerJob{}},
		{"finished before the request", 1, []FinishedWorkerJob{earlier}, FinishedWorkerJob{}},
		{"finished at any time", 0, []FinishedWorkerJob{earlier}, earlier},
		{"newest report", 0, []FinishedWorkerJob{earlier, last}, last},
		{"finished and not reported", 0, []FinishedWorkerJob{{JobID: "unreported"}}, FinishedWorkerJob{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := finishedWorkerSince(history, tc.since, tc.finished)
			if got != tc.want || ok != (tc.want != FinishedWorkerJob{}) {
				t.Fatalf("finished = %+v, %v; want %+v", got, ok, tc.want)
			}
		})
	}
}
