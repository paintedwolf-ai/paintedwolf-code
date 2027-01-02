package inject

import (
	"context"
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/promptunit"
	"github.com/lycaon/lycaon/internal/spawn"
)

// RenderToolProceduresBlock renders procedure units for the reader's offered schema set.
func RenderToolProceduresBlock(
	ctx context.Context, renderer *prompts.InjectRenderer,
	sessionID string, reader prompts.Reader,
) (string, error) {
	vars, err := prompts.Vars(reader, map[string]any{
		"offered_tools": reader.Offered(),
		"max_in_flight": spawn.MaxInFlightTaskWorkers,
	})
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

// ToolProcedureInputs lists, sorted, which of tools the reader is offered and
// that participate in standing:host-tool-procedures, either by attaching a
// rendered procedures-slot unit or by moving a reader fact that changes the
// slot's rendered text. Each tool judged by its facts costs a render.
func ToolProcedureInputs(ctx context.Context, renderer *prompts.InjectRenderer, reader prompts.Reader, tools []string) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if renderer == nil || !reader.Valid() {
		return nil, nil
	}
	judged := make(map[string]bool, len(tools))
	for _, name := range tools {
		if name = strings.TrimSpace(name); slices.Contains(reader.Offered(), name) {
			judged[name] = true
		}
	}
	if len(judged) == 0 {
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
	participating := make(map[string]bool)
	for _, u := range procUnits {
		for _, tool := range u.Attaches {
			if tool = strings.TrimSpace(tool); judged[tool] {
				participating[tool] = true
			}
		}
	}
	candidates := make(map[string]bool)
	for _, moving := range reader.FactToolDependencies() {
		for _, tool := range moving {
			if tool = strings.TrimSpace(tool); judged[tool] && !participating[tool] {
				candidates[tool] = true
			}
		}
	}
	if len(candidates) > 0 {
		baseline, err := renderProceduresSlot(ctx, renderer, catalog, reader)
		if err != nil {
			return nil, err
		}
		for tool := range candidates {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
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
	return slices.Sorted(maps.Keys(participating)), nil
}

func renderProceduresSlot(
	ctx context.Context,
	renderer *prompts.InjectRenderer,
	catalog promptunit.Catalog,
	reader prompts.Reader,
) (string, error) {
	vars, err := prompts.Vars(reader, map[string]any{
		"offered_tools": reader.Offered(),
		"max_in_flight": spawn.MaxInFlightTaskWorkers,
	})
	if err != nil {
		return "", err
	}
	sel := reader.Selection()
	sel.Mode = ""
	return prompts.RenderUnitSlot(ctx, renderer, catalog, sel, promptunit.SlotProcedures, vars)
}
