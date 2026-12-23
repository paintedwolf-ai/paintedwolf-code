package toolexecution_test

import (
	"context"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/tools"
)

type stageDecision struct {
	tool, entry, bound string
	catalogOwn         bool
	category, subject  string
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
		decision.catalogOwn = hitl.CatalogOperationFor(eval.NativeOperation) != nil
	}
	decision.category, decision.subject = eval.ApprovalCategory, eval.ApprovalSubject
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
	checked, decided, entryDecisions := 0, 0, -1
	for _, spec := range catalog.Commands {
		resolved, err := commandprogram.ResolveNativeOperations(t.Context(), spec.Name)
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
		// A call refused before it runs, such as a bare cd, decides nothing
		// for its stage.
		if _, err := executor.Invoke(t.Context(), "command", map[string]any{"command": spec.Name}, tc); err != nil {
			continue
		}
		checked++
		policy.mu.Lock()
		all := append([]stageDecision(nil), policy.decisions...)
		policy.mu.Unlock()
		entryCount := 0
		for _, decision := range all {
			switch {
			case decision.tool == "command" && decision.bound == "":
				entryCount++
			case decision.entry != "command" || decision.tool != want || decision.bound != want:
				t.Fatalf("%q stage decided as %+v, want %q bound to %q", spec.Name, decision, want, want)
			default:
				decided++
			}
		}
		if entryDecisions >= 0 && entryCount != entryDecisions {
			t.Fatalf("%q made %d decisions under the entry, other programs %d", spec.Name, entryCount, entryDecisions)
		}
		entryDecisions = entryCount
	}
	if checked == 0 || decided == 0 {
		t.Fatalf("%d reached stages ran, %d decided before the run", checked, decided)
	}
}

// A stage running as its catalog command's own execution is decided without
// the declared approval identity of a registered tool that shares its name:
// with every manifest tool registered, each such stage still carries none.
func TestCatalogStagesNeverTakeARegisteredToolsIdentity(t *testing.T) {
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	testutil.FailErr(t, "read catalog", err)
	manifest, err := nativemanifest.Load()
	testutil.FailErr(t, "native tool manifest", err)
	registry := catalogOperationRegistry(t, "command")
	noop := func(context.Context, map[string]any, tools.ToolContext) (string, error) { return "done", nil }
	testutil.FailErr(t, "register command", registry.Register("command", noop))
	registered := map[string]bool{"command": true}
	for _, name := range manifest.AllTools() {
		if registered[name] || toolcontract.IsCommandOperation(name) {
			continue
		}
		if _, ok := toolcontract.Lookup(name); !ok {
			continue
		}
		registered[name] = true
		meta := tools.ToolMeta{Name: name, Description: name + " tool", ArgsSchema: map[string]any{"type": "object"}, ApprovalCategory: "tool", ApprovalSubject: "registered:" + name}
		testutil.FailErr(t, "register "+name, registry.RegisterDerived(meta, noop))
	}
	policy := &stageRecordingPolicy{}
	executor := toolexecution.NewExecutor(policy, registry, "implement")
	executor.Approvals.SetCheckpointManager(t.Context(), &asyncHITL{requested: make(chan struct{}, 1)}, &countingApprovalGate{})
	root := t.TempDir()
	catalogStages, shared := 0, 0
	for _, spec := range catalog.Commands {
		policy.mu.Lock()
		policy.decisions = nil
		policy.mu.Unlock()
		tc := tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: "task", ToolCallID: "call", Agent: "implement"},
			Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: root, IsPrimary: true}}, ActiveRootID: "root"},
		}
		if _, err := executor.Invoke(t.Context(), "command", map[string]any{"command": spec.Name}, tc); err != nil {
			continue
		}
		policy.mu.Lock()
		all := append([]stageDecision(nil), policy.decisions...)
		policy.mu.Unlock()
		for _, decision := range all {
			if !decision.catalogOwn {
				continue
			}
			catalogStages++
			if registered[decision.tool] {
				shared++
			}
			if decision.category != "" || decision.subject != "" {
				t.Errorf("%q stage decided with registered identity %q/%q", spec.Name, decision.category, decision.subject)
			}
		}
	}
	if catalogStages == 0 || shared == 0 {
		t.Fatalf("%d catalog stages decided, %d sharing a registered tool's name", catalogStages, shared)
	}
}
