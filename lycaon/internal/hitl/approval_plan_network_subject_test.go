package hitl

import (
	"testing"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestCompileNetworkApprovalPlanRequiresTypedHost(t *testing.T) {
	t.Parallel()
	decision := &gate.Decision{
		Primary: api.GateAgentChosenOutbound,
		Cited:   []gate.Fact{{Gate: api.GateAgentChosenOutbound, Key: "destination.host", Value: "example.com:443", Source: "egress_broker"}},
	}

	req := CheckpointRequest{
		SessionID: "sess-1",
		ProjectID: "proj-1",
		Title:     "Allow network: example.com",
		Decision:  decision,
		ProposedAction: &ProposedAction{
			Invocation: ActionInvocation{
				Tool: "network",
				Args: map[string]any{"host": "example.com", "port": 443, "transport": "http_connect"},
			},
			Presentation: ActionPresentation{Command: "curl https://example.com"},
			Scope:        ActionScope{ProjectID: "proj-1", SessionID: "sess-1"},
		},
	}
	plan, err := CompileCheckpointApprovalPlan(req)
	if err != nil {
		t.Fatalf("CompileCheckpointApprovalPlan with typed host failed: %v", err)
	}
	if len(plan.Subject.Targets) != 1 || plan.Subject.Targets[0].Kind != "destination" || plan.Subject.Targets[0].Label != "example.com" {
		t.Fatalf("targets = %+v, want [destination:example.com]", plan.Subject.Targets)
	}

	// Missing typed host must be refused even when Title contains "Allow network: ...".
	reqMissing := req
	reqMissing.ProposedAction = &ProposedAction{
		Invocation:   ActionInvocation{Tool: "network", Args: map[string]any{"port": 443}},
		Presentation: ActionPresentation{Command: "curl https://example.com"},
		Scope:        ActionScope{ProjectID: "proj-1", SessionID: "sess-1"},
	}
	if _, err := CompileCheckpointApprovalPlan(reqMissing); err == nil {
		t.Fatal("CompileCheckpointApprovalPlan accepted network review with missing typed host; want error")
	}
}
