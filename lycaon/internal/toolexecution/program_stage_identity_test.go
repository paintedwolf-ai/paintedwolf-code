package toolexecution_test

import (
	"context"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/tools"
)

type stageDecision struct {
	tool, entry, bound string
}

// stageRecordingPolicy allows every call and records who each decision was
// made for.
type stageRecordingPolicy struct {
	mu        sync.Mutex
	decisions []stageDecision
}

func (p *stageRecordingPolicy) Evaluate(_ context.Context, eval platform.PolicyContext) (*platform.PolicyDecision, error) {
	decision := stageDecision{tool: eval.ToolName, entry: eval.EntryTool}
	if eval.NativeOperation != nil {
		decision.bound = eval.NativeOperation.Definition().Facts().Identity
	}
	p.mu.Lock()
	p.decisions = append(p.decisions, decision)
	p.mu.Unlock()
	return &platform.PolicyDecision{Allowed: true}, nil
}

// Every catalog command a program reaches is decided before the run under the
// identity the registry's program stage table gives it, bound to that same
// operation, and never under the entry's identity; with no table nothing
// dispatches stages, and the entry decides each one.
func TestPreRunStageDecisionsFollowTheRegistryStageTable(t *testing.T) {
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	testutil.FailErr(t, "read catalog", err)
	type reached struct {
		line    string
		command string
	}
	var lines []reached
	for _, spec := range catalog.Commands {
		resolved, err := commandprogram.ResolveNativeOperations(t.Context(), spec.Name)
		if err != nil || len(resolved.Operations) != 1 {
			continue
		}
		lines = append(lines, reached{line: spec.Name, command: resolved.Operations[0].Command})
	}
	if len(lines) == 0 {
		t.Fatal("no catalog command resolves as a reached stage")
	}

	for _, dispatched := range []bool{true, false} {
		checked, decided, entryDecisions := 0, 0, -1
		registry := tools.NewDefaultRegistry()
		if dispatched {
			registry = catalogOperationRegistry(t, "command")
		}
		testutil.FailErr(t, "register command", registry.Register("command", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
			return "done", nil
		}))
		policy := &stageRecordingPolicy{}
		executor := toolexecution.NewExecutor(policy, registry, "implement")
		executor.Approvals.SetCheckpointManager(t.Context(), &asyncHITL{requested: make(chan struct{}, 1)}, &countingApprovalGate{})
		root := t.TempDir()
		for _, stage := range lines {
			policy.mu.Lock()
			policy.decisions = nil
			policy.mu.Unlock()
			tc := tools.ToolContext{
				Identity: tools.InvocationIdentity{SessionID: "task", ToolCallID: "call", Agent: "implement"},
				Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: root, IsPrimary: true}}, ActiveRootID: "root"},
			}
			// A call refused before it runs, such as a bare cd, decides nothing
			// for its stage.
			if _, err := executor.Invoke(t.Context(), "command", map[string]any{"command": stage.line}, tc); err != nil {
				continue
			}
			checked++
			want, ok := registry.ProgramStage(stage.command)
			if ok != dispatched {
				t.Fatalf("dispatched=%v %q: registry reports dispatched=%v", dispatched, stage.line, ok)
			}
			var stageDecisions []stageDecision
			policy.mu.Lock()
			for _, decision := range policy.decisions {
				if decision.entry == "command" {
					stageDecisions = append(stageDecisions, decision)
				}
			}
			all := append([]stageDecision(nil), policy.decisions...)
			policy.mu.Unlock()
			if !dispatched {
				for _, decision := range all {
					if decision.tool != "command" || decision.bound != "" {
						t.Fatalf("%q with no stage table was decided as %+v, want the entry", stage.line, decision)
					}
				}
				continue
			}
			// The entry's own decisions do not depend on the stages it reaches.
			entryCount := 0
			for _, decision := range all {
				if decision.tool == "command" && decision.bound == "" {
					entryCount++
				}
			}
			if entryDecisions >= 0 && entryCount != entryDecisions {
				t.Fatalf("%q made %d decisions under the entry, other programs %d", stage.line, entryCount, entryDecisions)
			}
			entryDecisions = entryCount
			for _, decision := range all {
				if decision.tool != "command" && decision.entry != "command" {
					t.Fatalf("%q stage decided unbound as %+v, want it bound to %q or left to the run", stage.line, decision, want)
				}
			}
			for _, decision := range stageDecisions {
				if decision.tool != want || decision.bound != want {
					t.Fatalf("%q stage decided as %+v, want %q bound to %q", stage.line, decision, want, want)
				}
			}
			decided += len(stageDecisions)
		}
		if checked == 0 || dispatched && decided == 0 {
			t.Fatalf("dispatched=%v: %d reached stages ran, %d decided before the run", dispatched, checked, decided)
		}
	}
}
