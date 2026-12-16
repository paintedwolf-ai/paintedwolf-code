package api_test

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

func TestApprovalSubjectKindsAreDistinct(t *testing.T) {
	kinds := api.AllApprovalSubjectKinds()
	sorted := slices.Clone(kinds)
	slices.Sort(sorted)
	if len(slices.Compact(sorted)) != len(kinds) {
		t.Fatalf("approval subject kinds repeat: %v", kinds)
	}
}

func TestCommandProgramStateIsEitherActiveOrTerminal(t *testing.T) {
	for _, state := range api.AllCommandProgramStateValues() {
		if state.IsActive() == state.IsTerminal() {
			t.Errorf("%q active=%v terminal=%v", state, state.IsActive(), state.IsTerminal())
		}
	}
	if undeclared := api.CommandProgramState("undeclared"); undeclared.IsActive() || undeclared.IsTerminal() {
		t.Fatal("an undeclared program state must belong to no group")
	}
}

func TestWorkerOutputStateIsDeclaredForEveryWorkerAndResultStatus(t *testing.T) {
	statuses := append(api.AllWorkerStatusValues(), api.WorkerStatus("undeclared"))
	results := []string{"", "undeclared"}
	for _, status := range api.AllWorkerSummaryStatusValues() {
		results = append(results, string(status))
	}
	for _, status := range statuses {
		for _, result := range results {
			task := &api.WorkerTask{Status: status, Result: &api.WorkerResult{Status: result}}
			state := api.WorkerOutputState(task)
			if !slices.Contains(api.AllWorkerDependencyStateValues(), state) {
				t.Fatalf("status %q, result %q: undeclared output state %q", status, result, state)
			}
			if state == api.WorkerDependencyStateReady && !api.WorkerSummaryStatus(result).IsSucceeded() {
				t.Fatalf("status %q, result %q: ready without a succeeded result", status, result)
			}
			if !slices.Contains(api.AllWorkerStatusValues(), status) && state != api.WorkerDependencyStateBlocked {
				t.Fatalf("undeclared worker status %q reads as %q", status, state)
			}
		}
	}
}
