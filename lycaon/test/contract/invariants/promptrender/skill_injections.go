package promptrender

import (
	"context"
	"fmt"
	"slices"
	"strings"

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

// Check structured delivery through production inject renderers for every
// admitted skill. A turn-start preload has no trigger; a tool-event preload
// uses a real offered, loadable, non-skipped tool when the reader holds one.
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
		body := strings.TrimSpace(bodies[sk.Name])
		if body == "" {
			audit.Violations = append(audit.Violations, fmt.Sprintf("%s preload %s has empty rendered body", label, sk.Name))
			continue
		}
		for _, trig := range triggers {
			preload := turnload.SkillPreload{Name: sk.Name, Body: body, Tool: trig, Resources: sk.Resources}
			block, rErr := inject.RenderSkillProcedureBlock(ctx, renderer, auth.Reader, "sess-skill", profileID, preload)
			if rErr != nil {
				audit.Violations = append(audit.Violations, fmt.Sprintf("%s preload %s trigger %q: %v", label, sk.Name, trig, rErr))
				continue
			}
			if strings.TrimSpace(block) == "" {
				audit.Violations = append(audit.Violations, fmt.Sprintf("%s preload %s trigger %q returned empty block", label, sk.Name, trig))
				continue
			}
			audit.PreloadProcedureChecks++
		}
		ptr, pErr := inject.RenderSkillPointerBlock(ctx, renderer, auth.Reader, "sess-skill", profileID, turnload.SkillRank{Name: sk.Name})
		if pErr != nil {
			audit.Violations = append(audit.Violations, fmt.Sprintf("%s pointer %s: %v", label, sk.Name, pErr))
		} else if strings.TrimSpace(ptr) == "" {
			audit.Violations = append(audit.Violations, fmt.Sprintf("%s pointer %s returned empty block", label, sk.Name))
		} else {
			audit.PreloadPointerChecks++
		}
	}
}
