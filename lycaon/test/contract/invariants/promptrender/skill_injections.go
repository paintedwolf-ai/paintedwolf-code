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

// checkSkillProcedureBlock validates that a rendered skill preload preserves
// the procedure body and carries skill identity, resource inventory, and
// tool-event trigger identity outside the procedure body.
func checkSkillProcedureBlock(
	label string, sk skills.Skill, body, trigger, turnStartHeader, block string, audit *SkillSurfaceAudit,
) (string, bool) {
	header, _, hasBody := strings.Cut(block, body)
	if body == "" || !hasBody || !strings.Contains(header, sk.Name) {
		audit.Violations = append(audit.Violations, fmt.Sprintf("%s preload %s trigger %q lost the rendered procedure", label, sk.Name, trigger))
		return "", false
	}
	if trigger != "" && (!strings.Contains(header, trigger) || header == turnStartHeader) {
		audit.Violations = append(audit.Violations, fmt.Sprintf("%s preload %s trigger %q lost trigger tool identity outside body", label, sk.Name, trigger))
		return "", false
	}
	missingRes := false
	for _, resource := range sk.Resources {
		if !strings.Contains(header, resource) {
			audit.Violations = append(audit.Violations, fmt.Sprintf("%s preload %s omitted resource %s from host inventory", label, sk.Name, resource))
			missingRes = true
		}
	}
	if missingRes {
		return "", false
	}
	return header, true
}

func checkSkillPointerBlock(label string, sk skills.Skill, body, ptr string, audit *SkillSurfaceAudit) bool {
	if !strings.Contains(ptr, sk.Name) || (body != "" && strings.Contains(ptr, body)) {
		audit.Violations = append(audit.Violations, fmt.Sprintf("%s pointer %s lost its identity or disclosed its body", label, sk.Name))
		return false
	}
	return true
}

// Check the selected payload for each admitted skill. A turn-start preload
// has no trigger. A tool-event preload uses a real offered, loadable,
// non-skipped tool when the reader holds one.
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
	procedures, pointers := audit.PreloadProcedureChecks, audit.PreloadPointerChecks
	for _, sk := range admitted {
		body := strings.TrimSpace(bodies[sk.Name])
		var turnStartHeader string
		for _, trig := range triggers {
			preload := turnload.SkillPreload{Name: sk.Name, Body: body, Tool: trig, Resources: sk.Resources}
			block, rErr := inject.RenderSkillProcedureBlock(ctx, renderer, auth.Reader, "sess-skill", profileID, preload)
			if rErr != nil {
				audit.Violations = append(audit.Violations, fmt.Sprintf("%s preload %s trigger %q: %v", label, sk.Name, trig, rErr))
				continue
			}
			header, ok := checkSkillProcedureBlock(label, sk, body, trig, turnStartHeader, block, audit)
			if !ok {
				continue
			}
			if trig == "" {
				turnStartHeader = header
			}
			audit.PreloadProcedureChecks++
		}
		ptr, pErr := inject.RenderSkillPointerBlock(ctx, renderer, auth.Reader, "sess-skill", profileID, turnload.SkillRank{Name: sk.Name})
		if pErr != nil {
			audit.Violations = append(audit.Violations, fmt.Sprintf("%s pointer %s: %v", label, sk.Name, pErr))
		} else if checkSkillPointerBlock(label, sk, body, ptr, audit) {
			audit.PreloadPointerChecks++
		}
	}
	if audit.PreloadProcedureChecks-procedures != len(admitted)*len(triggers) || audit.PreloadPointerChecks-pointers != len(admitted) {
		audit.Violations = append(audit.Violations, fmt.Sprintf("%s incomplete skill injection coverage for %d admitted skills", label, len(admitted)))
	}
}
