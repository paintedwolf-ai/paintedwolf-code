package api_test

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/enumvalues"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestCodeScanStatusActiveOnlyBeforeSettlement(t *testing.T) {
	statuses, err := enumvalues.Of[api.CodeScanStatus]()
	testutil.FailErr(t, "enumerate CodeScanStatus", err)
	for _, status := range statuses {
		want := status == api.CodeScanStatusPending || status == api.CodeScanStatusRunning
		if status.IsActive() != want {
			t.Errorf("%q active=%v", status, status.IsActive())
		}
	}
	if api.CodeScanStatus("undeclared").IsActive() {
		t.Fatal("an undeclared scan status must not hold the host awake")
	}
}

func TestApprovalSubjectKindsAreDistinct(t *testing.T) {
	kinds := api.AllApprovalSubjectKinds()
	sorted := slices.Clone(kinds)
	slices.Sort(sorted)
	if len(slices.Compact(sorted)) != len(kinds) {
		t.Fatalf("approval subject kinds repeat: %v", kinds)
	}
}

func TestWorkerLegOutcomesCoverEveryTerminalLegStatus(t *testing.T) {
	outcomes := api.WorkerLegOutcomes()
	for _, status := range api.AllWorkerStatusValues() {
		if !status.IsTerminal() {
			continue
		}
		task := api.WorkerTask{Status: status}
		if status == api.WorkerStatusComplete {
			for _, leg := range api.AllCompletionLegStatusValues() {
				task.Result = &api.WorkerResult{CompletionReport: &api.WorkerCompletionReport{LegStatus: leg}}
				if got := api.WorkerTaskLegStatus(task); !slices.Contains(outcomes, got) {
					t.Errorf("leg status %q is not a declared outcome", got)
				}
			}
			task.Result = nil
		}
		if got := api.WorkerTaskLegStatus(task); !slices.Contains(outcomes, got) {
			t.Errorf("leg status %q is not a declared outcome", got)
		}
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
