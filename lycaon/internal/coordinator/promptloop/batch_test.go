package promptloop

import (
	"context"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/documentcore"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestToolContextForCallPreservesCompiledSurface(t *testing.T) {
	loop := NewPromptLoop(PromptLoopDeps{
		Context: ContextDeps{
			RefreshToolContext: func(context.Context, *api.Session, inject.Machine) (tools.ToolContext, error) {
				return tools.ToolContext{Identity: tools.InvocationIdentity{Agent: "coordinator"}}, nil
			},
		},
	})
	base := tools.ToolContext{Source: tools.InvocationSource{EditorReadBases: tools.NewAgentReadBases(map[string]documentcore.ReadBasis{"document": {Revision: 7, Whole: true}})}, Turn: tools.InvocationTurn{TurnSurfaceID: toolcontract.SurfaceImplementInvestigate,
		TurnToolPlan:         toolsurface.Compile([]string{"read"}, []string{"write", "verify"}),
		TurnOfferedToolNames: []string{"read"},
		TurnWritePinRootID:   "root-2",
		TurnWritePinGlobs:    []string{"src/**", "README.md"}},
	}
	got, err := loop.Batch.toolContextForCall(t.Context(), &api.Session{}, base, inject.Machine{})
	testutil.FailErr(t, "toolContextForCall", err)
	if got.Source.EditorReadBases != base.Source.EditorReadBases || got.Turn.TurnSurfaceID != base.Turn.TurnSurfaceID ||
		!slices.Equal(got.Turn.TurnToolPlan.ImmediateNames(), base.Turn.TurnToolPlan.ImmediateNames()) ||
		!slices.Equal(got.Turn.TurnToolPlan.DeferredNames(), base.Turn.TurnToolPlan.DeferredNames()) ||
		!slices.Equal(got.Turn.TurnOfferedToolNames, base.Turn.TurnOfferedToolNames) ||
		got.Turn.TurnWritePinRootID != base.Turn.TurnWritePinRootID ||
		!slices.Equal(got.Turn.TurnWritePinGlobs, base.Turn.TurnWritePinGlobs) {
		t.Fatalf("refreshed surface = %+v, want compile from %+v", got, base)
	}
	got.Turn.TurnWritePinGlobs[0] = "mutated"
	got.Turn.TurnOfferedToolNames[0] = "mutated"
	if !base.Turn.TurnToolPlan.Immediate("read") || !base.Turn.TurnToolPlan.Deferred("write") || base.Turn.TurnWritePinGlobs[0] != "src/**" {
		t.Fatal("refreshed turn slices alias the base context")
	}
	if base.Turn.TurnOfferedToolNames[0] != "read" {
		t.Fatal("refreshed offers alias the base context")
	}
}

func TestReorderToolBatchExecutionUsesCatalogOrder(t *testing.T) {
	reg := batchTestRegistry(t, "read")
	testutil.FailErr(t, "register late", reg.RegisterDefinition(tools.Definition{
		Meta:     tools.ToolMeta{Name: "late_tool", ArgsSchema: map[string]any{"type": "object"}},
		Contract: toolcontract.Contract{Owner: "test", Order: toolcontract.TurnOrderLate, Batch: toolcontract.BatchSameTool, BatchConcurrencyLimit: 4},
		Handler:  func(context.Context, map[string]any, tools.ToolContext) (string, error) { return "", nil },
	}))
	calls := []api.ToolCall{
		{Name: "late_tool", Args: map[string]any{"path": "a.go"}},
		{Name: "read", Args: map[string]any{"path": "b.go"}},
		{Name: "late_tool", Args: map[string]any{"path": "c.go"}},
	}
	got := reorderToolBatchExecution(reg, calls)
	want := []string{"read", "late_tool", "late_tool"}
	if len(got) != len(want) {
		t.Fatalf("len = %d want %d", len(got), len(want))
	}
	for i, name := range want {
		if got[i].Name != name {
			t.Fatalf("got[%d] = %q want %q", i, got[i].Name, name)
		}
	}
}

func TestReorderToolBatchExecution_lateBeforeWait(t *testing.T) {
	reg := batchTestRegistry(t, "wait", "read")
	testutil.FailErr(t, "register late", reg.RegisterDefinition(tools.Definition{
		Meta:     tools.ToolMeta{Name: "late_tool", ArgsSchema: map[string]any{"type": "object"}},
		Contract: toolcontract.Contract{Owner: "test", Order: toolcontract.TurnOrderLate, Batch: toolcontract.BatchSameTool, BatchConcurrencyLimit: 4},
		Handler:  func(context.Context, map[string]any, tools.ToolContext) (string, error) { return "", nil },
	}))
	calls := []api.ToolCall{
		{Name: "wait", Args: map[string]any{"timeout_ms": 60_000}},
		{Name: "late_tool", Args: map[string]any{"path": "a.go"}},
		{Name: "read", Args: map[string]any{"path": "b.go"}},
	}
	got := reorderToolBatchExecution(reg, calls)
	want := []string{"read", "late_tool", "wait"}
	for i, name := range want {
		if got[i].Name != name {
			t.Fatalf("got[%d] = %q want %q (full=%v)", i, got[i].Name, name, toolCallNames(got))
		}
	}
}

func TestPartitionToolBatchRuns_sameToolIsolatedFromReads(t *testing.T) {
	reg := batchTestRegistry(t, "read", "grep")
	testutil.FailErr(t, "register same_only", reg.RegisterDefinition(tools.Definition{
		Meta:     tools.ToolMeta{Name: "same_only", ArgsSchema: map[string]any{"type": "object"}},
		Contract: toolcontract.Contract{Owner: "test", Batch: toolcontract.BatchSameTool, BatchConcurrencyLimit: 4},
		Handler:  func(context.Context, map[string]any, tools.ToolContext) (string, error) { return "", nil },
	}))
	calls := []api.ToolCall{
		{Name: "read", Args: map[string]any{"path": "a.go"}},
		{Name: "grep", Args: map[string]any{"pattern": "foo"}},
		{Name: "same_only", Args: map[string]any{"path": "pkg/"}},
		{Name: "same_only", Args: map[string]any{"path": "README.md"}},
	}
	runs := partitionToolBatchRuns(reg, calls)
	if len(runs) != 2 {
		t.Fatalf("runs = %d want 2 (%v)", len(runs), runs)
	}
	if !slices.Equal(toolCallNames(runs[0]), []string{"read", "grep"}) {
		t.Fatalf("run0 = %v want [read grep]", toolCallNames(runs[0]))
	}
	if !slices.Equal(toolCallNames(runs[1]), []string{"same_only", "same_only"}) {
		t.Fatalf("run1 = %v want [same_only same_only]", toolCallNames(runs[1]))
	}
}

func TestConcurrentRunLimit_readGrepUncapped(t *testing.T) {
	reg := batchTestRegistry(t, "read", "grep")
	if got := concurrentRunLimit(reg, []api.ToolCall{{Name: "read"}, {Name: "grep"}}); got != spawn.MaxConcurrentToolCalls {
		t.Fatalf("read/grep concurrency = %d want %d", got, spawn.MaxConcurrentToolCalls)
	}
}

func TestConcurrentRunLimitUsesTightestContract(t *testing.T) {
	reg := tools.NewDefaultRegistry()
	handler := func(context.Context, map[string]any, tools.ToolContext) (string, error) { return "", nil }
	for name, limit := range map[string]int{"wide": 8, "narrow": 3, "single": 1} {
		testutil.FailErr(t, "register "+name, reg.RegisterDefinition(tools.Definition{
			Meta: tools.ToolMeta{Name: name, ArgsSchema: map[string]any{"type": "object"}},
			Contract: toolcontract.Contract{
				Owner: "test", Batch: toolcontract.BatchShared, BatchConcurrencyLimit: limit,
			},
			Handler: handler,
		}))
	}
	for _, run := range [][]api.ToolCall{
		{{Name: "wide"}, {Name: "narrow"}},
		{{Name: "narrow"}, {Name: "wide"}},
	} {
		if got := concurrentRunLimit(reg, run); got != 3 {
			t.Fatalf("batch concurrency = %d want 3 for %v", got, toolCallNames(run))
		}
	}
	if got := concurrentRunLimit(reg, []api.ToolCall{{Name: "wide"}, {Name: "single"}}); got != 1 {
		t.Fatalf("batch concurrency = %d want 1", got)
	}
}

func TestPartitionToolBatchRuns_webResearchRequiresExplicitOptIn(t *testing.T) {
	reg := batchTestRegistry(t, "web_search", "fetch_url")
	serial := []api.ToolCall{
		{Name: "web_search", Args: map[string]any{"query": "one"}},
		{Name: "web_search", Args: map[string]any{"query": "two"}},
	}
	if runs := partitionToolBatchRuns(reg, serial); len(runs) != 2 {
		t.Fatalf("serial runs = %v want two singleton runs", runs)
	}
	parallel := []api.ToolCall{
		{Name: "web_search", Args: map[string]any{"query": "one", "parallel": true}},
		{Name: "web_search", Args: map[string]any{"query": "two", "parallel": true}},
	}
	runs := partitionToolBatchRuns(reg, parallel)
	if len(runs) != 1 || len(runs[0]) != 2 {
		t.Fatalf("parallel runs = %v want one two-call run", runs)
	}
	if got := concurrentRunLimit(reg, runs[0]); got != 4 {
		t.Fatalf("web_search concurrency = %d want 4", got)
	}
	fetches := []api.ToolCall{
		{Name: "fetch_url", Args: map[string]any{"url": "https://example.test/a", "parallel": true}},
		{Name: "fetch_url", Args: map[string]any{"url": "https://example.test/b", "parallel": true}},
	}
	if runs := partitionToolBatchRuns(reg, fetches); len(runs) != 1 {
		t.Fatalf("independent fetch runs = %v want one parallel run", runs)
	}
}

func batchTestRegistry(t *testing.T, names ...string) *tools.DefaultRegistry {
	t.Helper()
	reg := tools.NewDefaultRegistry()
	for _, name := range names {
		testutil.FailErr(t, "register "+name, reg.Register(name, func(context.Context, map[string]any, tools.ToolContext) (string, error) {
			return "", nil
		}))
	}
	return reg
}
