package hitl

import (
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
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
			Authority: []ApprovalAuthorityDelta{{Kind: AuthorityGrant, Grant: &ApprovalGrant{
				ID: "socket-task", Scope: ApprovalGrantScopeChat, ChatSessionID: "session-1",
				Predicate: ApprovalGrantPredicate{
					Category: ApprovalGrantCategorySocketPath, Pattern: "/var/run/docker.sock",
					Socket: &SocketSubject{Targets: []ApprovalSocketTarget{{ApprovedPath: "/var/run/docker.sock", ResolvedPath: "/var/run/docker.sock"}}},
				},
			}}},
		}},
	}
	options := socketApprovalOptions(req, PayloadAs[*SocketCapability](req.Payload), action)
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
		Payload: &DirectIPCapability{ActionDigest: lease.ActionDigest},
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
	options, err := directIPApprovalOptions(req, PayloadAs[*DirectIPCapability](req.Payload))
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

func TestCompileCheckpointApprovalPlanExecutionCapabilities(t *testing.T) {
	cases := []struct {
		name        string
		contained   Contained
		wantSubject ApprovalSubjectKind
		wantTarget  api.ApprovalTargetKind
	}{
		{
			name:        "host_execution",
			contained:   Contained{HostExecution: true},
			wantSubject: ApprovalSubjectHostExecution,
			wantTarget:  api.ApprovalTargetKindHostExecution,
		},
		{
			name:        "process_control",
			contained:   Contained{ProcessControl: true, FSJailed: true},
			wantSubject: ApprovalSubjectProcessControl,
			wantTarget:  api.ApprovalTargetKindProcessControl,
		},
		{
			name:        "credential_store",
			contained:   Contained{CredentialStore: true, FSJailed: true},
			wantSubject: ApprovalSubjectCredentialStore,
			wantTarget:  api.ApprovalTargetKindCredentialStore,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := CheckpointRequest{
				SessionID:  "session-1",
				ToolCallID: "call-1",
				Decision: &gate.Decision{
					Primary: api.GateCapabilityWidening,
					Posture: gate.PostureStrict,
					Cited: []gate.Fact{{
						Gate:   api.GateCapabilityWidening,
						Key:    gate.ExecutionBoundaryFact,
						Value:  tc.name,
						Source: "boundary",
					}},
				},
				ProposedAction: &ProposedAction{
					Invocation:   ActionInvocation{Tool: "command"},
					Presentation: ActionPresentation{Command: "git status"},
					Scope:        ActionScope{SessionID: "session-1"},
					Execution:    ActionExecution{Contained: tc.contained},
				},
			}
			plan, err := CompileCheckpointApprovalPlan(req)
			testutil.FailErr(t, "CompileCheckpointApprovalPlan", err)
			if plan.Subject.Kind != tc.wantSubject {
				t.Fatalf("Subject.Kind = %q, want %q", plan.Subject.Kind, tc.wantSubject)
			}
			if len(plan.Subject.Targets) != 1 || plan.Subject.Targets[0].Kind != tc.wantTarget {
				t.Fatalf("Subject.Targets = %+v, want single target kind %q", plan.Subject.Targets, tc.wantTarget)
			}
			if plan.Presentation.AllowLine != ExecutionAllowLine {
				t.Fatalf("AllowLine = %q, want %q", plan.Presentation.AllowLine, ExecutionAllowLine)
			}
		})
	}
}
