package toolexecution_test

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/capabilitygrants"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/tools"
)

// In every posture, a capability's standing says what a command requesting it
// then meets: a question, silent admission, or refusal.
func TestCapabilityStandingsMatchTheInvocation(t *testing.T) {
	testutil.RequireConfinement(t, confine.Available())
	executionFields := []string{"process_control", "credential_store", "host_execution"}
	never := true
	deny := []settings.ApprovalRule{{Category: settings.ApprovalCategoryTool, Pattern: "command", Effect: settings.ApprovalEffectDeny}}
	policies := map[string]settings.ApprovalConfig{
		"never ask": {NeverAsk: &never},
		"denied":    {Rules: deny},
	}
	for _, posture := range gate.AllPostures() {
		policies[string(posture)] = settings.ApprovalConfig{Posture: posture}
	}
	for name, policy := range policies {
		t.Run(name, func(t *testing.T) {
			admissiontest.Enable(t)
			store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "global.yaml"))
			testutil.FailErr(t, "create approval store", err)
			testutil.FailErr(t, "set policy", store.PutGlobal(policy))
			approvals := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
			boundary := sandbox.NewBoundary(fixtureSandboxConfig(), fixtureToolProfiles(t))
			registry := tools.NewDefaultRegistry()
			testutil.FailErr(t, "register command", registry.Register("command", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
				return "done", nil
			}))
			executor := toolexecution.NewExecutor(toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(boundary), approvals), registry, "implement")
			call := tools.ToolContext{
				Identity: tools.InvocationIdentity{SessionID: "chat", ToolCallID: "call", Agent: "implement"},
				Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: t.TempDir(), IsPrimary: true}}, ActiveRootID: "root"},
			}
			standing := func(field string) capabilitygrants.Standing {
				t.Helper()
				all, err := executor.Process.CapabilityStandings(t.Context(), call, toolcontract.CapabilityRequestFields())
				testutil.FailErr(t, "read standings", err)
				var fields []string
				var found capabilitygrants.Standing
				for _, s := range all {
					fields = append(fields, s.Field)
					if s.Field == field {
						found = s
					}
				}
				if !slices.Equal(fields, toolcontract.CapabilityRequestFields()) {
					t.Fatalf("fields = %q", fields)
				}
				return found
			}
			for _, field := range executionFields {
				manager := &asyncHITL{requested: make(chan struct{}, 4)}
				manager.approve()
				executor.Approvals.SetCheckpointManager(t.Context(), manager, approvals)
				before := standing(field)
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				_, err := executor.Invoke(ctx, "command", map[string]any{"command": "/usr/bin/id", "capability_request": map[string]any{field: true}}, call)
				cancel()
				asked := len(manager.requested) > 0
				if (before.State == capabilitygrants.StateDenied) != (err != nil) {
					t.Fatalf("%s: standing %+v, invocation returned %v", field, before, err)
				}
				if err != nil {
					continue
				}
				if before.State != capabilitygrants.StateRequestable || before.AskRequired == nil || *before.AskRequired != asked {
					t.Fatalf("%s: standing %+v, invocation asked %t", field, before, asked)
				}
				if !asked {
					continue
				}
				_, err = approvals.ApplyGrant(executionLease(t, manager.request, field))
				testutil.FailErr(t, "apply chat grant", err)
				if after := standing(field); after.State != capabilitygrants.StateGranted || after.Scope != hitl.ApprovalGrantScopeChat || *after.AskRequired {
					t.Fatalf("%s: standing with a chat grant = %+v", field, after)
				}
			}
		})
	}
}

// executionLease is the chat grant the card itself offered.
func executionLease(t *testing.T, request hitl.CheckpointRequest, field string) hitl.ApprovalGrant {
	t.Helper()
	plan, err := hitl.CompileCheckpointApprovalPlan(request)
	testutil.FailErr(t, "compile approval", err)
	for _, option := range plan.Options {
		for _, delta := range option.Authority {
			if delta.Grant != nil && delta.Grant.Scope == hitl.ApprovalGrantScopeChat && delta.Grant.Predicate.Pattern == field {
				return *delta.Grant
			}
		}
	}
	t.Fatalf("the %s card offers no chat grant", field)
	return hitl.ApprovalGrant{}
}

// A field the agent's tools do not accept is unsupported unless it is held.
func TestCapabilityStandingsFollowTheOfferedFields(t *testing.T) {
	admissiontest.Enable(t)
	executor := toolexecution.NewExecutor(nil, tools.NewDefaultRegistry(), "implement")
	call := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "chat"},
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: t.TempDir(), IsPrimary: true}}, ActiveRootID: "root"},
	}
	standings, err := executor.Process.CapabilityStandings(t.Context(), call, nil)
	testutil.FailErr(t, "read standings", err)
	for _, s := range standings {
		if s.State != capabilitygrants.StateUnsupported || s.Scope != "" || s.AskRequired != nil {
			t.Errorf("unoffered %s = %+v", s.Field, s)
		}
	}
}
