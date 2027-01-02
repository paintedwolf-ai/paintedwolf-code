package tools_test

import (
	"context"
	"github.com/lycaon/lycaon/pkg/api"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

type checkpointPolicy struct{}

func (checkpointPolicy) Evaluate(context.Context, platform.PolicyContext) (*platform.PolicyDecision, error) {
	return &platform.PolicyDecision{RequiresApproval: true}, nil
}

func TestMCPApprovalKeepsOfferedGenerationUntilOwnerReturns(t *testing.T) {
	ctx := t.Context()
	reg := tools.NewDefaultRegistry()
	const name = "mcp_catalog_lookup"
	var returned atomic.Bool
	definition := func(provider string) tools.Definition {
		return tools.Definition{
			Meta:     tools.ToolMeta{Name: name, Source: tools.ToolSourceMCP, SourceID: provider, ArgsSchema: map[string]any{"type": "object"}},
			Contract: toolcontract.External("mcp:" + provider),
			Handler: func(context.Context, map[string]any, tools.ToolContext) (string, error) {
				defer returned.Store(true)
				if !reg.PublicationContended() {
					t.Error("publication not blocked inside handler")
				}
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
	published := make(chan error, 1)
	var requests atomic.Int32
	mgr := &reviewingSecretHITL{
		secretScreenHITL: secretScreenHITL{status: api.CheckpointStatusApproved, result: &hitl.DecisionResult{Approved: true}},
		inspect: func(hitl.CheckpointRequest) {
			if requests.Add(1) != 1 {
				t.Error("unexpected approval")
				return
			}
			go func() {
				published <- reg.ReplacePrefix("mcp_", []tools.Definition{definition("second")}, func() error {
					if !returned.Load() {
						t.Error("provider replacement crossed an open invocation")
					}
					return nil
				})
			}()
			testutil.WaitFor(t, "replacement waits for approval", func() bool {
				return reg.PublicationContended() || len(published) > 0
			})
		},
	}
	executor := toolexecution.NewExecutor(checkpointPolicy{}, reg, "implement")
	executor.Approvals.SetCheckpointManager(ctx, mgr, nil)
	defer func() { testutil.FailErr(t, "release resolver", executor.Approvals.ReleaseEgressResolver(ctx)) }()
	got, err := executor.Invoke(ctx, name, map[string]any{}, tc)
	testutil.FailErr(t, "reviewed dispatch", err)
	if requests.Load() != 1 || got != "first" || !returned.Load() {
		t.Fatalf("requests=%d provider=%q", requests.Load(), got)
	}
	testutil.FailErr(t, "provider replacement", testutil.Receive(t, "publish after handler", published))
	_, err = executor.Invoke(ctx, name, nil, tc)
	if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != policycode.ToolNotOffered || requests.Load() != 1 {
		t.Fatalf("replacement inherited authorization: %v", err)
	}
}
