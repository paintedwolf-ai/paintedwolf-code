package promptrender

import (
	"fmt"
	"slices"

	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/skills"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

// toolEventTrigger returns the first offered tool that passes both
// catalog.ToolEvent.Skips and Ledger.ClaimToolEvent's loadable requirement.
func toolEventTrigger(cat turnload.Catalog, auth hoststate.TurnAuthority) string {
	deferred := auth.Plan.DeferredNames()
	for _, tool := range auth.Offered {
		if !cat.ToolEvent.Skips(tool) && slices.Contains(deferred, tool) {
			return tool
		}
	}
	return ""
}

// Exercise real turnload.Ledger transitions for tool-event claiming, second-call
// suppression, preload-vs-pointer standing state, and preload suppression without
// invoking template renderers.
func verifySkillInjections(
	label string,
	auth hoststate.TurnAuthority,
	admitted []skills.Skill,
	audit *SkillSurfaceAudit,
) {
	cat, err := turnload.LoadCatalog()
	if err != nil {
		audit.Violations = append(audit.Violations, fmt.Sprintf("%s: load turnload catalog: %v", label, err))
		return
	}
	const (
		sessID  = "sess-skill"
		request = "check host surface"
	)
	deferred := auth.Plan.DeferredNames()
	opening := turnload.TurnOpening{
		OpeningMessageID: "turn-1",
		Request:          request,
		Loadable:         deferred,
	}

	// Verify floor-only offered tools cannot claim a tool event, and a real
	// offered loadable non-skipped tool claims once and suppresses a second claim.
	eventLedger := turnload.NewLedger()
	eventLedger.BeginTurn(sessID, opening, turnload.Decision{})
	for _, tool := range auth.Offered {
		if !slices.Contains(deferred, tool) {
			if _, ok := eventLedger.ClaimToolEvent(sessID, tool); ok {
				audit.Violations = append(audit.Violations, fmt.Sprintf("%s: floor-only tool %s claimed tool event", label, tool))
			}
			break
		}
	}
	trigger := toolEventTrigger(cat, auth)
	if trigger != "" {
		gotReq, ok := eventLedger.ClaimToolEvent(sessID, trigger)
		if !ok || gotReq != request || eventLedger.Standing(sessID).ToolEvent != trigger {
			audit.Violations = append(audit.Violations, fmt.Sprintf("%s: loadable tool %s failed to claim tool event", label, trigger))
		}
		if _, again := eventLedger.ClaimToolEvent(sessID, trigger); again {
			audit.Violations = append(audit.Violations, fmt.Sprintf("%s: second tool event claim for %s was not suppressed", label, trigger))
		}
	}

	// Verify structured preload and pointer state and preload suppression on
	// representative admitted skills (including a resource-bearing skill if present).
	samples := []skills.Skill{admitted[0]}
	for _, sk := range admitted[1:] {
		if len(sk.Resources) > 0 {
			samples = append(samples, sk)
			break
		}
	}
	for _, sk := range samples {
		preloadLedger := turnload.NewLedger()
		preloadLedger.BeginTurn(sessID, opening, turnload.Decision{})
		preloadLedger.SetPreload(sessID, &turnload.SkillPreload{
			Name:      sk.Name,
			Tool:      trigger,
			Resources: sk.Resources,
		})
		standing := preloadLedger.Standing(sessID)
		if standing.Skill == nil || standing.Skill.Name != sk.Name || !slices.Equal(standing.Skill.Resources, sk.Resources) || standing.Pointer != nil {
			audit.Violations = append(audit.Violations, fmt.Sprintf("%s: preload state mismatch for %s", label, sk.Name))
		} else {
			audit.PreloadProcedureChecks++
		}
		if trigger != "" {
			if _, ok := preloadLedger.ClaimToolEvent(sessID, trigger); ok {
				audit.Violations = append(audit.Violations, fmt.Sprintf("%s: existing preload for %s did not suppress tool event %s", label, sk.Name, trigger))
			}
		}

		ptrLedger := turnload.NewLedger()
		ptrLedger.BeginTurn(sessID, opening, turnload.Decision{})
		ptrLedger.SetPointer(sessID, &turnload.SkillRank{Name: sk.Name})
		ptrStanding := ptrLedger.Standing(sessID)
		if ptrStanding.Pointer == nil || ptrStanding.Pointer.Name != sk.Name || ptrStanding.Skill != nil {
			audit.Violations = append(audit.Violations, fmt.Sprintf("%s: pointer state mismatch for %s", label, sk.Name))
		} else {
			audit.PreloadPointerChecks++
		}
	}
}
