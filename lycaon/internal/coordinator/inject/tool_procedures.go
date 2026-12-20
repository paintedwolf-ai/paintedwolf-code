package inject

import (
	"context"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/promptunit"
)

// RenderToolProceduresBlock renders procedure units for the reader's offered schema set.
func RenderToolProceduresBlock(
	ctx context.Context, renderer *prompts.InjectRenderer,
	sessionID string, reader prompts.Reader,
) (string, error) {
	vars, err := prompts.Vars(reader, map[string]any{"offered_tools": reader.Offered()})
	if err != nil {
		return "", err
	}
	surface, profile := procedureTarget(reader)
	catalog, err := renderer.UnitCatalog()
	if err != nil {
		return "", err
	}
	sel := reader.Selection()
	sel.Mode = ""
	blocks, err := prompts.RenderUnitSlots(ctx, renderer, catalog, sel, vars)
	if err != nil {
		return "", err
	}
	prompts.MergeUnitVars(vars, blocks)
	block, err := anchor.RenderInformWithReader(ctx, anchor.InjectToolProcedures,
		anchor.MatchContext{Surface: surface, Profile: profile, SessionID: sessionID}, renderer, reader, vars)
	return strings.TrimSpace(block), err
}

func procedureTarget(reader prompts.Reader) (string, string) {
	if reader.Selection().Host == promptunit.HostCoordinator {
		if reader.SurfaceID() != "" {
			return "coordinator", reader.SurfaceID()
		}
		return "coordinator", reader.ProfileID()
	}
	return "worker", reader.ProfileID()
}

// ToolProcedureUnits lists the units RenderToolProceduresBlock renders for the
// reader's offered set, in render order.
func ToolProcedureUnits(renderer *prompts.InjectRenderer, reader prompts.Reader) ([]promptunit.Unit, error) {
	catalog, err := renderer.UnitCatalog()
	if err != nil {
		return nil, err
	}
	sel := reader.Selection()
	sel.Mode = ""
	rendered := catalog.Rendered(sel)
	var out []promptunit.Unit
	for _, slot := range promptunit.Slots() {
		out = append(out, rendered[slot]...)
	}
	return out, nil
}

// ToolProcedureInputs lists the sorted offered tool names that participate in
// standing:host-tool-procedures for reader, either by attaching a rendered
// procedures-slot unit or by contributing a typed reader fact that affects the
// rendered procedures slot output.
func ToolProcedureInputs(renderer *prompts.InjectRenderer, reader prompts.Reader) ([]string, error) {
	if renderer == nil || !reader.Valid() || len(reader.Offered()) == 0 {
		return nil, nil
	}
	catalog, err := renderer.UnitCatalog()
	if err != nil {
		return nil, err
	}
	sel := reader.Selection()
	sel.Mode = ""
	procUnits := catalog.Rendered(sel)[promptunit.SlotProcedures]
	if len(procUnits) == 0 {
		return nil, nil
	}
	offered := make(map[string]bool, len(reader.Offered()))
	for _, name := range reader.Offered() {
		offered[strings.TrimSpace(name)] = true
	}
	participating := make(map[string]bool)
	for _, u := range procUnits {
		for _, tool := range u.Attaches {
			tool = strings.TrimSpace(tool)
			if offered[tool] {
				participating[tool] = true
			}
		}
	}
	candidateSet := make(map[string]bool)
	for _, tools := range reader.FactToolDependencies() {
		for _, tool := range tools {
			tool = strings.TrimSpace(tool)
			if offered[tool] && !participating[tool] {
				candidateSet[tool] = true
			}
		}
	}
	if len(candidateSet) > 0 {
		candidates := make([]string, 0, len(candidateSet))
		for tool := range candidateSet {
			candidates = append(candidates, tool)
		}
		slices.Sort(candidates)
		ctx := context.Background()
		baseline, err := renderProceduresSlot(ctx, renderer, catalog, reader)
		if err != nil {
			return nil, err
		}
		for _, tool := range candidates {
			without, err := reader.WithoutOfferedTool(tool)
			if err != nil {
				return nil, err
			}
			renderedWithout, err := renderProceduresSlot(ctx, renderer, catalog, without)
			if err != nil {
				return nil, err
			}
			if renderedWithout != baseline {
				participating[tool] = true
			}
		}
	}
	if len(participating) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(participating))
	for name := range participating {
		out = append(out, name)
	}
	slices.Sort(out)
	return out, nil
}

func renderProceduresSlot(
	ctx context.Context,
	renderer *prompts.InjectRenderer,
	catalog promptunit.Catalog,
	reader prompts.Reader,
) (string, error) {
	vars, err := prompts.Vars(reader, map[string]any{"offered_tools": reader.Offered()})
	if err != nil {
		return "", err
	}
	sel := reader.Selection()
	sel.Mode = ""
	units := catalog.Rendered(sel)[promptunit.SlotProcedures]
	parts := make([]string, 0, len(units))
	for _, u := range units {
		text, err := renderer.RenderUnit(ctx, u.Ref, vars)
		if err != nil {
			return "", err
		}
		if text = strings.TrimSpace(text); text != "" {
			parts = append(parts, text)
		}
	}
	return strings.Join(parts, "\n\n"), nil
}
