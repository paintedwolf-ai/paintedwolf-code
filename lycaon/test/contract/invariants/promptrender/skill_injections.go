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

// Exercise real turnload.Ledger lifecycle transitions across turns on one ledger:
// floor-only tools cannot claim events, an opening preload suppresses claims,
// the next turn clears the preload and allows a qualifying event (suppressing a
// second claim), and pointer/claim state does not leak to a subsequent turn.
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
	trigger := toolEventTrigger(cat, auth)
	ledger := turnload.NewLedger()

	// Verify no floor-only offered tool can claim a tool event.
	ledger.BeginTurn(sessID, turnload.TurnOpening{
		OpeningMessageID: "turn-floor",
		Request:          request,
		Loadable:         deferred,
	}, turnload.Decision{})
	for _, tool := range auth.Offered {
		if !slices.Contains(deferred, tool) {
			if _, ok := ledger.ClaimToolEvent(sessID, tool); ok {
				audit.Violations = append(audit.Violations, fmt.Sprintf("%s: floor-only tool %s claimed tool event", label, tool))
			}
		}
	}

	// Exercise every admitted skill across multi-turn lifecycle transitions on one ledger.
	for i, sk := range admitted {
		ledger.BeginTurn(sessID, turnload.TurnOpening{
			OpeningMessageID: fmt.Sprintf("turn-%d-preload", i),
			Request:          request,
			Loadable:         deferred,
		}, turnload.Decision{})
		beforePreload := ledger.Standing(sessID)
		if beforePreload.Skill != nil || beforePreload.Pointer != nil || beforePreload.ToolEvent != "" {
			audit.Violations = append(audit.Violations, fmt.Sprintf("%s: turn %d leaked prior standing state before preload for %s", label, i, sk.Name))
		}
		ledger.SetPreload(sessID, &turnload.SkillPreload{
			Name:      sk.Name,
			Tool:      trigger,
			Resources: sk.Resources,
		})
		standing := ledger.Standing(sessID)
		if standing.Skill == nil || standing.Skill.Name != sk.Name || !slices.Equal(standing.Skill.Resources, sk.Resources) || standing.Pointer != nil {
			audit.Violations = append(audit.Violations, fmt.Sprintf("%s: preload state mismatch for %s", label, sk.Name))
		} else {
			audit.PreloadProcedureChecks++
		}
		if trigger != "" {
			if _, ok := ledger.ClaimToolEvent(sessID, trigger); ok {
				audit.Violations = append(audit.Violations, fmt.Sprintf("%s: opening preload for %s did not suppress tool event %s", label, sk.Name, trigger))
			}
		}

		// Next turn clears opening preload, allows a qualifying tool event once,
		// suppresses a second claim, and records a skill pointer for the turn.
		ledger.BeginTurn(sessID, turnload.TurnOpening{
			OpeningMessageID: fmt.Sprintf("turn-%d-event", i),
			Request:          request,
			Loadable:         deferred,
		}, turnload.Decision{})
		afterPreload := ledger.Standing(sessID)
		if afterPreload.Skill != nil || afterPreload.Pointer != nil || afterPreload.ToolEvent != "" {
			audit.Violations = append(audit.Violations, fmt.Sprintf("%s: next turn did not clear preload state for %s", label, sk.Name))
		}
		if trigger != "" {
			gotReq, ok := ledger.ClaimToolEvent(sessID, trigger)
			if !ok || gotReq != request || ledger.Standing(sessID).ToolEvent != trigger {
				audit.Violations = append(audit.Violations, fmt.Sprintf("%s: loadable tool %s failed to claim tool event after preload cleared (%s)", label, trigger, sk.Name))
			}
			if _, again := ledger.ClaimToolEvent(sessID, trigger); again {
				audit.Violations = append(audit.Violations, fmt.Sprintf("%s: second tool event claim for %s was not suppressed (%s)", label, trigger, sk.Name))
			}
		}
		ledger.SetPointer(sessID, &turnload.SkillRank{Name: sk.Name})
		ptrStanding := ledger.Standing(sessID)
		if ptrStanding.Pointer == nil || ptrStanding.Pointer.Name != sk.Name || ptrStanding.Skill != nil {
			audit.Violations = append(audit.Violations, fmt.Sprintf("%s: pointer state mismatch for %s", label, sk.Name))
		} else {
			audit.PreloadPointerChecks++
		}
	}

	// Verify pointer and claim state from the final turn cannot leak into a subsequent turn.
	ledger.BeginTurn(sessID, turnload.TurnOpening{
		OpeningMessageID: "turn-after",
		Request:          request,
		Loadable:         deferred,
	}, turnload.Decision{})
	finalStanding := ledger.Standing(sessID)
	if finalStanding.Skill != nil || finalStanding.Pointer != nil || finalStanding.ToolEvent != "" {
		audit.Violations = append(audit.Violations, fmt.Sprintf("%s: pointer or claim state leaked into subsequent turn", label))
	}
}
