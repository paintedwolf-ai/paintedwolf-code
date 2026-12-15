package toolexecution_test

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestMCPApprovalKeepsOfferedGenerationUntilOwnerReturns(t *testing.T) {
	ctx := t.Context()
	reg := tools.NewDefaultRegistry()
	const name = "mcp_catalog_lookup"
	var dispatched atomic.Bool
	definition := func(provider string) tools.Definition {
		return tools.Definition{
			Meta:     tools.ToolMeta{Name: name, Source: tools.ToolSourceMCP, SourceID: provider, ArgsSchema: map[string]any{"type": "object"}},
			Contract: toolcontract.External("mcp:" + provider),
			Handler: func(context.Context, map[string]any, tools.ToolContext) (string, error) {
				dispatched.Store(true)
				return provider, nil
			},
		}
	}
	first := definition("first")
	testutil.FailErr(t, "initial registration", reg.RegisterDefinition(first))
	binding, known := first.Meta.BindingIdentity()
	if !known {
		t.Fatal("missing initial binding")
	}
	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "session", ToolCallID: "call", Agent: "implement"},
		Turn:     tools.InvocationTurn{TurnOfferedToolNames: []string{name}, TurnOfferedToolBindings: map[string]string{name: binding}},
	}
	mgr := &asyncHITL{requested: make(chan struct{}, 1)}
	executor := toolexecution.NewExecutor(stubPolicy{decision: &platform.PolicyDecision{Allowed: true, RequiresApproval: true}}, reg, "implement")
	executor.Approvals.SetCheckpointManager(ctx, mgr, nil)
	type result struct {
		provider string
		err      error
	}
	done := make(chan result, 1)
	go func() {
		out, err := executor.Invoke(ctx, name, map[string]any{}, tc)
		done <- result{out, err}
	}()
	select {
	case <-mgr.requested:
	case got := <-done:
		t.Fatalf("missing checkpoint: %+v", got)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	started := make(chan struct{})
	published := make(chan error, 1)
	go func() {
		close(started)
		published <- reg.ReplacePrefix("mcp_", []tools.Definition{definition("second")}, func() error {
			if !dispatched.Load() {
				t.Error("provider replacement crossed an open approval")
			}
			return nil
		})
	}()
	<-started
	mgr.approve()
	got := <-done
	testutil.FailErr(t, "reviewed dispatch", got.err)
	testutil.FailErr(t, "provider replacement", <-published)
	if got.provider != "first" {
		t.Fatalf("reviewed provider changed to %q", got.provider)
	}
	_, err := executor.Invoke(ctx, name, nil, tc)
	if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != "TOOL_NOT_OFFERED" {
		t.Fatalf("replacement inherited authorization: %v", err)
	}
	select {
	case <-mgr.requested:
		t.Fatal("replacement reused the original offer for approval")
	default:
	}
}
