//go:build integration

package toolexecution_test

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// Exercise installed task authority through policy composition, without NeverAsk.
// Grant minting and handler permit consumption have separate real-Invoke coverage.
func TestTaskCapabilityPreservesLivePolicyAndScope(t *testing.T) {
	for _, satisfied := range []bool{false, true} {
		t.Run(fmt.Sprintf("boundary-satisfied-%t", satisfied), func(t *testing.T) {
			stageApprovals(t, settings.ApprovalEffectAsk)
			root := t.TempDir()
			store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "global.yaml"))
			testutil.FailErr(t, "create policy store", err)
			approvals := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
			_, err = approvals.ApplyGrant(hitl.ApprovalGrant{
				ID: "task-host-permission", Scope: hitl.ApprovalGrantScopeChat,
				ProjectID: "project", ChatSessionID: "task",
				Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryExecutionCapability, Pattern: "host_execution"},
			})
			testutil.FailErr(t, "install task capability", err)
			boundary := sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{{ID: "implement", Tools: map[string]bool{"command": true}}})
			engine := toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(boundary), approvals)
			action := platform.PolicyContext{
				ProfileID: "implement", ToolName: "command", ProjectDir: root, ProjectID: "project", SessionID: "task",
				ToolArgs: map[string]any{"command": "printf fixture"}, ConfineRequest: confine.Request{HostExecution: true},
				BoundaryApprovalSatisfied: satisfied,
			}
			for _, phase := range []struct {
				name         string
				rule         []settings.ApprovalRule
				session      string
				blocked, ask bool
			}{
				{name: "covered", session: "task"},
				{name: "unrelated-deny", session: "task", rule: []settings.ApprovalRule{{Category: settings.ApprovalCategoryTool, Pattern: "edit", Effect: settings.ApprovalEffectDeny}}},
				{name: "matching-deny", session: "task", rule: []settings.ApprovalRule{{Category: settings.ApprovalCategoryTool, Pattern: "command", Effect: settings.ApprovalEffectDeny}}, blocked: true},
				{name: "recovery", session: "task"},
				{name: "independent-ask", session: "task", rule: []settings.ApprovalRule{{Category: settings.ApprovalCategoryTool, Pattern: "command", Effect: settings.ApprovalEffectAsk}}, ask: true},
				{name: "foreign-task", session: "other-task", ask: true},
				{name: "original-task-still-covered", session: "task"},
			} {
				t.Run(phase.name, func(t *testing.T) {
					testutil.FailErr(t, "change live project policy", store.PutProject(root, settings.ApprovalConfig{Rules: phase.rule}))
					action.SessionID = phase.session
					decision, err := engine.Evaluate(t.Context(), action)
					testutil.FailErr(t, "evaluate granted capability with live policy", err)
					if decision == nil || decision.Blocked != phase.blocked || decision.RequiresApproval != phase.ask || decision.Allowed != (!phase.blocked && !phase.ask) {
						t.Fatalf("wrong policy disposition: %+v", decision)
					}
					if phase.blocked && decision.RejectCode != policycode.ApprovalRuleDenied {
						t.Fatalf("deny enforcement identity lost: %+v", decision)
					}
					if phase.name == "independent-ask" && (decision.Approval == nil || decision.Approval.Decision == nil || decision.Approval.Decision.Primary != api.GateUserRule) {
						t.Fatalf("independent user rule lost: %+v", decision)
					}
				})
			}
		})
	}
}

// The real gate owns reviewed-reason coverage; the supplied detection is a
// structured producer fact, not a simulated gate verdict or an OS-boundary claim.
type reviewDetectionSource struct{ matches []hitl.DetectionMatch }

func (s reviewDetectionSource) ActionMatches(hitl.ProposedAction, gate.Posture) []hitl.DetectionMatch {
	return s.matches
}

func TestCurrentReviewTracksDetectionEffectsRatherThanCorrelation(t *testing.T) {
	stageApprovals(t, settings.ApprovalEffectAsk)
	root := t.TempDir()
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "global.yaml"))
	testutil.FailErr(t, "create review policy store", err)
	match := hitl.DetectionMatch{PackID: "fixture", RuleID: "same-rule", RuleTitle: "Declared local effect", Level: "high", Local: true, Tagged: true, CorrelationID: "first"}
	sources := settingstest.EmptySources()
	sources.Detections = func() settings.DetectionSource { return reviewDetectionSource{matches: []hitl.DetectionMatch{match}} }
	approvals := settings.NewRuleApprovalGate(store, sources)
	args := map[string]any{"command": "printf fixture"}
	req := confine.Request{Roots: []string{root}}
	tc := tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "task", ToolCallID: "call"}, Invocation: tools.Invocation{ID: "child"}, Effects: tools.InvocationEffects{CanonicalArgs: args}}
	action := hitl.ProposedAction{
		Scope:      hitl.ActionScope{SessionID: "task", ProjectDir: root},
		Invocation: hitl.ActionInvocation{Tool: "command", Args: args, ActionID: tc.EffectActionID()},
		Execution:  hitl.ActionExecution{Contained: hitl.Contained{FSJailed: true, Egress: hitl.ContainedEgressProxy}},
	}
	pending, err := approvals.Evaluate(t.Context(), action)
	testutil.FailErr(t, "evaluate first detection", err)
	if pending == nil || !pending.Required() || pending.Gate() != api.GateAuthorityMisuse {
		t.Fatalf("fixture did not require detection review: %+v", pending)
	}
	tc.RecordCurrentActionReview(args, req, action, pending)
	for _, phase := range []struct {
		name               string
		changedEffect, ask bool
	}{
		{name: "unchanged"}, {name: "correlation-only"}, {name: "same-rule-changed-effect", changedEffect: true, ask: true},
	} {
		t.Run(phase.name, func(t *testing.T) {
			match.CorrelationID = phase.name
			match.Unrecoverable = phase.changedEffect
			action.Invocation.CurrentActionReview = tc.CurrentActionReview(args, req)
			result, err := approvals.Evaluate(t.Context(), action)
			testutil.FailErr(t, "reevaluate structured detection", err)
			if result == nil || result.Required() != phase.ask || result.Denied {
				t.Fatalf("wrong reviewed-effect disposition: %+v", result)
			}
			if phase.ask {
				if result.Gate() != api.GateAuthorityMisuse {
					t.Fatalf("changed effect lost its review reason: %+v", result)
				}
				tc.RecordCurrentActionReview(args, req, action, result)
			}
		})
	}
	action.Invocation.CurrentActionReview = tc.CurrentActionReview(args, req)
	result, err := approvals.Evaluate(t.Context(), action)
	testutil.FailErr(t, "evaluate newly reviewed effect", err)
	if result == nil || !result.AutoApproved() {
		t.Fatalf("reviewed new effect asked again: %+v", result)
	}
}

// An approval holds for the rules and the files it named. The severity of a rule
// it named never decides whether another one is asked.
func TestAnAnsweredRuleNeverHidesAnother(t *testing.T) {
	stageApprovals(t, settings.ApprovalEffectAsk)
	root := t.TempDir()
	rule := func(id, level string) hitl.DetectionMatch {
		return hitl.DetectionMatch{PackID: "fixture", RuleID: id, RuleTitle: id, Level: level, Local: true, Tagged: true}
	}
	severe, equal, mild := rule("severe", "critical"), rule("equal", "critical"), rule("mild", "high")
	first := hitl.NativePathTarget{Path: filepath.Join(root, "first"), Write: true}
	second := hitl.NativePathTarget{Path: filepath.Join(root, "second"), Write: true}
	type step struct {
		rules []hitl.DetectionMatch
		files []hitl.NativePathTarget
	}
	for _, tc := range []struct {
		name            string
		approved, later step
		asks            bool
	}{
		{"same rule and file", step{[]hitl.DetectionMatch{severe}, []hitl.NativePathTarget{first}}, step{[]hitl.DetectionMatch{severe}, []hitl.NativePathTarget{first}}, false},
		{"milder rule comes up", step{[]hitl.DetectionMatch{severe}, []hitl.NativePathTarget{first}}, step{[]hitl.DetectionMatch{severe, mild}, []hitl.NativePathTarget{first}}, true},
		{"equal rule comes up", step{[]hitl.DetectionMatch{severe}, []hitl.NativePathTarget{first}}, step{[]hitl.DetectionMatch{severe, equal}, []hitl.NativePathTarget{first}}, true},
		{"one of two named rules remains", step{[]hitl.DetectionMatch{severe, mild}, []hitl.NativePathTarget{first}}, step{[]hitl.DetectionMatch{mild}, []hitl.NativePathTarget{first}}, false},
		{"same rule on another file", step{[]hitl.DetectionMatch{severe}, []hitl.NativePathTarget{first}}, step{[]hitl.DetectionMatch{severe}, []hitl.NativePathTarget{second}}, true},
		{"another name in the project", step{[]hitl.DetectionMatch{severe}, []hitl.NativePathTarget{{Path: "saved", Write: true}}}, step{[]hitl.DetectionMatch{severe}, []hitl.NativePathTarget{{Path: "notes.txt", Write: true}}}, true},
		{"one of two named files remains", step{[]hitl.DetectionMatch{severe}, []hitl.NativePathTarget{first, second}}, step{[]hitl.DetectionMatch{severe}, []hitl.NativePathTarget{second}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "global.yaml"))
			testutil.FailErr(t, "create review policy store", err)
			var matches []hitl.DetectionMatch
			sources := settingstest.EmptySources()
			sources.Detections = func() settings.DetectionSource { return reviewDetectionSource{matches: matches} }
			approvals := settings.NewRuleApprovalGate(store, sources)
			args := map[string]any{"command": "printf fixture"}
			req := confine.Request{Roots: []string{root}}
			call := tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "task", ToolCallID: "call"}, Invocation: tools.Invocation{ID: "child"}, Effects: tools.InvocationEffects{CanonicalArgs: args}}
			evaluate := func(s step) (hitl.ProposedAction, *hitl.ApprovalResult) {
				t.Helper()
				matches = s.rules
				action := hitl.ProposedAction{
					Scope:      hitl.ActionScope{SessionID: "task", ProjectDir: root},
					Invocation: hitl.ActionInvocation{Tool: "command", Args: args, ActionID: call.EffectActionID(), NativePathTargets: s.files, CurrentActionReview: call.CurrentActionReview(args, req)},
					Execution:  hitl.ActionExecution{Contained: hitl.Contained{FSJailed: true, Egress: hitl.ContainedEgressProxy}},
				}
				if call.CurrentActionReview(args, req) != nil {
					action.Invocation.CurrentActionReview.ActionKey = hitl.ActionKeyForCurrentReview(action)
				}
				result, err := approvals.Evaluate(t.Context(), action)
				testutil.FailErr(t, "evaluate the action", err)
				return action, result
			}
			action, result := evaluate(tc.approved)
			if !result.Required() || len(result.Detections) != len(tc.approved.rules) {
				t.Fatalf("the approval must name every rule: %+v", result)
			}
			call.RecordCurrentActionReview(args, req, action, result)
			if _, result = evaluate(tc.later); result.Required() != tc.asks {
				t.Fatalf("asked again = %t, want %t: %+v", result.Required(), tc.asks, result)
			}
		})
	}
}

// Reviewing a policy reason cannot replace the launch capability's own binding.
func TestCurrentReviewCannotReplaceExecutionPermit(t *testing.T) {
	for _, capability := range []string{"host_execution", "process_control", "credential_store"} {
		t.Run(capability, func(t *testing.T) {
			admissiontest.Enable(t)
			stageApprovals(t, settings.ApprovalEffectAsk)
			root := t.TempDir()
			store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "global.yaml"))
			testutil.FailErr(t, "create capability review store", err)
			approvals := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
			args := map[string]any{"command": "printf fixture"}
			req := confine.Request{Roots: []string{root}, HostExecution: capability == "host_execution", ProcessControl: capability == "process_control", CredentialStore: capability == "credential_store"}
			tc := tools.ToolContext{
				Identity: tools.InvocationIdentity{SessionID: "task", ToolCallID: "call"}, Invocation: tools.Invocation{ID: "child"},
				Effects:   tools.InvocationEffects{CanonicalArgs: args},
				Execution: tools.InvocationExecution{HostExecution: req.HostExecution, ProcessControl: req.ProcessControl, CredentialStore: req.CredentialStore},
			}
			action := hitl.ProposedAction{
				Scope:      hitl.ActionScope{SessionID: "task", ProjectDir: root},
				Invocation: hitl.ActionInvocation{Tool: "command", Args: args, ActionID: tc.EffectActionID()},
				Execution:  hitl.ActionExecution{Contained: hitl.ContainedForRequest(req), ExecutionBoundaryDigest: tools.ExecutionBoundaryDigest(req)},
			}
			pending, err := approvals.Evaluate(t.Context(), action)
			testutil.FailErr(t, "evaluate unbound execution capability", err)
			if pending == nil || !pending.Required() || pending.Gate() != api.GateUnobservedChannel {
				t.Fatalf("unbound capability did not require its review: %+v", pending)
			}
			tc.RecordCurrentActionReview(args, req, action, pending)
			action.Invocation.CurrentActionReview = tc.CurrentActionReview(args, req)
			result, err := approvals.Evaluate(t.Context(), action)
			testutil.FailErr(t, "evaluate review without execution permit", err)
			if result == nil || !result.Required() || result.Denied {
				t.Fatalf("review receipt replaced the execution permit: %+v", result)
			}
			tc.StampExecutionApproval(args, action)
			action.Execution.AuthorizedExecutionCapabilities = tc.AuthorizedExecutionCapabilities(args, req)
			result, err = approvals.Evaluate(t.Context(), action)
			testutil.FailErr(t, "evaluate bound reviewed capability", err)
			if result == nil || !result.AutoApproved() {
				t.Fatalf("bound capability still asked for its own authority: %+v", result)
			}
		})
	}
}
