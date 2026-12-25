package hitl

import (
	"testing"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/testutil"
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
	reqMissing.ProposedAction.Execution.Contained.HostExecution = true
	if _, err := CompileCheckpointApprovalPlan(reqMissing); err == nil {
		t.Fatal("unrelated execution context replaced the missing network host")
	}
}

func TestDeclaredEndpointReviewBindsCanonicalSetThroughStorage(t *testing.T) {
	t.Parallel()
	request := func(hosts ...string) CheckpointRequest {
		action := &ProposedAction{Invocation: ActionInvocation{Tool: "network"}}
		declared, args := BindDeclaredEndpoints(hosts, &action.Execution.Contained)
		action.Invocation.Args = args
		return CheckpointRequest{
			ProposedAction: action, Payload: declared, Title: "Review configured destinations",
			Decision: &gate.Decision{
				Primary: api.GateAgentChosenOutbound,
				Cited:   []gate.Fact{{Gate: api.GateAgentChosenOutbound, Key: "destination.host", Value: "a.example", Source: "egress_broker"}},
			},
		}
	}
	roundTrip := func(req CheckpointRequest) *ApprovalPlan {
		t.Helper()
		plan, err := CompileCheckpointApprovalPlan(req)
		testutil.FailErr(t, "compile catalog review", err)
		stored, err := storeApprovalPlan(plan)
		testutil.FailErr(t, "persist catalog review", err)
		reloaded, err := approvalPlanFromMap(stored)
		testutil.FailErr(t, "reload catalog review", err)
		return reloaded
	}
	plan := roundTrip(request("B.example", "a.example", " b.example "))
	targets := plan.Subject.Targets
	if plan.Stage != ApprovalStagePreDial || plan.Subject.Kind != ApprovalSubjectDestinationSet ||
		len(targets) != 2 || targets[0].Label != "a.example" || targets[1].Label != "b.example" {
		t.Fatalf("stored review = %s %+v", plan.Stage, plan.Subject)
	}
	if plan.ActionDigest != roundTrip(request("a.example", "b.example")).ActionDigest ||
		plan.ActionDigest == roundTrip(request("a.example", "c.example")).ActionDigest {
		t.Fatal("approval identity must follow the normalized destination set")
	}
	for name, mutate := range map[string]func(*CheckpointRequest){
		"empty":          func(r *CheckpointRequest) { *r = request(" ") },
		"missing set":    func(r *CheckpointRequest) { r.Payload = nil },
		"single host":    func(r *CheckpointRequest) { r.ProposedAction.Invocation.Args["host"] = "a.example" },
		"other hosts":    func(r *CheckpointRequest) { r.ProposedAction.Invocation.Args["hosts"] = []string{"b.example"} },
		"wrong count":    func(r *CheckpointRequest) { PayloadAs[*DeclaredEndpoints](r.Payload).HostCount++ },
		"wrong digest":   func(r *CheckpointRequest) { r.ProposedAction.Invocation.Args["declared_hosts_digest"] = "other" },
		"wrong permit":   func(r *CheckpointRequest) { r.ProposedAction.Execution.Contained.DeclaredHostsDigest = "other" },
		"secret screen":  func(r *CheckpointRequest) { r.Payload = &SecretScreen{} },
		"socket":         func(r *CheckpointRequest) { r.Payload = &SocketCapability{} },
		"host execution": func(r *CheckpointRequest) { r.ProposedAction.Execution.Contained.HostExecution = true },
		"changed review": func(r *CheckpointRequest) { PayloadAs[*DeclaredEndpoints](r.Payload).Hosts[0] = "different.example" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			req := request("a.example")
			mutate(&req)
			if _, err := CompileCheckpointApprovalPlan(req); err == nil {
				t.Fatal("inconsistent network review accepted")
			}
		})
	}
}
