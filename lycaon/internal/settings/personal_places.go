package settings

import (
	"context"
	"slices"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// ClosedPersonalPlaces lists the person's own folders that stay closed to the
// programs of a call: those the sensitive-location gate would ask about now,
// with the answers and quiets of the chat.
func (g *RuleApprovalGate) ClosedPersonalPlaces(ctx context.Context, scope hitl.ActionScope) []string {
	if g == nil || g.store == nil {
		return nil
	}
	places := g.sources.Locations.PathsClosedToPrograms()
	if len(places) == 0 {
		return nil
	}
	action := hitl.ProposedAction{Scope: scope, Invocation: hitl.ActionInvocation{Tool: toolcontract.ToolCommand}}
	for _, folder := range scope.Folders {
		if folder.Area {
			continue
		}
		action.Execution.Contained.Roots = append(action.Execution.Contained.Roots, folder.Project, folder.Here)
	}
	policy := g.policyFor(ctx, action)
	return slices.DeleteFunc(places, func(place string) bool { return !g.asksAtPlace(policy, action, place) })
}

// asksAtPlace reports whether reading the place would raise the
// sensitive-location question. What another gate or a path rule says about the
// place is not an answer to it.
func (g *RuleApprovalGate) asksAtPlace(policy actionPolicy, action hitl.ProposedAction, place string) bool {
	if policy.promptsDisabled {
		return false
	}
	action.Invocation.Files, action.Invocation.ResolvedFiles = []string{place}, []string{place}
	action.Invocation.NativePathTargets = []hitl.NativePathTarget{{Path: place}}
	facts, _, _ := g.factsForAction(action, policy.config, policy.layers)
	facts.UserRules = nil
	verdict, decision := gate.Evaluate(facts, policy.config.Posture)
	if verdict != gate.Ask || !slices.Contains(decision.Gates(), api.GateSensitiveLocation) {
		return false
	}
	asked := slices.DeleteFunc(hitl.QuietSubjectsFromDecision(decision, nil, hitl.GrantKey(action).String()), func(subject hitl.QuietSubject) bool {
		return subject.Gate != api.GateSensitiveLocation
	})
	return len(asked) == 0 || slices.ContainsFunc(asked, func(subject hitl.QuietSubject) bool {
		_, quiet := g.AskQuietLive(action.Scope.ChatSession(), subject.Key)
		return !quiet
	})
}
