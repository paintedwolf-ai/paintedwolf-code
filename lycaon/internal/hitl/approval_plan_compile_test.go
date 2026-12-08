package hitl

import (
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSocketApprovalOptionsContinueTheHeldSocketSet(t *testing.T) {
	action := ProposedAction{
		Invocation: ActionInvocation{
			Tool: "command",
		},
		Presentation: ActionPresentation{
			Command: "docker version",
		},
		Scope: ActionScope{
			SessionID: "session-1",
		},
	}
	req := CheckpointRequest{
		SessionID: "session-1", ToolCallID: "call-1",
		Payload: &SocketCapability{Targets: []SocketCapabilityTarget{{
			ApprovedPath: "/var/run/docker.sock", ResolvedPath: "/var/run/docker.sock",
		}}},
		GrantOffers: []ApprovalGrantOffer{{
			ID: "socket-task", Rung: ApprovalRungChat, Scope: ApprovalGrantScopeChat,
			Title: TitleAllowForThisChat, Coverage: "docker socket",
			ExpiresWhen: ExpiresWhenChatDeleted, ReaskWhen: "the chat is deleted",
			Authority: []ApprovalAuthorityDelta{{Kind: AuthoritySocketChat}},
		}},
	}
	options := socketApprovalOptions(req, PayloadAs[*SocketCapability](req.Payload), action)
	if len(options) != 2 {
		t.Fatalf("options = %d, want once and task", len(options))
	}
	for _, option := range options {
		if option.Authority[0].Kind != AuthoritySocketPermit {
			t.Fatalf("option %q first authority = %q, want socket permit", option.ID, option.Authority[0].Kind)
		}
	}
}

func TestDirectIPApprovalOptionsContinueTheHeldAction(t *testing.T) {
	lease := DirectIPLease{
		ActionDigest: "action", RequestDigest: "request", ConfinementDigest: "confinement",
		CommandSummary: "curl example.com",
	}
	req := CheckpointRequest{
		SessionID: "session-1", ToolCallID: "call-1",
		Payload: &DirectIPCapability{ActionDigest: lease.ActionDigest},
		GrantOffers: []ApprovalGrantOffer{{
			ID: "direct-task", Rung: ApprovalRungChat, Scope: ApprovalGrantScopeChat,
			Title: TitleAllowForThisChat, Coverage: "direct network",
			ExpiresWhen: ExpiresWhenChatDeleted, ReaskWhen: "the chat is deleted",
			Authority: []ApprovalAuthorityDelta{{Kind: AuthorityDirectIPChat, DirectIPLease: &lease}},
		}},
	}
	options, err := directIPApprovalOptions(req, PayloadAs[*DirectIPCapability](req.Payload))
	testutil.FailErr(t, "directIPApprovalOptions", err)
	if len(options) != 2 {
		t.Fatalf("options = %d, want once and task", len(options))
	}
	for _, option := range options {
		if option.Authority[0].Kind != AuthorityDirectIPPermit {
			t.Fatalf("option %q first authority = %q, want direct-IP permit", option.ID, option.Authority[0].Kind)
		}
	}
}

// A harvested value is labelled by its provenance alone; a detector rule keeps its title.
func TestSecretEvidenceLabelKeysOnTheRuleID(t *testing.T) {
	provenanceOnly := secretEvidenceLabel(&SecretScreen{VarName: "TOKEN", Container: ".env"})
	harvested := secretEvidenceLabel(&SecretScreen{RuleID: secretmatch.HarvestRuleID, RuleTitle: "any title", VarName: "TOKEN", Container: ".env"})
	detected := secretEvidenceLabel(&SecretScreen{RuleID: "kingfisher.aws.2", RuleTitle: "any title", VarName: "TOKEN", Container: ".env"})
	if harvested != provenanceOnly {
		t.Fatalf("harvested label %q, want the provenance label %q", harvested, provenanceOnly)
	}
	if detected == provenanceOnly {
		t.Fatalf("detector label dropped its rule title: %q", detected)
	}
}

type undeclaredPayload struct{}

func (undeclaredPayload) approvalPayload() {}

func TestApprovalPlanRefusesAnUndeclaredPayload(t *testing.T) {
	action := ProposedAction{Invocation: ActionInvocation{Tool: "command"}, Scope: ActionScope{SessionID: "session-1"}}
	_, err := CompileCheckpointApprovalPlan(CheckpointRequest{
		SessionID: "session-1", ToolCallID: "call-1", ProposedAction: &action,
		Decision: &gate.Decision{}, Payload: undeclaredPayload{},
	})
	if !errors.Is(err, errUndeclaredApprovalPayload) {
		t.Fatal("an undeclared approval payload compiled")
	}
}
