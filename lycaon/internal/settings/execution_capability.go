package settings

import (
	"fmt"
	"slices"
	"time"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/pkg/api"
)

func (g *RuleApprovalGate) executionCapabilityCovers(action hitl.ProposedAction) bool {
	capabilities := hitl.ExecutionCapabilitiesForAction(action)
	if len(capabilities) == 0 {
		return false
	}
	var live []hitl.ApprovalGrant
	if g.grants != nil {
		live = g.grants.live(action.Scope.ChatSession())
	}
	now := time.Now()
	for _, capability := range capabilities {
		allowing := []string{capability}
		if spec, ok := hitl.ExecutionCapabilitySpecFor(capability); ok && spec.Within != "" {
			allowing = append(allowing, string(spec.Within))
		}
		if slices.ContainsFunc(action.Execution.AuthorizedExecutionCapabilities, func(authorized string) bool { return slices.Contains(allowing, authorized) }) {
			continue
		}
		if !slices.ContainsFunc(live, func(grant hitl.ApprovalGrant) bool {
			return grant.Predicate.Category == hitl.ApprovalGrantCategoryExecutionCapability &&
				slices.Contains(allowing, grant.Predicate.Pattern) &&
				grant.Scope == hitl.ApprovalGrantScopeChat &&
				grant.ProjectID == action.Scope.ProjectID &&
				grant.ChatSessionID == action.Scope.ChatSession() &&
				namesUnheldRules(grant, capability, action) &&
				(grant.ExpiresAt == nil || grant.ExpiresAt.After(now))
		}) {
			return false
		}
	}
	return true
}

// namesUnheldRules reports whether the card of an approval to leave the sandbox
// named every path rule that will not hold. A rule added later asks again.
func namesUnheldRules(grant hitl.ApprovalGrant, capability string, action hitl.ProposedAction) bool {
	return capability != string(hitl.ExecutionCapabilityHostExecution) ||
		!slices.ContainsFunc(action.Execution.Contained.UnheldPathRules, func(rule string) bool {
			return !slices.Contains(grant.Witness.UnheldPathRules, rule)
		})
}

func executionCapabilityDecision(result *hitl.ApprovalResult) bool {
	if result == nil || result.Decision == nil {
		return false
	}
	return result.Decision.IsExecutionBoundary()
}

func (g *RuleApprovalGate) executionCapabilityOffers(action hitl.ProposedAction, result *hitl.ApprovalResult, ownsCard bool, group string) []hitl.ApprovalGrantOffer {
	capability := hitl.ExecutionCapabilityForAction(action)
	reuse := gate.Reuse{Shape: gate.ReusePredicate, Scope: gate.ScopeChat, DayCarrier: gate.ScopeChat}
	offers := g.grantOffersForPredicate(action, ApprovalRule{Category: ApprovalCategory(hitl.ApprovalGrantCategoryExecutionCapability), Pattern: capability}, ownsCard, reuse, group)
	for i := range offers {
		offer := &offers[i]

		// Independent gates require a separate exact-action grant.
		if len(result.Decision.Gates()) > 1 || result.Decision.Primary != api.GateUnobservedChannel {
			exact := hitl.ExactActionOfferAtScope(action, hitl.ApprovalGrantScopeChat)
			if offer.TTLSeconds > 0 {
				exact = hitl.DayRung(exact)
			}
			offer.Authority = []hitl.ApprovalAuthorityDelta{{Kind: hitl.AuthorityGrant, Grant: &offer.Grant, TTLSeconds: offer.TTLSeconds}, {Kind: hitl.AuthorityGrant, Grant: &exact.Grant, TTLSeconds: exact.TTLSeconds}}
		}
	}
	return offers
}

func validateExecutionCapabilityGrant(grant hitl.ApprovalGrant) error {
	if grant.Scope != hitl.ApprovalGrantScopeChat || grant.ChatSessionID == "" || hitl.ExecutionCapabilityCoverage(grant.Predicate.Pattern) == "" {
		return fmt.Errorf("execution capability requires a recognized chat-scoped permission")
	}
	return nil
}
