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
func toolEventTrigger(auth hoststate.TurnAuthority) (string, error) {
	cat, err := turnload.LoadCatalog()
	if err != nil {
		return "", fmt.Errorf("load turnload catalog: %w", err)
	}
	deferred := auth.Plan.DeferredNames()
	for _, tool := range auth.Offered {
		if !cat.ToolEvent.Skips(tool) && slices.Contains(deferred, tool) {
			return tool, nil
		}
	}
	return "", nil
}

// Exercise structured preload and pointer delivery through production inject
// entry points for every admitted skill on the reader's surface.
func verifySkillInjections(
	ctx context.Context, renderer *prompts.InjectRenderer, label, profileID string,
	auth hoststate.TurnAuthority, admitted []skills.Skill, bodies map[string]string, audit *SkillSurfaceAudit,
) {
	triggers := []string{""}
	trigger, err := toolEventTrigger(auth)
	if err != nil {
		audit.Violations = append(audit.Violations, fmt.Sprintf("%s: %v", label, err))
		return
	}
	if trigger != "" {
		triggers = append(triggers, trigger)
	}
	for _, sk := range admitted {
		for _, trig := range triggers {
			preload := turnload.SkillPreload{Name: sk.Name, Body: bodies[sk.Name], Tool: trig, Resources: sk.Resources}
			if _, rErr := inject.RenderSkillProcedureBlock(ctx, renderer, auth.Reader, "sess-skill", profileID, preload); rErr != nil {
				audit.Violations = append(audit.Violations, fmt.Sprintf("%s preload %s trigger %q: %v", label, sk.Name, trig, rErr))
				continue
			}
			audit.PreloadProcedureChecks++
		}
		if _, pErr := inject.RenderSkillPointerBlock(ctx, renderer, auth.Reader, "sess-skill", profileID, turnload.SkillRank{Name: sk.Name}); pErr != nil {
			audit.Violations = append(audit.Violations, fmt.Sprintf("%s pointer %s: %v", label, sk.Name, pErr))
		} else {
			audit.PreloadPointerChecks++
		}
	}
}
