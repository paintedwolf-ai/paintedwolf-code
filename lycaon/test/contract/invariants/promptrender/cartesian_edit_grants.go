package promptrender

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolsurface"
)

// checkEditGrant reports a prompt whose word on project edits differs from what
// the host admits. It reads the facts behind the sentences, so their wording may
// change.
func checkEditGrant(label, surfaceID string, effects toolcontract.CommandEffects, offered []string, vars map[string]any) []string {
	edit, _ := vars["card_may_edit"].(bool)
	limited, _ := vars["write_scope_set"].(bool)
	mutation, err := toolcontract.NewCommandEffects(toolcontract.CommandMutation)
	if err != nil {
		return []string{fmt.Sprintf("%s: %v", label, err)}
	}
	changes := slices.Contains(offered, toolcontract.ToolRestoreVersion) ||
		effects.Allows(mutation) && (slices.Contains(offered, toolcontract.ToolCommand) || slices.Contains(offered, toolcontract.ToolPython))
	if admitted := changes && (toolcontract.SurfaceAdmitsProductWrites(surfaceID) || !limited); edit != admitted {
		return []string{fmt.Sprintf("%s: the prompt says edits=%t where the host admits project edits=%t", label, edit, admitted)}
	}
	return nil
}

// renderCoordinatorEditGrants crosses the command effects of a coordinator
// profile with its write scope, the tools that may change files and the surfaces
// that restrict them, and renders every text that says what the turn may change
// or run.
func renderCoordinatorEditGrants(ctx context.Context, s *Stock, sum *CartesianSummary) error {
	effectSets := [][]toolcontract.CommandEffectClass{
		{toolcontract.CommandReadOnly},
		{toolcontract.CommandReadOnly, toolcontract.CommandMutation},
		{toolcontract.CommandReadOnly, toolcontract.CommandExternalExec},
		{toolcontract.CommandReadOnly, toolcontract.CommandMutation, toolcontract.CommandExternalExec},
	}
	tools := []string{toolcontract.ToolCommand, toolcontract.ToolPython, toolcontract.ToolRestoreVersion}
	commandTexts := map[string]string{}
	for _, surfaceID := range []string{"implement_investigate", "implement_overlay_promote", "plan_execute", "implement_park"} {
		for _, classes := range effectSets {
			for _, scoped := range []bool{true, false} {
				profiles, err := coordinatorProfileWith(s.Profiles, classes, scoped)
				if err != nil {
					return err
				}
				effects, err := surfacecatalog.AdmittedCommandEffects(profiles, prompts.CoordinatorProfileID, surfaceID)
				if err != nil {
					return err
				}
				for held := range 1 << len(tools) {
					offered := []string{"recall"}
					for i, name := range tools {
						if held&(1<<i) != 0 {
							offered = append(offered, name)
						}
					}
					reader, err := prompts.NewReader(
						prompts.HostFacts{Profiles: profiles, Schemas: s.Schemas, Catalog: s.Catalog, RootCount: 1},
						prompts.TurnProjection{
							ProfileID: prompts.CoordinatorProfileID, SurfaceID: surfaceID,
							Plan: toolsurface.Compile(offered, nil), Offered: offered,
						},
					)
					if err != nil {
						return err
					}
					label := fmt.Sprintf("edit grants %s effects=%v scoped=%t offered=%v", surfaceID, classes, scoped, offered)
					sum.markCase(label)
					vars, err := prompts.Vars(reader, map[string]any{"direct_work_returns": true})
					if err != nil {
						return err
					}
					sum.Violations = append(sum.Violations, checkEditGrant(label, surfaceID, effects, offered, vars)...)
					texts, err := renderEditGrantTexts(ctx, s, vars)
					if err != nil {
						return fmt.Errorf("%s: %w", label, err)
					}
					edit, _ := vars["card_may_edit"].(bool)
					if refuses := strings.Contains(texts["coordinator-mode-orchestrate-invariants-edits"], policycode.CoordinatorOrchestrateWriteDenied.String()); refuses == edit {
						sum.Violations = append(sum.Violations, fmt.Sprintf("%s: edits=%t and the refusal is announced=%t", label, edit, refuses))
					}
					reach := commandReach(offered, effects)
					text := texts["coordinator-commands-here"]
					if prior, ok := commandTexts[reach]; ok && prior != text {
						sum.Violations = append(sum.Violations, fmt.Sprintf("%s: two texts for the command reach %q", label, reach))
					}
					commandTexts[reach] = text
				}
			}
		}
	}
	reachOf := map[string]string{}
	for reach, text := range commandTexts {
		if other, ok := reachOf[text]; ok {
			sum.Violations = append(sum.Violations, fmt.Sprintf("the command reaches %q and %q have one text", reach, other))
		}
		reachOf[text] = reach
	}
	return nil
}

func renderEditGrantTexts(ctx context.Context, s *Stock, vars map[string]any) (map[string]string, error) {
	out := map[string]string{}
	for _, name := range []string{
		"coordinator-surface-card", "coordinator-write-scope", "coordinator-commands-here",
		"coordinator-mode-orchestrate-invariants-edits", "coordinator-mode-entered-orchestrate",
	} {
		text, err := s.Engine().Render(ctx, "partials/"+name+".md", vars)
		if err != nil {
			return nil, err
		}
		out[name] = text
	}
	return out, nil
}

// commandReach names what the offered commands may do as far as the prompt
// tells commands apart.
func commandReach(offered []string, effects toolcontract.CommandEffects) string {
	if !slices.Contains(offered, toolcontract.ToolCommand) {
		return "none"
	}
	for _, class := range []toolcontract.CommandEffectClass{toolcontract.CommandExternalExec, toolcontract.CommandMutation} {
		if want, err := toolcontract.NewCommandEffects(class); err == nil && effects.Allows(want) {
			return string(class)
		}
	}
	return string(toolcontract.CommandReadOnly)
}

func coordinatorProfileWith(profiles []sandbox.ToolProfile, classes []toolcontract.CommandEffectClass, scoped bool) ([]sandbox.ToolProfile, error) {
	effects, err := toolcontract.NewCommandEffects(classes...)
	if err != nil {
		return nil, err
	}
	out := slices.Clone(profiles)
	i := slices.IndexFunc(out, func(p sandbox.ToolProfile) bool { return p.ID == prompts.CoordinatorProfileID })
	if i < 0 {
		return nil, fmt.Errorf("tool profile %q not found", prompts.CoordinatorProfileID)
	}
	out[i].CommandEffects = effects
	if !scoped {
		out[i].WriteGlobs = nil
	}
	return out, nil
}
