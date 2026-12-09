package api

import (
	"slices"
	"testing"
)

func TestCodeScanStatusActiveOnlyBeforeSettlement(t *testing.T) {
	for _, status := range AllCodeScanStatuses() {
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
