package toolexecution

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/capabilitygrants"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func socketPlanAction() hitl.ProposedAction {
	return hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool: "command",
		},
		Presentation: hitl.ActionPresentation{
			Command: "docker version",
		},
		Scope: hitl.ActionScope{
			SessionID:  "sess-docker",
			ProjectDir: "/tmp/gitea",
			ProjectID:  "proj-gitea",
		},
	}
}

func socketPlanPresentation() (hitl.ApprovalPresentation, []api.ApprovalGate) {
	_, decision := gate.Evaluate(gate.Facts{
		Stage: gate.StagePreSpawn, Ran: gate.ProducerApprovalRequest,
		ApprovalRequest: &gate.ApprovalRequest{Count: 1},
	}, gate.DefaultPosture)
	primary, cited, reasons := hitl.PresentDecision(decision)
	return hitl.ApprovalPresentation{
		Action: "Connect to local services", Impact: "Connect to 1 local service target(s).",
		Gate: primary, Cited: cited,
	}, reasons
}

func TestSocketProjectDayPlanContinuesHeldSubject(t *testing.T) {
	action := socketPlanAction()
	grant := confine.SocketGrant{ApprovedPath: "/var/run/docker.sock", ResolvedPath: "/var/run/docker.sock"}
	offers := capabilitygrants.SocketExecutionGrantOffers(action, []confine.SocketGrant{grant})
	if len(offers) != 3 || offers[0].Rung != hitl.ApprovalRungDay || offers[0].Scope != hitl.ApprovalGrantScopeProject || offers[2].Rung != hitl.ApprovalRungProject {
		t.Fatalf("project-backed socket offers = %+v", offers)
	}
	permit := socketPermitDelta(action, "digest", tools.ToolContext{
		Identity: tools.InvocationIdentity{ToolCallID: "call-1"},
	}, []hitl.ApprovalSocketTarget{
		{ApprovedPath: grant.ApprovedPath, ResolvedPath: grant.ResolvedPath},
	})
	options := socketCapabilityOptions(permit, offers, nil)
	presentation, reasons := socketPlanPresentation()
	plan, err := hitl.NewApprovalPlan(action, hitl.ApprovalStagePreSpawn, hitl.ApprovalSubject{
		Kind: hitl.ApprovalSubjectSocketSet, Title: "Allow local service: docker.sock",
		Targets: []hitl.ApprovalTarget{{Kind: "socket", Label: grant.ApprovedPath}},
	}, presentation, reasons, options, hitl.FaceContext{})
	testutil.FailErr(t, "NewApprovalPlan", err)

	var day hitl.ApprovalOption
	for _, option := range plan.Options {
		if option.Rung == hitl.ApprovalRungDay && option.Group == "" {
			day = option
		}
	}
	if day.ID == "" {
		t.Fatal("composed plan has no primary day option")
	}
	if !plan.OptionContinues(day) {
		t.Fatalf("project-day option does not continue socket_set: %+v", day.Authority)
	}
	if len(day.Authority) < 2 || day.Authority[0].Kind != hitl.AuthorityGrant ||
		day.Authority[0].Grant == nil || day.Authority[0].Grant.Scope != hitl.ApprovalGrantScopeOnce ||
		day.Authority[0].Grant.Predicate.Socket == nil {
		t.Fatalf("project-day authority = %+v, want current-call once grant then durable grant", day.Authority)
	}
	sawGrant := false
	for _, delta := range day.Authority {
		if delta.Kind == hitl.AuthorityGrant && delta.Grant != nil && delta.Grant.Scope != hitl.ApprovalGrantScopeOnce {
			sawGrant = true
		}
	}
	if !sawGrant {
		t.Fatalf("project-day option dropped the reusable grant: %+v", day.Authority)
	}
}

func TestSocketGenericGrantOnlyDoesNotContinue(t *testing.T) {
	action := socketPlanAction()
	offers := capabilitygrants.SocketExecutionGrantOffers(action, []confine.SocketGrant{{
		ApprovedPath: "/var/run/docker.sock", ResolvedPath: "/var/run/docker.sock",
	}})
	day := offers[0]
	if len(day.Authority) != 1 || day.Authority[0].Kind != hitl.AuthorityGrant {
		t.Fatalf("fixture changed: project-day offer authority = %+v", day.Authority)
	}
	presentation, reasons := socketPlanPresentation()
	_, err := hitl.NewApprovalPlan(action, hitl.ApprovalStagePreSpawn, hitl.ApprovalSubject{
		Kind: hitl.ApprovalSubjectSocketSet, Title: "Allow local services",
		Targets: []hitl.ApprovalTarget{{Kind: "socket", Label: "/var/run/docker.sock"}},
	}, presentation, reasons, []hitl.ApprovalOption{hitl.GrantOption(day)}, hitl.FaceContext{})
	if err == nil || !strings.Contains(err.Error(), "cannot continue its held subject") {
		t.Fatalf("generic-grant-only day option should fail Validate, got %v", err)
	}
}
