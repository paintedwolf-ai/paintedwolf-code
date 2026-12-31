package hitl

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestElevatedGrantEffects(t *testing.T) {
	tests := []struct {
		category ApprovalGrantCategory
		pattern  string
		want     []api.ElevatedAccessEffect
	}{
		{ApprovalGrantCategoryDirectIP, "", []api.ElevatedAccessEffect{api.ElevatedAccessEffectDirectNetwork}},
		{ApprovalGrantCategorySocketPath, "/service.sock", []api.ElevatedAccessEffect{api.ElevatedAccessEffectLocalService}},
		{ApprovalGrantCategoryExecutionCapability, string(ExecutionCapabilityHostExecution), []api.ElevatedAccessEffect{api.ElevatedAccessEffectHostExecution}},
		{ApprovalGrantCategoryExecutionCapability, string(ExecutionCapabilityProcessSignal), []api.ElevatedAccessEffect{api.ElevatedAccessEffectProcessControl}},
		{ApprovalGrantCategoryExecutionCapability, string(ExecutionCapabilityCredentialStore), []api.ElevatedAccessEffect{api.ElevatedAccessEffectCredentialStore}},
		{ApprovalGrantCategoryExecutionCapability, string(ExecutionCapabilityProcessList), nil},
		{ApprovalGrantCategoryHost, "example.com", nil}, {ApprovalGrantCategoryPath, "/tmp", nil}, {ApprovalGrantCategorySecretRedact, "", nil},
		{ApprovalGrantCategoryLocalPort, "8080 (listen)", nil}, {ApprovalGrantCategoryLocalPort, "8080 (connect)", nil},
		{ApprovalGrantCategoryHostResource, "daemon", nil},
	}
	for _, tt := range tests {
		t.Run(string(tt.category)+tt.pattern, func(t *testing.T) {
			got := ElevatedGrantEffects(ApprovalGrant{Predicate: ApprovalGrantPredicate{Category: tt.category, Pattern: tt.pattern}})
			if !slices.Equal(got, tt.want) {
				t.Fatalf("effects = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestElevatedQuietClassification(t *testing.T) {
	elevatedCases := []struct {
		subject    string
		wantKind   gate.UnobservedChannelKind
		wantAccess gate.ProcessAccess
		wantEffect api.ElevatedAccessEffect
	}{
		{"direct_ip", gate.UnobservedDirectIP, "", api.ElevatedAccessEffectDirectNetwork},
		{"host_execution", gate.UnobservedHostExecution, "", api.ElevatedAccessEffectHostExecution},
		{"unconfined", gate.UnobservedUnconfined, "", api.ElevatedAccessEffectHostExecution},
		{"process_control", gate.UnobservedProcessControl, "", api.ElevatedAccessEffectProcessControl},
		{"credential_store", gate.UnobservedCredentialStore, "", api.ElevatedAccessEffectCredentialStore},
		{"native_process:signal", gate.UnobservedNativeProcess, gate.ProcessAccessSignal, api.ElevatedAccessEffectProcessControl},
		{"socket:/var/run/test.sock", gate.UnobservedSockets, "", api.ElevatedAccessEffectLocalService},
	}
	for _, tc := range elevatedCases {
		t.Run("elevated/"+tc.subject, func(t *testing.T) {
			reason, ok := gate.ParseReasonSegment(string(api.GateUnobservedChannel) + ":" + tc.subject)
			if !ok {
				t.Fatalf("ParseReasonSegment failed for %s", tc.subject)
			}
			if reason.Gate != api.GateUnobservedChannel || reason.Subject != tc.subject ||
				reason.UnobservedKind != tc.wantKind || reason.ProcessAccess != tc.wantAccess {
				t.Fatalf("parsed reason = %+v, want gate=%s subject=%s kind=%s access=%s",
					reason, api.GateUnobservedChannel, tc.subject, tc.wantKind, tc.wantAccess)
			}
			want := []api.ElevatedAccessEffect{tc.wantEffect}
			if got := reason.ElevatedEffects(); !slices.Equal(got, want) {
				t.Fatalf("ElevatedEffects(%s) = %v, want %v", tc.subject, got, want)
			}
		})
	}

	t.Run("non_elevated_control/native_process:list", func(t *testing.T) {
		const subject = "native_process:list"
		reason, ok := gate.ParseReasonSegment(string(api.GateUnobservedChannel) + ":" + subject)
		if !ok {
			t.Fatalf("ParseReasonSegment failed for %s", subject)
		}
		if reason.Gate != api.GateUnobservedChannel || reason.Subject != subject ||
			reason.UnobservedKind != gate.UnobservedNativeProcess || reason.ProcessAccess != gate.ProcessAccessList {
			t.Fatalf("parsed reason = %+v, want native_process:list", reason)
		}
		if got := reason.ElevatedEffects(); len(got) != 0 {
			t.Fatalf("unexpected effect for %s: %v", subject, got)
		}
	})

	for _, subject := range []string{"loopback:8080", "listen:8080", "external link"} {
		t.Run("unknown_unobserved_subject/"+subject, func(t *testing.T) {
			reason, ok := gate.ParseReasonSegment(string(api.GateUnobservedChannel) + ":" + subject)
			if !ok {
				t.Fatalf("ParseReasonSegment failed for %s", subject)
			}
			if reason.Gate != api.GateUnobservedChannel || reason.Subject != subject || reason.UnobservedKind != "" {
				t.Fatalf("parsed reason = %+v, want gate=%s subject=%s with empty UnobservedKind",
					reason, api.GateUnobservedChannel, subject)
			}
			if got := reason.ElevatedEffects(); len(got) != 0 {
				t.Fatalf("unexpected effect for %s: %v", subject, got)
			}
		})
	}

	if ValidateElevatedEffects([]api.ElevatedAccessEffect{"unknown"}) == nil {
		t.Fatal("unknown persisted effect accepted")
	}
}

func TestExactActionRetainsEveryElevatedBoundary(t *testing.T) {
	action := ProposedAction{
		Invocation: ActionInvocation{
			Tool: "command",
			Args: map[string]any{"command": "run"},
		},
		Scope: ActionScope{
			SessionID: "chat",
		},
		Execution: ActionExecution{
			Contained: Contained{DirectIP: true, HostExecution: true, ProcessControl: true, CredentialStore: true, SocketCount: 1},
		},
	}
	grant := ExactActionOfferAtScope(action, ApprovalGrantScopeChat).Grant
	want := []api.ElevatedAccessEffect{api.ElevatedAccessEffectCredentialStore, api.ElevatedAccessEffectDirectNetwork, api.ElevatedAccessEffectHostExecution, api.ElevatedAccessEffectLocalService, api.ElevatedAccessEffectProcessControl}
	if got := ElevatedGrantEffects(grant); !slices.Equal(got, want) {
		t.Fatalf("exact action lost authority: %v", got)
	}
	ordinary := ExactActionOfferAtScope(ProposedAction{
		Invocation: ActionInvocation{
			Tool: "read",
		},
		Scope: ActionScope{
			SessionID: "chat",
		},
	}, ApprovalGrantScopeChat).Grant
	if len(ordinary.ElevatedEffects) != 0 {
		t.Fatal("ordinary exact action classified as elevated")
	}
}

func TestApprovalCardElevatedEffectsFollowSavedChoices(t *testing.T) {
	grant := ApprovalGrant{Predicate: ApprovalGrantPredicate{Category: ApprovalGrantCategoryExecutionCapability, Pattern: "host_execution"}}
	quiet := AskQuietDelta{ElevatedEffects: []api.ElevatedAccessEffect{api.ElevatedAccessEffectDirectNetwork}}
	options := []ApprovalOption{
		{Kind: ApprovalOptionCurrentAction, Authority: []ApprovalAuthorityDelta{{Kind: AuthorityCurrentAction, Grant: &grant}}},
		{Kind: ApprovalOptionLease, Disabled: true, Authority: []ApprovalAuthorityDelta{{Kind: AuthorityGrant, Grant: &grant}}},
		{Kind: ApprovalOptionLease, Authority: []ApprovalAuthorityDelta{{Kind: AuthorityGrant, Grant: &grant}}},
		{Kind: ApprovalOptionQuiet, Authority: []ApprovalAuthorityDelta{{Kind: AuthorityAskQuiet, AskQuiet: &quiet}}},
	}
	want := []api.ElevatedAccessEffect{api.ElevatedAccessEffectDirectNetwork, api.ElevatedAccessEffectHostExecution}
	if got := savedOptionElevatedEffects(options); !slices.Equal(got, want) {
		t.Fatalf("card effects = %v, want %v", got, want)
	}
	if got := wireApprovalPlan(&ApprovalPlan{Options: options}).ElevatedEffects; !slices.Equal(got, want) {
		t.Fatalf("wire card effects = %v, want %v", got, want)
	}
	if got := savedOptionElevatedEffects(options[:2]); len(got) != 0 {
		t.Fatalf("one-time and disabled choices advertised saved access: %v", got)
	}
}
