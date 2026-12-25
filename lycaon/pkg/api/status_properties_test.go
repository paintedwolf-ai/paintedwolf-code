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

func TestWriteDependenciesFollowMergeAvailability(t *testing.T) {
	seen := make(map[api.WorkerDependencyState]bool)
	for _, result := range api.AllWorkerSummaryStatusValues() {
		if !result.IsSucceeded() {
			continue
		}
		task := &api.WorkerTask{
			Status: api.WorkerStatusComplete,
			Result: &api.WorkerResult{Status: string(result)},
			Scope:  &api.TaskScope{Mode: api.TaskScopeModeWrite},
		}
		for _, merge := range api.AllWorkerMergeStatusValues() {
			task.MergeStatus = merge
			state := api.WorkerOutputState(task)
			seen[state] = true
			if (state == api.WorkerDependencyStateBlocked) != merge.IsUnlanded() ||
				(state == api.WorkerDependencyStateWaiting) != merge.IsInFlight() ||
				(state == api.WorkerDependencyStateReady) != api.WorkerOutputReady(task) {
				t.Fatalf("result %q, merge %q: dependency %q", result, merge, state)
			}
		}
	}
	for _, state := range api.AllWorkerDependencyStateValues() {
		if state == api.WorkerDependencyStateUnreadable {
			continue
		}
		if !seen[state] {
			t.Errorf("no completed write exercised dependency %q", state)
		}
	}
}

func TestWorkerDispatchDefaultsOnlyApplyToOmissions(t *testing.T) {
	t.Parallel()
	for _, target := range api.AllExecutionTargetValues() {
		if got, err := api.ResolveExecutionTarget(target); err != nil || got != target {
			t.Errorf("execution target %q became %q: %v", target, got, err)
		}
	}
	if got, err := api.ResolveExecutionTarget(""); err != nil || got != api.ExecutionTargetLocal {
		t.Errorf("omitted execution target became %q: %v", got, err)
	}
	for _, mode := range api.AllTaskScopeModeValues() {
		got, err := api.TaskScopeFromArgs(map[string]any{"scope": map[string]any{"mode": string(mode)}})
		if err != nil || got.Mode != mode {
			t.Errorf("task mode %q became %q: %v", mode, got.Mode, err)
		}
	}
	for _, args := range []map[string]any{nil, {"scope": map[string]any{}}} {
		if got, err := api.TaskScopeFromArgs(args); err != nil || got.Mode != api.TaskScopeModeRead {
			t.Errorf("omitted task scope became %q: %v", got.Mode, err)
		}
	}
	for _, raw := range []string{"future", "remote-unknown"} {
		if got, err := api.ResolveExecutionTarget(api.ExecutionTarget(raw)); err == nil || got != "" {
			t.Errorf("unknown target %q routed to %q: %v", raw, got, err)
		}
		if _, err := api.TaskScopeFromArgs(map[string]any{"scope": map[string]any{"mode": raw}}); err == nil {
			t.Errorf("unknown scope %q accepted", raw)
		}
	}
}
