package promptrender

import (
	"context"
	"fmt"
	"slices"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/skills"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

// toolEventTrigger returns the first offered tool that passes both
// catalog.ToolEvent.Skips and Ledger.ClaimToolEvent's loadable requirement.
// When no deferred tool is currently offered, it selects the first qualifying
// deferred tool from the plan (modeling a turn that loads a deferred tool first).
func toolEventTrigger(cat turnload.Catalog, auth hoststate.TurnAuthority) string {
	deferred := auth.Plan.DeferredNames()
	for _, tool := range auth.Offered {
		if !cat.ToolEvent.Skips(tool) && slices.Contains(deferred, tool) {
			return tool
		}
	}
	for _, tool := range deferred {
		if !cat.ToolEvent.Skips(tool) {
			return tool
		}
	}
	return ""
}

// Exercise real turnload.Ledger lifecycle transitions across turns on one ledger:
// floor-only tools cannot claim events, a skill named at the opening suppresses
// claims, the next turn clears it and allows a qualifying event (suppressing a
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
			OpeningMessageID: fmt.Sprintf("turn-%d-opening", i),
			Request:          request,
			Loadable:         deferred,
		}, turnload.Decision{})
		if before := ledger.Standing(sessID); before.Pointer != nil || before.ToolEvent != "" {
			audit.Violations = append(audit.Violations, fmt.Sprintf("%s: turn %d leaked prior standing state before naming %s", label, i, sk.Name))
		}
		ledger.SetPointer(sessID, &turnload.SkillPointer{Name: sk.Name, Purpose: sk.Description})
		if named := ledger.Standing(sessID).Pointer; named == nil || named.Name != sk.Name || named.Purpose != sk.Description {
			audit.Violations = append(audit.Violations, fmt.Sprintf("%s: opening pointer mismatch for %s", label, sk.Name))
		} else {
			audit.OpeningPointerChecks++
		}
		if trigger != "" {
			if _, ok := ledger.ClaimToolEvent(sessID, trigger); ok {
				audit.Violations = append(audit.Violations, fmt.Sprintf("%s: opening choice of %s did not suppress tool event %s", label, sk.Name, trigger))
			}
		}

		// Next turn clears the opening choice, allows a qualifying tool event once,
		// suppresses a second claim, and records a skill pointer for the turn.
		ledger.BeginTurn(sessID, turnload.TurnOpening{
			OpeningMessageID: fmt.Sprintf("turn-%d-event", i),
			Request:          request,
			Loadable:         deferred,
		}, turnload.Decision{})
		if after := ledger.Standing(sessID); after.Pointer != nil || after.ToolEvent != "" {
			audit.Violations = append(audit.Violations, fmt.Sprintf("%s: next turn did not clear the choice of %s", label, sk.Name))
		}
		if trigger != "" {
			gotReq, ok := ledger.ClaimToolEvent(sessID, trigger)
			if !ok || gotReq != request || ledger.Standing(sessID).ToolEvent != trigger {
				audit.Violations = append(audit.Violations, fmt.Sprintf("%s: loadable tool %s failed to claim tool event after the opening choice cleared (%s)", label, trigger, sk.Name))
			}
			if _, again := ledger.ClaimToolEvent(sessID, trigger); again {
				audit.Violations = append(audit.Violations, fmt.Sprintf("%s: second tool event claim for %s was not suppressed (%s)", label, trigger, sk.Name))
			}
			audit.ToolEventChecks++
		}
		ledger.SetPointer(sessID, &turnload.SkillPointer{Name: sk.Name, Tool: trigger})
		ptrStanding := ledger.Standing(sessID)
		if ptrStanding.Pointer == nil || ptrStanding.Pointer.Name != sk.Name {
			audit.Violations = append(audit.Violations, fmt.Sprintf("%s: pointer state mismatch for %s", label, sk.Name))
		} else {
			audit.ToolPointerChecks++
		}
	}

	// Verify pointer and claim state from the final turn cannot leak into a subsequent turn.
	ledger.BeginTurn(sessID, turnload.TurnOpening{
		OpeningMessageID: "turn-after",
		Request:          request,
		Loadable:         deferred,
	}, turnload.Decision{})
	finalStanding := ledger.Standing(sessID)
	if finalStanding.Pointer != nil || finalStanding.ToolEvent != "" {
		audit.Violations = append(audit.Violations, fmt.Sprintf("%s: pointer or claim state leaked into subsequent turn", label))
	}
}

// instrumentSkillGuidanceBranches exercises the guidance/skill-pointer template
// through the production inject renderer with real opening and claimed-event host
// inputs so the template branch-coverage tracker observes all branches without
// asserting on output.
func instrumentSkillGuidanceBranches(
	ctx context.Context,
	injRenderer *prompts.InjectRenderer,
	label, profileID string,
	auth hoststate.TurnAuthority,
	admitted []skills.Skill,
	audit *SkillSurfaceAudit,
) {
	if injRenderer == nil || len(admitted) == 0 || !slices.Contains(auth.Offered, "skills_read") {
		return
	}
	cat, err := turnload.LoadCatalog()
	if err != nil {
		audit.Violations = append(audit.Violations, fmt.Sprintf("%s: load turnload catalog: %v", label, err))
		return
	}
	tools := []string{""}
	if trigger := toolEventTrigger(cat, auth); trigger != "" {
		tools = append(tools, trigger)
	}
	sk := admitted[0]
	for _, tool := range tools {
		if _, err := inject.RenderSkillPointerBlock(ctx, injRenderer, auth.Reader, "sess-skill", profileID, turnload.SkillPointer{Name: sk.Name, Purpose: sk.Description, Tool: tool}); err != nil {
			audit.Violations = append(audit.Violations, fmt.Sprintf("%s: RenderSkillPointerBlock (%s, tool %q): %v", label, sk.Name, tool, err))
		}
	}
}
