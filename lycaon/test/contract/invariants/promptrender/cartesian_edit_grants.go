package promptrender

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/test/contract/internal/oarproducers"
)

// admittedWrites is where the host lets the offered tools change files.
func admittedWrites(surfaceID string, effects toolcontract.CommandEffects, offered []string, limited bool) (prompts.StepWrites, error) {
	mutation, err := toolcontract.NewCommandEffects(toolcontract.CommandMutation)
	if err != nil {
		return "", err
	}
	// A terminal asks what starting an installed program asks.
	program, err := toolcontract.ExternalLaunchEffects()
	if err != nil {
		return "", err
	}
	changes := slices.Contains(offered, toolcontract.ToolRestoreVersion) ||
		effects.Allows(program) && slices.Contains(offered, toolcontract.ToolTerminalOpen) ||
		effects.Allows(mutation) && (slices.Contains(offered, toolcontract.ToolCommand) || slices.Contains(offered, toolcontract.ToolPython))
	switch {
	case !changes:
		return prompts.StepWritesNone, nil
	case toolcontract.SurfaceAdmitsProductWrites(surfaceID) || !limited:
		return prompts.StepWritesProject, nil
	}
	return prompts.StepWritesNamed, nil
}

// checkEditGrant reports a turn whose step_writes differs from what the host
// admits.
func checkEditGrant(label, surfaceID string, effects toolcontract.CommandEffects, offered []string, vars map[string]any) []string {
	globs, _ := vars["write_globs"].([]string)
	writes, err := admittedWrites(surfaceID, effects, offered, sandbox.ScopeSet(globs))
	if err != nil {
		return []string{fmt.Sprintf("%s: %v", label, err)}
	}
	if got := vars["step_writes"]; got != string(writes) {
		return []string{fmt.Sprintf("%s: step_writes is %v where the host admits %q", label, got, writes)}
	}
	return nil
}

// reachTexts holds one text for each reach of each template.
type reachTexts map[string]map[string]string

// add reports a template that words one reach in two ways.
func (r reachTexts) add(label, template, reach, text string) []string {
	if r[template] == nil {
		r[template] = map[string]string{}
	}
	prior, seen := r[template][reach]
	r[template][reach] = text
	if seen && prior != text {
		return []string{fmt.Sprintf("%s: %s has two texts for the reach %q", label, template, reach)}
	}
	return nil
}

// collisions reports templates that say the same of two different reaches.
func (r reachTexts) collisions() []string {
	var out []string
	for template, texts := range r {
		reachOf := map[string]string{}
		for reach, text := range texts {
			if other, ok := reachOf[text]; ok {
				out = append(out, fmt.Sprintf("%s says the same for %q and %q", template, reach, other))
			}
			reachOf[text] = reach
		}
	}
	return out
}

// renderCoordinatorEditGrants crosses the command effects and tokens of a
// coordinator profile with its write scope, the tools that may change files and
// the surfaces that restrict them. Every text that says what the turn may change
// or run must tell apart each reach the host admits. It compares the rendered
// texts with each other, so their wording may change.
func renderCoordinatorEditGrants(ctx context.Context, s *Stock, sum *CartesianSummary) error {
	tools := []string{toolcontract.ToolCommand, toolcontract.ToolPython, toolcontract.ToolRestoreVersion, toolcontract.ToolTerminalOpen}
	texts := reachTexts{}
	sets, err := commandEffectSets()
	if err != nil {
		return err
	}
	for _, surfaceID := range []string{"implement_investigate", "implement_overlay_promote", "plan_execute", "implement_park"} {
		for _, granted := range sets {
			for _, scoped := range []bool{true, false} {
				profiles, err := coordinatorProfileWith(s.Profiles, granted, scoped)
				if err != nil {
					return err
				}
				effects, err := surfacecatalog.AdmittedCommandEffects(profiles, prompts.CoordinatorProfileID, surfaceID)
				if err != nil {
					return err
				}
				for held := range 1 << len(tools) {
					offered := []string{"skills_read"}
					for i, name := range tools {
						if held&(1<<i) != 0 {
							offered = append(offered, name)
						}
					}
					label := fmt.Sprintf("edit grants %s effects=%v scoped=%t offered=%v", surfaceID, granted.Names(), scoped, offered)
					sum.markCase(label)
					found, err := renderEditGrantCell(ctx, s, texts, editGrantCell{label, surfaceID, profiles, effects, offered, scoped})
					if err != nil {
						return fmt.Errorf("%s: %w", label, err)
					}
					sum.Violations = append(sum.Violations, found...)
				}
			}
		}
	}
	sum.Violations = append(sum.Violations, texts.collisions()...)
	return nil
}

type editGrantCell struct {
	label, surfaceID string
	profiles         []sandbox.ToolProfile
	effects          toolcontract.CommandEffects
	offered          []string
	scoped           bool
}

func renderEditGrantCell(ctx context.Context, s *Stock, texts reachTexts, cell editGrantCell) ([]string, error) {
	reader, err := prompts.NewReader(
		prompts.HostFacts{Profiles: cell.profiles, Schemas: s.Schemas, Catalog: s.Catalog, RootCount: 1, SessionMode: "agent"},
		prompts.TurnProjection{
			ProfileID: prompts.CoordinatorProfileID, SurfaceID: cell.surfaceID,
			Plan: toolsurface.Compile(cell.offered, nil), Offered: cell.offered,
		},
	)
	if err != nil {
		return nil, err
	}
	vars, err := prompts.Vars(reader, map[string]any{"direct_work_returns": true})
	if err != nil {
		return nil, err
	}
	writes, err := admittedWrites(cell.surfaceID, cell.effects, cell.offered, cell.scoped)
	if err != nil {
		return nil, err
	}
	out := checkEditGrant(cell.label, cell.surfaceID, cell.effects, cell.offered, vars)
	rendered, err := renderEditGrantTexts(ctx, s, vars)
	if err != nil {
		return nil, err
	}
	command := "none"
	if slices.Contains(cell.offered, toolcontract.ToolCommand) {
		command = fmt.Sprint(cell.effects.Names())
	}
	reach := fmt.Sprintf("writes=%s command=%s", writes, command)
	card := vars["surface_card_label"] != ""
	for template, text := range rendered {
		of := reach
		switch template {
		case "coordinator-surface-card":
			if !card {
				continue
			}
			of = cell.surfaceID + " " + reach
		case "coordinator-write-scope":
			of = string(writes)
		case "coordinator-commands-here":
			if command == "none" || !slices.Contains(cell.effects.Classes(), toolcontract.CommandMutation) {
				of = command
			}
		case "coordinator-mode-orchestrate-invariants-edits":
			if refuses := strings.Contains(text, policycode.CoordinatorOrchestrateWriteDenied.String()); refuses == (writes == prompts.StepWritesProject) {
				out = append(out, fmt.Sprintf("%s: writes=%q and the refusal is announced=%t", cell.label, writes, refuses))
			}
			if card || writes == prompts.StepWritesProject {
				of = fmt.Sprintf("writes=%s", writes)
			}
		}
		out = append(out, texts.add(cell.label, template, of, text)...)
	}
	return out, nil
}

// commandEffectSets are reading with every choice of the further effects and the
// authority over the session's own jobs.
func commandEffectSets() ([]toolcontract.CommandEffects, error) {
	read, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	if err != nil {
		return nil, err
	}
	sets := []toolcontract.CommandEffects{read}
	further := []toolcontract.CommandEffects{toolcontract.AllCommandTokens()}
	for _, class := range []toolcontract.CommandEffectClass{toolcontract.CommandMutation, toolcontract.CommandExternalExec, toolcontract.CommandNetworkEgress} {
		effect, err := toolcontract.NewCommandEffects(class)
		if err != nil {
			return nil, err
		}
		further = append(further, effect)
	}
	for _, effect := range further {
		for _, set := range slices.Clone(sets) {
			sets = append(sets, set|effect)
		}
	}
	return sets, nil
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

func coordinatorProfileWith(profiles []sandbox.ToolProfile, effects toolcontract.CommandEffects, scoped bool) ([]sandbox.ToolProfile, error) {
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

type refusalCheck func(label string, cell oarproducers.AuthCell, obs oarproducers.DeliveredRefusalObservation, data map[string]any)

// sweepUnmatchedEdits crosses the states of an unmatched file for a refused
// edit, on each distinct surface that can make one.
func sweepUnmatchedEdits(ctx context.Context, harness *oarproducers.Harness, cells []oarproducers.AuthCell, check refusalCheck) error {
	surfaces := writerCells(cells, "command")
	if len(surfaces) == 0 {
		return fmt.Errorf("no surface offers command to miss its text")
	}
	for _, cell := range surfaces {
		for _, state := range oarproducers.UnmatchedEditStates {
			if !state.Refusable() {
				continue
			}
			data := state.Facts()
			data["path"], data["total_lines"] = "src/main.go", 12
			obs := harness.ObserveRejectedTool(ctx, cell, "command", map[string]any{"command": "sed -i s/old/new/ src/main.go"}, &toolrejection.ToolReject{Code: policycode.EditOldStringNotFound, Data: data})
			check(fmt.Sprintf("oar/%s:%s (%s)", policycode.EditOldStringNotFound, state.Name, cell.Label), cell, obs, data)
		}
	}
	return nil
}

// sweepUnreadChanges crosses the states of a command that is stopped before it
// takes an unread change away.
func sweepUnreadChanges(ctx context.Context, harness *oarproducers.Harness, cells []oarproducers.AuthCell, check refusalCheck) error {
	surfaces := writerCells(cells, "command")
	if len(surfaces) == 0 {
		return fmt.Errorf("no surface offers command to take a change away")
	}
	for _, cell := range surfaces {
		for _, state := range oarproducers.UnreadChangeStops {
			obs := harness.ObserveRejectedTool(ctx, cell, "command", map[string]any{"command": "cp src/new.go src/main.go"},
				&toolrejection.ToolReject{Code: policycode.FileChangeNotRead, Data: maps.Clone(state.Facts)})
			check(fmt.Sprintf("oar/%s:%s (%s)", policycode.FileChangeNotRead, state.Name, cell.Label), cell, obs, state.Facts)
		}
	}
	return nil
}

// writerCells keeps one cell of each role and set of offered tools with the tool.
func writerCells(cells []oarproducers.AuthCell, tool string) []oarproducers.AuthCell {
	var out []oarproducers.AuthCell
	seen := map[string]bool{}
	for _, cell := range cells {
		if cell.IsBoundary || !slices.Contains(cell.Auth.Offered, tool) {
			continue
		}
		offered := slices.Clone(cell.Auth.Offered)
		slices.Sort(offered)
		key := fmt.Sprint(cell.Role, offered)
		if !seen[key] {
			seen[key] = true
			out = append(out, cell)
		}
	}
	return out
}
