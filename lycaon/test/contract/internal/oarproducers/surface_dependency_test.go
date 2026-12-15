package oarproducers

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

func TestDerivedSurfaceExecutionModeUsesSharedSurfaceDependency(t *testing.T) {
	t.Parallel()

	cat, err := surfacecatalog.Load()
	testutil.FailErr(t, "surfacecatalog.Load", err)

	// Collect one declared catalog surface per distinct execution mode.
	modeToSurface := map[string]string{}
	var modes []string
	for _, id := range cat.SurfaceIDs() {
		mode := surfacecatalog.ExecutionMode(id)
		if mode == "" || modeToSurface[mode] != "" {
			continue
		}
		modeToSurface[mode] = id
		modes = append(modes, mode)
	}
	slices.Sort(modes)
	if len(modes) < 2 {
		t.Fatalf("expected at least 2 declared execution modes in surfacecatalog, got %v", modes)
	}

	// Build a genuine derived-only rule that references ONLY
	// paintedwolf.surface_execution_mode (never paintedwolf.surface).
	targetMode := modes[len(modes)-1]
	derivedCond := fmt.Sprintf(`paintedwolf.surface_execution_mode == %q && paintedwolf.reject_observation == "citations_required"`, targetMode)
	derivedRule := &oar.Rule{
		ID:            "DERIVED_SURFACE_MODE_ONLY",
		Anchor:        oar.AnchorCoordinatorPostTurn,
		When:          derivedCond,
		RequiresFacts: []string{"paintedwolf.surface_execution_mode", "paintedwolf.reject_observation"},
	}

	refs := collectNextStepConditionRefs(derivedRule)
	if refs["paintedwolf.surface"] {
		t.Fatal("derived-only test rule unexpectedly references paintedwolf.surface directly")
	}
	if !refs["paintedwolf.surface_execution_mode"] {
		t.Fatal("derived-only test rule missing paintedwolf.surface_execution_mode ref")
	}
	if !isSurfaceDependentFact("paintedwolf.surface_execution_mode") {
		t.Fatal("isSurfaceDependentFact returned false for paintedwolf.surface_execution_mode")
	}
	if !dependsOnSurface(refs) {
		t.Fatal("dependsOnSurface returned false for derived-only rule")
	}

	// Build coordinator cells with identical non-surface attributes so the
	// first 4 cells exhaust coordKept and later distinct-mode surfaces must
	// survive via the shared surface-dependency key in selectCellsForRejectedRule.
	makeCell := func(label, surfaceID string) AuthCell {
		return AuthCell{
			Label:     label,
			Role:      RecipientCoordinator,
			SurfaceID: surfaceID,
			ProfileID: "coord_default",
			Mode:      api.SessionModeAgent,
			Posture:   api.SessionPostureBuild,
			Auth: hoststate.TurnAuthority{
				Offered: []string{"command"},
				Reach:   toolreach.Offered([]string{"command"}),
				Reader:  prompts.Reader{},
			},
			Reach: toolreach.Offered([]string{"command"}),
		}
	}

	var cells []AuthCell
	// Seed 4 identical-surface cells to saturate the coordKept < 4 prefix.
	firstSurface := modeToSurface[modes[0]]
	for i := range 4 {
		cells = append(cells, makeCell(fmt.Sprintf("pad-%d", i), firstSurface))
	}
	for _, mode := range modes {
		cells = append(cells, makeCell("mode-"+mode, modeToSurface[mode]))
	}
	workerCell := AuthCell{
		Label:     "worker-0",
		Role:      RecipientWorker,
		ProfileID: "worker_default",
		Mode:      api.SessionModeAgent,
		Posture:   api.SessionPostureBuild,
		Auth: hoststate.TurnAuthority{
			Offered: []string{"command"},
			Reach:   toolreach.Offered([]string{"command"}),
			Reader:  prompts.Reader{},
		},
		Reach: toolreach.Offered([]string{"command"}),
	}
	cells = append(cells, workerCell)

	// 1. Verify selectCellsForRejectedRule preserves every distinct execution-mode
	// surface in both forward and reversed cell orders (no dedup/cache collision).
	checkSelected := func(name string, in []AuthCell) {
		t.Helper()
		selected := selectCellsForRejectedRule(derivedRule, 0, in)
		seenModes := map[string]bool{}
		for _, c := range selected {
			if c.Role == RecipientCoordinator {
				seenModes[surfacecatalog.ExecutionMode(c.SurfaceID)] = true
			}
		}
		for _, mode := range modes {
			if !seenModes[mode] {
				t.Errorf("%s: selectCellsForRejectedRule dropped execution mode %q (surface %q)", name, mode, modeToSurface[mode])
			}
		}
	}
	checkSelected("forward", cells)
	reversedCells := slices.Clone(cells)
	slices.Reverse(reversedCells)
	checkSelected("reversed", reversedCells)

	// 2. Verify CaseProducer.Knobs does NOT create a direct-injection knob for
	// paintedwolf.surface_execution_mode and DOES include real catalog surfaces
	// spanning all declared execution modes on the surface knob.
	env, err := oar.InstalledEngineDeclaration().Environment()
	testutil.FailErr(t, "InstalledEngineDeclaration.Environment", err)
	p := &CaseProducer{
		env:      env,
		cells:    map[string][]AuthCell{RecipientCoordinator: recipientCells(cells, RecipientCoordinator), RecipientWorker: {workerCell}},
		rules:    map[string]*oar.Rule{derivedRule.Qualified(): derivedRule},
		fields:   map[string]*factField{},
		observed: map[string]*hoststate.ObservedCondition{},
		compiled: map[string]*oarcore.Rule{},
		shadows:  map[string]shadowResult{},
	}
	seenModes := map[string]bool{}
	for _, c := range cells {
		if c.Role != RecipientCoordinator || !surfacecatalog.Declares(c.SurfaceID) {
			continue
		}
		m := surfacecatalog.ExecutionMode(c.SurfaceID)
		if m != "" && !seenModes[m] {
			seenModes[m] = true
			p.modeSurfaces = append(p.modeSurfaces, c.SurfaceID)
		}
	}

	knobs := p.Knobs(derivedRule.Qualified()+"#when", RecipientCoordinator)
	var surfValues []string
	var surfFacts []string
	for _, k := range knobs {
		if strings.HasSuffix(k.Name, "surface_execution_mode") {
			t.Fatalf("unexpected direct-injection knob %q for derived fact paintedwolf.surface_execution_mode", k.Name)
		}
		if k.Name == "surface" {
			surfFacts = k.Facts
			for _, v := range k.Values {
				if s, ok := v.(string); ok {
					surfValues = append(surfValues, s)
				}
			}
		}
	}
	if !slices.Contains(surfFacts, "paintedwolf.surface_execution_mode") {
		t.Fatalf("surface knob Facts = %v, want paintedwolf.surface_execution_mode", surfFacts)
	}
	knobModes := map[string]bool{}
	for _, s := range surfValues {
		if !surfacecatalog.Declares(s) {
			t.Fatalf("surface knob value %q is not a declared catalog surface", s)
		}
		knobModes[surfacecatalog.ExecutionMode(s)] = true
	}
	for _, mode := range modes {
		if !knobModes[mode] {
			t.Fatalf("surface knob values %v omit declared execution mode %q", surfValues, mode)
		}
	}

	// 3. Verify real projection of paintedwolf.surface_execution_mode across
	// declared catalog surfaces under warm cache and reversed order.
	evalOrder := func(name string, order []string) {
		t.Helper()
		for _, mode := range order {
			surfaceID := modeToSurface[mode]
			gc := oar.NewGuardContext()
			gc.Anchor = oar.AnchorCoordinatorPostTurn
			gc.Session.Role = RecipientCoordinator
			gc.Session.Surface = surfaceID
			gc.Rejection.RejectObservation = "citations_required"
			vals, projErr := oar.ProjectActivation(gc)
			testutil.FailErr(t, name+" ProjectActivation "+surfaceID, projErr)
			gotMode, _ := vals["paintedwolf.surface_execution_mode"].(string)
			if gotMode != mode {
				t.Fatalf("%s (%s): projected surface_execution_mode = %q, want %q", name, surfaceID, gotMode, mode)
			}
		}
	}
	// Cold forward, warm forward, then warm reversed order.
	evalOrder("cold-forward", modes)
	evalOrder("warm-forward", modes)
	revModes := slices.Clone(modes)
	slices.Reverse(revModes)
	evalOrder("warm-reversed", revModes)
}
