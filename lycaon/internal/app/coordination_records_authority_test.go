package app

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/app/configuration"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/orchestration/orchestrationtest"
	"github.com/lycaon/lycaon/internal/session/workeradmission"
	"github.com/lycaon/lycaon/internal/settings"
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

func TestEvaluateCoordinationRuleDenialDistinguishesToolDenyAndBackendErrors(t *testing.T) {
	ctx := t.Context()

	// 1. Nil gate fails closed as ErrCoordinationAuthorityUnavailable.
	if _, err := evaluateCoordinationRuleDenial(ctx, nil, "p1", "s1", "s1"); !errors.Is(err, workeradmission.ErrCoordinationAuthorityUnavailable) {
		t.Fatalf("nil gate = %v, want ErrCoordinationAuthorityUnavailable", err)
	}

	// 2. Backend error is classified as ErrCoordinationAuthorityUnavailable wrapping cause.
	backendErr := errors.New("db locked")
	stub := &coordEvalStubGate{err: backendErr}
	if _, err := evaluateCoordinationRuleDenial(ctx, stub, "p1", "s1", "s1"); !errors.Is(err, workeradmission.ErrCoordinationAuthorityUnavailable) || !errors.Is(err, backendErr) {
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
	if got, err := evaluateCoordinationRuleDenial(ctx, stub, "p1", "s1", "s1"); err != nil || got != nil {
		t.Fatalf("tool deny rule = (%+v, %v), want (nil, nil)", got, err)
	}

	// 4. Records:coordination deny rule is returned with its rule identity.
	stub.res = &hitl.ApprovalResult{
		Denied: true,
		MatchedRules: []hitl.ApprovalRuleMatch{
			{Category: string(settings.ApprovalCategoryRecords), Pattern: "coordination", Effect: string(settings.ApprovalEffectDeny), UnitID: "approvals/rules/deny-coord", Scope: "project"},
		},
	}
	got, err := evaluateCoordinationRuleDenial(ctx, stub, "p1", "s1", "s1")
	if err != nil || got == nil || got.RuleName() != "approvals/rules/deny-coord" || got.Scope != "project" {
		t.Fatalf("records deny rule = (%+v, %v), want approvals/rules/deny-coord", got, err)
	}
}

func TestResolveSessionToolProfileDefaultsToCoordinator(t *testing.T) {
	b := &serveBuilder{
		agents: &configuration.Agents{Registry: orchestrationtest.Registry(t)},
	}
	profile, ok := b.resolveSessionToolProfile(t.Context(), "")
	if !ok || profile == "" {
		t.Fatalf("resolveSessionToolProfile = (%q, %t), want non-empty coordinator profile", profile, ok)
	}
}
