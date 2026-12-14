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
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

// Check the selected payload for each admitted skill. A turn-start preload
// has no trigger. A tool-event preload must use a tool the reader holds.
func verifySkillInjections(
	ctx context.Context, renderer *prompts.InjectRenderer, label, profileID string,
	auth hoststate.TurnAuthority, admitted []skills.Skill, bodies map[string]string, audit *SkillSurfaceAudit,
) {
	triggers := []string{""}
	if len(auth.Offered) > 0 {
		triggers = append(triggers, auth.Offered[0])
	}
	procedures, pointers := audit.PreloadProcedureChecks, audit.PreloadPointerChecks
	for _, sk := range admitted {
		body := strings.TrimSpace(bodies[sk.Name])
		for _, trigger := range triggers {
			preload := turnload.SkillPreload{Name: sk.Name, Body: body, Tool: trigger, Resources: sk.Resources}
			block, err := inject.RenderSkillProcedureBlock(ctx, renderer, auth.Reader, "sess-skill", profileID, preload)
			if err != nil {
				audit.Violations = append(audit.Violations, fmt.Sprintf("%s preload %s trigger %q: %v", label, sk.Name, trigger, err))
			} else if body == "" || !strings.Contains(block, body) || !strings.Contains(block, sk.Name) {
				audit.Violations = append(audit.Violations, fmt.Sprintf("%s preload %s trigger %q lost the rendered procedure", label, sk.Name, trigger))
			} else {
				for _, resource := range sk.Resources {
					if !strings.Contains(block, resource) {
						audit.Violations = append(audit.Violations, fmt.Sprintf("%s preload %s omitted resource %s", label, sk.Name, resource))
					}
				}
				audit.PreloadProcedureChecks++
			}
		}
		ptr, err := inject.RenderSkillPointerBlock(ctx, renderer, auth.Reader, "sess-skill", profileID, turnload.SkillRank{Name: sk.Name})
		if err != nil {
			audit.Violations = append(audit.Violations, fmt.Sprintf("%s pointer %s: %v", label, sk.Name, err))
		} else if !strings.Contains(ptr, sk.Name) || (body != "" && strings.Contains(ptr, body)) {
			audit.Violations = append(audit.Violations, fmt.Sprintf("%s pointer %s lost its identity or disclosed its body", label, sk.Name))
		} else {
			audit.PreloadPointerChecks++
		}
	}
	if audit.PreloadProcedureChecks-procedures != len(admitted)*len(triggers) || audit.PreloadPointerChecks-pointers != len(admitted) {
		audit.Violations = append(audit.Violations, fmt.Sprintf("%s incomplete skill injection coverage for %d admitted skills", label, len(admitted)))
	}
}

// The general partial-load sample selects the first deferred tool. Exercise
// each independent credential operation on the actual investigation surface.
func partialSecretReaders(ctx context.Context, pairs []coordRep) ([]coordRep, error) {
	for _, pair := range pairs {
		st := pair.state
		if st.PackOverlayID != "stock" || st.SessionMode != api.SessionModeAgent ||
			st.Posture != api.SessionPostureBuild || st.RootCount != 1 || st.Loading != hoststate.LoadingFloorOnly ||
			st.TurnProfile.SurfaceID != skillCaseSurface {
			continue
		}
		var out []coordRep
		operations := []string{"secret_generate", "secret_list", "secret_revoke"}
		for _, tool := range operations {
			state := st
			state.ID += "/loaded-" + tool
			state.Loading = hoststate.LoadingPartlyLoaded
			state.Loaded = map[string]bool{tool: true}
			auth, err := hoststate.FreezeTurnAuthority(ctx, state)
			if err != nil {
				return nil, err
			}
			for _, name := range operations {
				if slices.Contains(auth.Offered, name) != (name == tool) || slices.Contains(auth.Reader.Requestable(), name) != (name != tool) {
					return nil, fmt.Errorf("%s: expected %s alone loaded among credential tools, got offered %v and requestable %v", state.ID, tool, auth.Offered, auth.Reader.Requestable())
				}
			}
			out = append(out, coordRep{state: state, auth: auth})
		}
		return out, nil
	}
	return nil, fmt.Errorf("no stock investigation reader for partial credential loads")
}
