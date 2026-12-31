package hitl

import (
	"errors"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/socketref"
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
	binding := socketref.Binding{ID: "sock-binding-1", Enforcement: socketref.RetainedObject}
	wantTarget := ApprovalSocketTarget{
		ApprovedPath: "/var/run/docker.sock",
		ResolvedPath: "/private/var/run/docker.sock",
		Binding:      binding,
	}
	reusableGrant := ApprovalGrant{
		ID: "socket-task", Scope: ApprovalGrantScopeChat, ChatSessionID: "session-1",
		Predicate: ApprovalGrantPredicate{
			Category: ApprovalGrantCategorySocketPath, Pattern: wantTarget.ApprovedPath,
			Socket: &SocketSubject{Targets: []ApprovalSocketTarget{wantTarget}},
		},
	}
	req := CheckpointRequest{
		SessionID: "session-1", ToolCallID: "call-1",
		Payload: &SocketCapability{Targets: []SocketCapabilityTarget{{
			ApprovedPath: wantTarget.ApprovedPath, ResolvedPath: wantTarget.ResolvedPath, Binding: binding,
		}}},
		GrantOffers: []ApprovalGrantOffer{{
			ID: "socket-task", Rung: ApprovalRungChat, Scope: ApprovalGrantScopeChat,
			Title: TitleAllowForThisChat, Coverage: "docker socket",
			ExpiresWhen: ExpiresWhenChatDeleted, ReaskWhen: "the chat is deleted",
			Authority: []ApprovalAuthorityDelta{{Kind: AuthorityGrant, Grant: &reusableGrant}},
		}},
	}
	options := socketApprovalOptions(req, PayloadAs[*SocketCapability](req.Payload), action)
	if len(options) != 2 {
		t.Fatalf("options = %d, want once and task", len(options))
	}
	if options[0].ID != "approve_socket_set_once" || len(options[0].Authority) != 1 {
		t.Fatalf("once option = %+v, want single once permit", options[0])
	}
	if options[1].ID != "socket-task" || len(options[1].Authority) != 2 {
		t.Fatalf("task option = %+v, want once permit plus reusable chat grant", options[1])
	}
	wantIdentity := EffectPermitIdentity{SessionID: "session-1", ToolCallID: "call-1"}
	wantActionDigest := GrantKey(action).String()
	for _, option := range options {
		d := option.Authority[0]
		if d.Kind != AuthorityGrant || d.Grant == nil || d.Grant.Scope != ApprovalGrantScopeOnce || d.Grant.Predicate.Socket == nil {
			t.Fatalf("option %q first authority = %+v, want socket once grant", option.ID, d)
		}
		if d.Grant.ChatSessionID != "session-1" {
			t.Fatalf("option %q once grant chat_session_id = %q, want session-1", option.ID, d.Grant.ChatSessionID)
		}
		if d.Grant.Permit == nil || d.Grant.Permit.Identity != wantIdentity || d.Grant.Permit.ActionDigest != wantActionDigest {
			t.Fatalf("option %q once permit = %+v, want identity=%+v action_digest=%q", option.ID, d.Grant.Permit, wantIdentity, wantActionDigest)
		}
		if d.Grant.ApprovedPath != wantTarget.ApprovedPath || d.Grant.ResolvedPath != wantTarget.ResolvedPath || d.Grant.Binding != binding {
			t.Fatalf("option %q once grant binding/paths = (%q, %q, %+v), want (%q, %q, %+v)", option.ID, d.Grant.ApprovedPath, d.Grant.ResolvedPath, d.Grant.Binding, wantTarget.ApprovedPath, wantTarget.ResolvedPath, binding)
		}
		if !reflect.DeepEqual(d.Grant.Predicate.Socket.Targets, []ApprovalSocketTarget{wantTarget}) {
			t.Fatalf("option %q once grant targets = %+v, want %+v", option.ID, d.Grant.Predicate.Socket.Targets, []ApprovalSocketTarget{wantTarget})
		}
	}
	retained := options[1].Authority[1]
	if retained.Kind != AuthorityGrant || retained.Grant == nil || retained.Grant.ID != "socket-task" || retained.Grant.Scope != ApprovalGrantScopeChat || !reflect.DeepEqual(retained.Grant.Predicate.Socket.Targets, []ApprovalSocketTarget{wantTarget}) {
		t.Fatalf("task option retained grant = %+v, want reusable chat grant", retained)
	}
}

func TestDirectIPApprovalOptionsContinueTheHeldAction(t *testing.T) {
	lease := DirectIPLease{
		ActionDigest: "offer-action-digest", RequestDigest: "request-digest", ConfinementDigest: "confinement-digest",
		CommandSummary: "curl example.com",
	}
	reusableGrant := ApprovalGrant{
		ID: "direct-task", Scope: ApprovalGrantScopeChat, ChatSessionID: "session-1",
		Predicate: ApprovalGrantPredicate{
			Category: ApprovalGrantCategoryDirectIP, Pattern: lease.CommandSummary,
			DirectIP: &DirectIPSubject{Lease: lease},
		},
	}
	req := CheckpointRequest{
		SessionID: "session-1", ToolCallID: "call-1",
		Payload: &DirectIPCapability{ActionDigest: "held-action-digest"},
		GrantOffers: []ApprovalGrantOffer{{
			ID: "direct-task", Rung: ApprovalRungChat, Scope: ApprovalGrantScopeChat,
			Title: TitleAllowForThisChat, Coverage: "direct network",
			ExpiresWhen: ExpiresWhenChatDeleted, ReaskWhen: "the chat is deleted",
			Authority: []ApprovalAuthorityDelta{{Kind: AuthorityGrant, Grant: &reusableGrant}},
		}},
	}
	options, err := directIPApprovalOptions(req, PayloadAs[*DirectIPCapability](req.Payload))
	testutil.FailErr(t, "directIPApprovalOptions", err)
	if len(options) != 2 {
		t.Fatalf("options = %d, want once and task", len(options))
	}
	if options[0].ID != "approve_direct_ip_once" || len(options[0].Authority) != 1 {
		t.Fatalf("once option = %+v, want single once permit", options[0])
	}
	if options[1].ID != "direct-task" || len(options[1].Authority) != 2 {
		t.Fatalf("task option = %+v, want once permit plus reusable chat grant", options[1])
	}
	wantIdentity := EffectPermitIdentity{SessionID: "session-1", ToolCallID: "call-1"}
	wantOnceLease := lease
	wantOnceLease.ActionDigest = "held-action-digest"
	for _, option := range options {
		d := option.Authority[0]
		if d.Kind != AuthorityGrant || d.Grant == nil || d.Grant.Scope != ApprovalGrantScopeOnce || d.Grant.Predicate.DirectIP == nil {
			t.Fatalf("option %q first authority = %+v, want direct-IP once grant", option.ID, d)
		}
		if d.Grant.Permit == nil ||
			d.Grant.Permit.Identity != wantIdentity ||
			d.Grant.Permit.ActionDigest != "held-action-digest" ||
			d.Grant.Permit.RequestDigest != lease.RequestDigest ||
			d.Grant.Permit.ConfinementDigest != lease.ConfinementDigest {
			t.Fatalf("option %q once permit = %+v, want identity=%+v action=%q request=%q confinement=%q",
				option.ID, d.Grant.Permit, wantIdentity, "held-action-digest", lease.RequestDigest, lease.ConfinementDigest)
		}
		if !reflect.DeepEqual(d.Grant.Predicate.DirectIP.Lease, wantOnceLease) {
			t.Fatalf("option %q once lease = %+v, want %+v", option.ID, d.Grant.Predicate.DirectIP.Lease, wantOnceLease)
		}
	}
	retained := options[1].Authority[1]
	if retained.Kind != AuthorityGrant || retained.Grant == nil || retained.Grant.ID != "direct-task" || retained.Grant.Scope != ApprovalGrantScopeChat || !reflect.DeepEqual(retained.Grant.Predicate.DirectIP.Lease, lease) {
		t.Fatalf("task option retained grant = %+v, want reusable chat grant with original lease", retained)
	}

	incompleteLease := DirectIPLease{ActionDigest: "offer-action-digest", CommandSummary: "curl example.com"}
	incompleteReq := CheckpointRequest{
		SessionID: "session-1", ToolCallID: "call-1",
		Payload: &DirectIPCapability{ActionDigest: "held-action-digest"},
		GrantOffers: []ApprovalGrantOffer{{
			ID: "direct-task", Rung: ApprovalRungChat, Scope: ApprovalGrantScopeChat,
			Title: TitleAllowForThisChat, Coverage: "direct network",
			ExpiresWhen: ExpiresWhenChatDeleted, ReaskWhen: "the chat is deleted",
			Authority: []ApprovalAuthorityDelta{{Kind: AuthorityGrant, Grant: &ApprovalGrant{
				ID: "direct-task", Scope: ApprovalGrantScopeChat, ChatSessionID: "session-1",
				Predicate: ApprovalGrantPredicate{
					Category: ApprovalGrantCategoryDirectIP, Pattern: incompleteLease.CommandSummary,
					DirectIP: &DirectIPSubject{Lease: incompleteLease},
				},
			}}},
		}},
	}
	if _, err := directIPApprovalOptions(incompleteReq, PayloadAs[*DirectIPCapability](incompleteReq.Payload)); err == nil {
		t.Fatal("directIPApprovalOptions accepted incomplete host lease")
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
