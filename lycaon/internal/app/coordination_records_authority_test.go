package app

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/app/configuration"
	"github.com/lycaon/lycaon/internal/app/execution"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/orchestration/orchestrationtest"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/workeradmission"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/toolhost"
)

type coordEvalStubGate struct {
	hitl.ApprovalGate
	lastAction hitl.ProposedAction
	res        *hitl.ApprovalResult
	err        error
}

func (g *coordEvalStubGate) Evaluate(_ context.Context, action hitl.ProposedAction) (*hitl.ApprovalResult, error) {
	g.lastAction = action
	return g.res, g.err
}

func TestEvaluateCoordinationRuleDistinguishesToolDenyAndBackendErrors(t *testing.T) {
	ctx := t.Context()
	scope := hitl.ActionScope{ProjectID: "p1", SessionID: "s1", RootSessionID: "s1"}

	// 1. Nil gate fails closed as ErrCoordinationAuthorityUnavailable.
	if _, err := evaluateCoordinationRule(ctx, nil, scope); !errors.Is(err, workeradmission.ErrCoordinationAuthorityUnavailable) {
		t.Fatalf("nil gate = %v, want ErrCoordinationAuthorityUnavailable", err)
	}

	// 2. Backend error is classified as ErrCoordinationAuthorityUnavailable wrapping cause.
	backendErr := errors.New("db locked")
	stub := &coordEvalStubGate{err: backendErr}
	if _, err := evaluateCoordinationRule(ctx, stub, scope); !errors.Is(err, workeradmission.ErrCoordinationAuthorityUnavailable) || !errors.Is(err, backendErr) {
		t.Fatalf("backend err = %v, want ErrCoordinationAuthorityUnavailable wrapping %v", err, backendErr)
	}
	if stub.lastAction.Invocation.Tool != "" {
		t.Fatalf("Invocation.Tool = %q, want empty so tool-category rules cannot match", stub.lastAction.Invocation.Tool)
	}

	// 3. Tool-category deny rule is ignored (not misclassified as records:coordination denial).
	stub.err = nil
	stub.res = &hitl.ApprovalResult{
		Denied: true,
		MatchedRules: []hitl.ApprovalRuleMatch{
			{Category: string(settings.ApprovalCategoryTool), Pattern: "task", Effect: string(settings.ApprovalEffectDeny), UnitID: "approvals/rules/deny-task"},
		},
	}
	if got, err := evaluateCoordinationRule(ctx, stub, scope); err != nil || got != nil {
		t.Fatalf("tool deny rule = (%+v, %v), want (nil, nil)", got, err)
	}

	// 4. Records:coordination deny rule is returned with its rule identity.
	stub.res = &hitl.ApprovalResult{
		Denied: true,
		MatchedRules: []hitl.ApprovalRuleMatch{
			{Category: string(settings.ApprovalCategoryRecords), Pattern: "coordination", Effect: string(settings.ApprovalEffectDeny), UnitID: "approvals/rules/deny-coord", Scope: "project"},
		},
	}
	got, err := evaluateCoordinationRule(ctx, stub, scope)
	if err != nil || got == nil || got.Asks || got.RuleName() != "approvals/rules/deny-coord" || got.Scope != "project" {
		t.Fatalf("records deny rule = (%+v, %v), want approvals/rules/deny-coord", got, err)
	}

	// 5. A records:coordination ask rule is returned as one that asks.
	stub.res = &hitl.ApprovalResult{MatchedRules: []hitl.ApprovalRuleMatch{
		{Category: string(settings.ApprovalCategoryRecords), Pattern: "coordination", Effect: string(settings.ApprovalEffectAsk), UnitID: "approvals/rules/ask-coord", Scope: "device"},
	}}
	got, err = evaluateCoordinationRule(ctx, stub, scope)
	if err != nil || got == nil || !got.Asks || got.RuleName() != "approvals/rules/ask-coord" || got.Scope != "device" {
		t.Fatalf("records ask rule = (%+v, %v), want approvals/rules/ask-coord asking", got, err)
	}
}

func TestResolveSessionToolProfileDefaultsToCoordinator(t *testing.T) {
	b := &serveBuilder{
		agents: configuration.Agents{Registry: orchestrationtest.Registry(t)},
	}
	profile, ok := b.resolveSessionToolProfile(t.Context(), "")
	if !ok || profile == "" {
		t.Fatalf("resolveSessionToolProfile = (%q, %t), want non-empty coordinator profile", profile, ok)
	}
	if _, ok := (&serveBuilder{}).resolveSessionToolProfile(t.Context(), ""); ok {
		t.Fatal("nil registry must return ok=false")
	}
}

func TestCoordinationRecordsAuthorityWiringClosures(t *testing.T) {
	ctx := t.Context()
	boundary := sandbox.NewBoundary(sandbox.Config{}, nil)
	boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile {
		return []sandbox.ToolProfile{
			{ID: "coordinator", Tools: map[string]bool{"task": true}, Records: recordrelations.Kinds()},
			{ID: "no_coord", Tools: map[string]bool{"task": true}, Records: []recordrelations.Kind{recordrelations.SessionKind}},
		}
	})
	defer boundary.SetProfileSource(nil)

	b := &serveBuilder{
		agents:    configuration.Agents{Registry: orchestrationtest.Registry(t)},
		execution: execution.Runtime{Host: &toolhost.Runtime{Boundary: boundary}},
	}
	gate := b.coordinationRecordsAuthority()
	if gate == nil {
		t.Fatal("coordinationRecordsAuthority returned no gate")
	}
	if _, err := gate.CheckRule(ctx, "p1", "s1", "s1"); !errors.Is(err, workeradmission.ErrCoordinationAuthorityUnavailable) {
		t.Fatalf("nil authority CheckRule = %v, want ErrCoordinationAuthorityUnavailable", err)
	}
	if allowed, ok := gate.ProfileAllowsCoordination(ctx, "s1", "coordinator"); !ok || !allowed {
		t.Fatalf("ProfileAllowsCoordination(coordinator) = (%t, %t), want (true, true)", allowed, ok)
	}
	if allowed, ok := gate.ProfileAllowsCoordination(ctx, "s1", "no_coord"); !ok || allowed {
		t.Fatalf("ProfileAllowsCoordination(no_coord) = (%t, %t), want (false, true)", allowed, ok)
	}
	if _, ok := gate.ProfileAllowsCoordination(ctx, "s1", "missing_profile"); ok {
		t.Fatal("ProfileAllowsCoordination(missing_profile) returned ok=true")
	}
	if prof, ok := gate.ResolveAgentProfile("repo-researcher"); !ok || prof == "" {
		t.Fatalf("ResolveAgentProfile(repo-researcher) = (%q, %t), want non-empty", prof, ok)
	}
	if _, ok := gate.ResolveAgentProfile("unknown-agent"); ok {
		t.Fatal("ResolveAgentProfile(unknown-agent) returned ok=true")
	}
}
