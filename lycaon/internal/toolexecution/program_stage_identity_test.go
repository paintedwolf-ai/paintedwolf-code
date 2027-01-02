package toolexecution_test

import (
	"context"
	"slices"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram/programtext"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolrejection"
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
// identity it runs as, its catalog stage tool when the registry offers it and
// otherwise the command itself, bound to that operation; the entry's own
// decisions do not depend on the stages it reaches.
func TestPreRunStageDecisionsFollowTheStageIdentity(t *testing.T) {
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	testutil.FailErr(t, "read catalog", err)
	registry := catalogOperationRegistry(t, "command")
	testutil.FailErr(t, "register command", registry.Register("command", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
		return "done", nil
	}))
	policy := &stageRecordingPolicy{}
	executor := toolexecution.NewExecutor(policy, registry, "implement")
	executor.Approvals.SetCheckpointManager(t.Context(), &asyncHITL{requested: make(chan struct{}, 1)}, &countingApprovalGate{})
	root := t.TempDir()
	checked, decided, umbrellas, entryDecisions := 0, 0, 0, -1
	checkedNames := map[string]bool{}
	for _, spec := range catalog.Commands {
		resolved, err := programtext.ResolveNativeOperations(t.Context(), spec.Name)
		if err != nil || len(resolved.Operations) != 1 {
			continue
		}
		op := resolved.Operations[0]
		want := registry.ProgramStageTool(op.Tool, op.Command)
		policy.mu.Lock()
		policy.decisions = nil
		policy.mu.Unlock()
		tc := tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: "task", ToolCallID: "call", Agent: "implement"},
			Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: root, IsPrimary: true}}, ActiveRootID: "root"},
		}
		// Only a typed pre-run rejection (such as bare cd) may skip stage execution;
		// unexpected errors fail the test.
		if _, err := executor.Invoke(t.Context(), "command", map[string]any{"command": spec.Name}, tc); err != nil {
			if toolrejection.AsToolReject(err) == nil {
				t.Fatalf("%q failed with non-rejection error: %v", spec.Name, err)
			}
			continue
		}
		checked++
		checkedNames[spec.Name] = true
		policy.mu.Lock()
		all := append([]stageDecision(nil), policy.decisions...)
		policy.mu.Unlock()
		entryCount, stageDecided := 0, 0
		for _, decision := range all {
			switch {
			case decision.tool == "command" && decision.bound == "":
				entryCount++
			case decision.entry != "command" || decision.tool != want || decision.bound != want:
				t.Fatalf("%q stage decided as %+v, want %q bound to %q", spec.Name, decision, want, want)
			default:
				stageDecided++
				decided++
			}
		}
		// Git and xargs take their effects from the command they reach, so that
		// command is decided when it is reached.
		if len(spec.Effects) > 0 && slices.Contains(spec.Effects[0].Requires, "bound-child-effect-set") {
			if stageDecided != 0 {
				t.Fatalf("%q was decided before the command it reaches: %+v", spec.Name, all)
			}
			umbrellas++
		} else if stageDecided == 0 {
			t.Fatalf("%q ran without any pre-run stage decision (decisions=%+v)", spec.Name, all)
		}
		if entryDecisions >= 0 && entryCount != entryDecisions {
			t.Fatalf("%q made %d decisions under the entry, other programs %d", spec.Name, entryCount, entryDecisions)
		}
		entryDecisions = entryCount
	}
	if checked == 0 || decided < checked-umbrellas {
		t.Fatalf("%d reached stages ran, %d decided before the run", checked, decided)
	}
	for _, mustCheck := range []string{"ls", "pwd"} {
		if !checkedNames[mustCheck] {
			t.Fatalf("expected runnable stage %q was not checked", mustCheck)
		}
	}
}
