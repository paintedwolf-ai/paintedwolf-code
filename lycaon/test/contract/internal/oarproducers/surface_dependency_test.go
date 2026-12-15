package oarproducers

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/internal/casegen"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

func TestDerivedSurfaceExecutionModeBehavioralWitness(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	cat, err := surfacecatalog.Load()
	testutil.FailErr(t, "surfacecatalog.Load", err)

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
	if len(modes) < 2 || modeToSurface["investigate"] == "" {
		t.Fatalf("expected investigate plus another execution mode in surfacecatalog, got %v", modes)
	}

	content, err := extpacks.DiscoverStockContent()
	testutil.FailErr(t, "extpacks.DiscoverStockContent", err)
	eff := extpacks.Resolve(ctx, extpacks.ResolveInput{Packs: content, Desired: extpacks.EmptyDesired()})
	schemas, _, err := extpacks.LoadEffectiveToolSchemas(eff)
	testutil.FailErr(t, "extpacks.LoadEffectiveToolSchemas", err)
	h, err := NewHarness(eff, schemas, nil)
	testutil.FailErr(t, "NewHarness", err)

	rule, ok := h.Rules.Get("INVEST_CITATIONS_REQUIRED")
	if !ok || rule == nil {
		t.Fatal("stock catalog missing INVEST_CITATIONS_REQUIRED")
	}
	wRefs, err := oarcore.ConditionReferences(rule.When)
	testutil.FailErr(t, "oarcore.ConditionReferences", err)
	if slices.Contains(wRefs, "paintedwolf.surface") || !slices.Contains(wRefs, "paintedwolf.surface_execution_mode") {
		t.Fatalf("expected derived-only surface_execution_mode rule, got refs=%v", wRefs)
	}

	makeCoord := func(label, surfaceID string) AuthCell {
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

	// Pad 4 identical-surface cells so selectCellsForRejectedRule must rely on
	// its deduplication key (not the coordKept < 4 prefix) to keep each mode.
	var cells []AuthCell
	for i := range 4 {
		cells = append(cells, makeCoord(fmt.Sprintf("pad-%d", i), modeToSurface[modes[0]]))
	}
	for _, mode := range modes {
		cells = append(cells, makeCoord("mode-"+mode, modeToSurface[mode]))
	}
	cells = append(cells, AuthCell{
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
	})

	// Verify rejected-rule cell deduplication preserves every execution-mode
	// surface in both forward and reversed cell orders.
	checkDedup := func(order string, in []AuthCell) {
		t.Helper()
		seen := map[string]bool{}
		for _, c := range selectCellsForRejectedRule(rule, 0, in) {
			if c.Role == RecipientCoordinator {
				seen[surfacecatalog.ExecutionMode(c.SurfaceID)] = true
			}
		}
		for _, mode := range modes {
			if !seen[mode] {
				t.Errorf("%s deduplication dropped execution mode %q (surface %q)", order, mode, modeToSurface[mode])
			}
		}
	}
	checkDedup("forward", cells)
	revCells := slices.Clone(cells)
	slices.Reverse(revCells)
	checkDedup("reversed", revCells)

	p, err := NewCaseProducer(h, cells, func(gc *oar.GuardContext) string {
		if gc.Session.Role == "" {
			return RecipientUnscoped
		}
		return gc.Session.Role
	})
	testutil.FailErr(t, "NewCaseProducer", err)
	defer p.Close()

	site := rule.Qualified() + "#when"
	knobs := p.Knobs(site, RecipientCoordinator)
	investIdx, otherIdx, rejectIdx := -1, -1, -1
	var rejectKnobName string
	knobModes := map[string]bool{}
	for _, k := range knobs {
		if strings.HasSuffix(k.Name, "surface_execution_mode") {
			t.Fatalf("unexpected direct-injection knob %q for derived fact paintedwolf.surface_execution_mode", k.Name)
		}
		switch k.Name {
		case "surface":
			for i, v := range k.Values {
				s, _ := v.(string)
				if !surfacecatalog.Declares(s) {
					t.Fatalf("surface knob value %q is not a declared catalog surface", s)
				}
				m := surfacecatalog.ExecutionMode(s)
				knobModes[m] = true
				if m == "investigate" && investIdx < 0 {
					investIdx = i
				}
				if m != "investigate" && otherIdx < 0 {
					otherIdx = i
				}
			}
		case "gc.reject_observation", "data.reject_observation":
			for i, v := range k.Values {
				if v == "citations_required" {
					rejectKnobName = k.Name
					rejectIdx = i
				}
			}
		}
	}
	for _, mode := range modes {
		if !knobModes[mode] {
			t.Fatalf("surface knob omitted declared execution mode %q", mode)
		}
	}
	if investIdx < 0 || otherIdx < 0 || rejectIdx < 0 {
		t.Fatalf("missing required knob indices: invest=%d other=%d reject=%d (%q)", investIdx, otherIdx, rejectIdx, rejectKnobName)
	}

	// Evaluate the real rule on the SAME CaseProducer across alternating catalog
	// surfaces in forward and reversed order, holding reject_observation fixed.
	runOne := func(id string, surfIdx int, want bool) {
		t.Helper()
		setting := casegen.Setting{
			"surface":      surfIdx,
			rejectKnobName: rejectIdx,
		}
		vecs, runErr := p.Run(ctx, site, RecipientCoordinator, id, knobs, setting)
		testutil.FailErr(t, "CaseProducer.Run "+id, runErr)
		matched := false
		for _, v := range vecs {
			if v.Evaluated && v.Decision == want {
				matched = true
				break
			}
		}
		if !matched {
			t.Fatalf("%s (surfaceIdx=%d): got vectors %v, want Evaluated with Decision=%t", id, surfIdx, vecs, want)
		}
	}
	runOne("forward-invest", investIdx, true)
	runOne("forward-other", otherIdx, false)
	runOne("reversed-other", otherIdx, false)
	runOne("reversed-invest", investIdx, true)
}
