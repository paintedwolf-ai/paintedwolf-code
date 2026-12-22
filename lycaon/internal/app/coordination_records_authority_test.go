package app

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/app/boards"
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
			{ID: "coordinator", Tools: map[string]bool{"task": true}, Records: recordrelations.Kinds},
			{ID: "no_coord", Tools: map[string]bool{"task": true}, Records: []recordrelations.Kind{recordrelations.SessionKind}},
		}
	})
	defer boundary.SetProfileSource(nil)

	b := &serveBuilder{
		agents:    configuration.Agents{Registry: orchestrationtest.Registry(t)},
		boards:    &boards.Runtime{},
		execution: execution.Runtime{Host: &toolhost.Runtime{Boundary: boundary}},
	}
	gate, tracker := b.coordinationRecordsAuthority()
	if gate == nil || tracker == nil {
		t.Fatal("coordinationRecordsAuthority returned nil gate or tracker")
	}
	if _, err := gate.CheckRuleDenial(ctx, "p1", "s1", "s1", "task"); !errors.Is(err, workeradmission.ErrCoordinationAuthorityUnavailable) {
		t.Fatalf("nil authority CheckRuleDenial = %v, want ErrCoordinationAuthorityUnavailable", err)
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
