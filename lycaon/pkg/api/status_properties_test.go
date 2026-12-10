package api

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil/enumvalues"
)

func TestCodeScanStatusActiveOnlyBeforeSettlement(t *testing.T) {
	statuses, err := enumvalues.Of[CodeScanStatus]()
	if err != nil {
		t.Fatal(err)
	}
	for _, status := range statuses {
		want := status == CodeScanStatusPending || status == CodeScanStatusRunning
		if status.Active() != want {
			t.Errorf("%q active=%v", status, status.Active())
		}
	}
	if CodeScanStatus("undeclared").Active() {
		t.Fatal("an undeclared scan status must not hold the host awake")
	}
}

func TestApprovalSubjectKindsAreDistinct(t *testing.T) {
	kinds := AllApprovalSubjectKinds()
	sorted := slices.Clone(kinds)
	slices.Sort(sorted)
	if len(slices.Compact(sorted)) != len(kinds) {
		t.Fatalf("approval subject kinds repeat: %v", kinds)
	}
}

func TestWorkerLegOutcomesCoverEveryTerminalLegStatus(t *testing.T) {
	outcomes := WorkerLegOutcomes()
	for _, status := range AllWorkerStatusValues() {
		if !status.IsTerminal() {
			continue
		}
		task := WorkerTask{Status: status}
		if status == WorkerStatusComplete {
			for _, leg := range AllCompletionLegStatusValues() {
				task.Result = &WorkerResult{CompletionReport: &WorkerCompletionReport{LegStatus: leg}}
				if got := WorkerTaskLegStatus(task); !slices.Contains(outcomes, got) {
					t.Errorf("leg status %q is not a declared outcome", got)
				}
			}
			task.Result = nil
		}
		if got := WorkerTaskLegStatus(task); !slices.Contains(outcomes, got) {
			t.Errorf("leg status %q is not a declared outcome", got)
		}
	}
}

func TestCommandProgramStateIsEitherActiveOrTerminal(t *testing.T) {
	for _, state := range AllCommandProgramStateValues() {
		if state.IsActive() == state.IsTerminal() {
			t.Errorf("%q active=%v terminal=%v", state, state.IsActive(), state.IsTerminal())
		}
	}
	if undeclared := CommandProgramState("undeclared"); undeclared.IsActive() || undeclared.IsTerminal() {
		t.Fatal("an undeclared program state must belong to no group")
	}
}

func TestWorkerOutputStateIsDeclaredForEveryWorkerAndResultStatus(t *testing.T) {
	statuses := append(AllWorkerStatusValues(), WorkerStatus("undeclared"))
	results := []string{"", "undeclared"}
	for _, status := range AllWorkerSummaryStatusValues() {
		results = append(results, string(status))
	}
	for _, status := range statuses {
		for _, result := range results {
			task := &WorkerTask{Status: status, Result: &WorkerResult{Status: result}}
			state := WorkerOutputState(task)
			if !slices.Contains(AllWorkerDependencyStateValues(), state) {
				t.Fatalf("status %q, result %q: undeclared output state %q", status, result, state)
			}
			if state == WorkerDependencyStateReady && !WorkerSummaryStatus(result).IsSucceeded() {
				t.Fatalf("status %q, result %q: ready without a succeeded result", status, result)
			}
			if !slices.Contains(AllWorkerStatusValues(), status) && state != WorkerDependencyStateBlocked {
				t.Fatalf("undeclared worker status %q reads as %q", status, state)
			}
		}
	}
}
