package hitl

import (
	"testing"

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
		SocketCapability: &SocketCapability{Targets: []SocketCapabilityTarget{{
			ApprovedPath: "/var/run/docker.sock", ResolvedPath: "/var/run/docker.sock",
		}}},
		GrantOffers: []ApprovalGrantOffer{{
			ID: "socket-task", Rung: ApprovalRungChat, Scope: ApprovalGrantScopeChat,
			Title: TitleAllowForThisChat, Coverage: "docker socket",
			ExpiresWhen: ExpiresWhenChatDeleted, ReaskWhen: "the chat is deleted",
			Authority: []ApprovalAuthorityDelta{{Kind: AuthorityGrant, Grant: &ApprovalGrant{
				ID: "socket-task", Scope: ApprovalGrantScopeChat, ChatSessionID: "session-1",
				Predicate: ApprovalGrantPredicate{
					Category: ApprovalGrantCategorySocketPath, Pattern: "/var/run/docker.sock",
					Socket: &SocketSubject{Targets: []ApprovalSocketTarget{{ApprovedPath: "/var/run/docker.sock", ResolvedPath: "/var/run/docker.sock"}}},
				},
			}}},
		}},
	}
	options := socketApprovalOptions(req, action)
	if len(options) != 2 {
		t.Fatalf("options = %d, want once and task", len(options))
	}
	for _, option := range options {
		d := option.Authority[0]
		if d.Kind != AuthorityGrant || d.Grant == nil || d.Grant.Scope != ApprovalGrantScopeOnce || d.Grant.Predicate.Socket == nil {
			t.Fatalf("option %q first authority = %+v, want socket once grant", option.ID, d)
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
		DirectIPCapability: &DirectIPCapability{ActionDigest: lease.ActionDigest},
		GrantOffers: []ApprovalGrantOffer{{
			ID: "direct-task", Rung: ApprovalRungChat, Scope: ApprovalGrantScopeChat,
			Title: TitleAllowForThisChat, Coverage: "direct network",
			ExpiresWhen: ExpiresWhenChatDeleted, ReaskWhen: "the chat is deleted",
			Authority: []ApprovalAuthorityDelta{{Kind: AuthorityGrant, Grant: &ApprovalGrant{
				ID: "direct-task", Scope: ApprovalGrantScopeChat, ChatSessionID: "session-1",
				Predicate: ApprovalGrantPredicate{
					Category: ApprovalGrantCategoryDirectIP, Pattern: lease.CommandSummary,
					DirectIP: &DirectIPSubject{Lease: lease},
				},
			}}},
		}},
	}
	options, err := directIPApprovalOptions(req)
	testutil.FailErr(t, "directIPApprovalOptions", err)
	if len(options) != 2 {
		t.Fatalf("options = %d, want once and task", len(options))
	}
	for _, option := range options {
		d := option.Authority[0]
		if d.Kind != AuthorityGrant || d.Grant == nil || d.Grant.Scope != ApprovalGrantScopeOnce || d.Grant.Predicate.DirectIP == nil {
			t.Fatalf("option %q first authority = %+v, want direct-IP once grant", option.ID, d)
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
