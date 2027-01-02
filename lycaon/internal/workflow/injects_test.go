package workflow_test

import (
	"maps"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
)

func TestEffectiveAnchorRegistryIncludesWorkflowInjects(t *testing.T) {
	reg, err := anchor.LoadRegistryFromConfigRoot()
	testutil.FailErr(t, "LoadRegistryFromConfigRoot", err)

	b, err := reg.ResolveInform(anchor.PhaseEntered, anchor.MatchContext{
		Surface:         "phase",
		Phase:           "plan",
		Workflow:        "recon-pack",
		WorkflowVersion: "1.0.0",
	})
	if err != nil || b == nil || b.Render != "coordinator-recon-pack-plan" {
		t.Fatalf("recon-pack plan inject: err=%v render=%q tier=%q", err, bindingRender(b), bindingTier(b))
	}
	if b.Tier != "workflow" {
		t.Fatalf("tier = %q want workflow", b.Tier)
	}

	// 1.0.0 run gets 1.0.0 prompt
	challenge100, err := reg.ResolveInform(anchor.PhaseEntered, anchor.MatchContext{
		Surface: "phase", Phase: "challenge", Workflow: "security-survey", WorkflowVersion: "1.0.0",
	})
	if err != nil || challenge100 == nil || challenge100.Render != "coordinator-security-challenge" {
		t.Fatalf("security challenge 1.0.0 inject: err=%v render=%q", err, bindingRender(challenge100))
	}

	// 2.0.0 run gets 2.0.0 prompt
	challenge200, err := reg.ResolveInform(anchor.PhaseEntered, anchor.MatchContext{
		Surface: "phase", Phase: "challenge", Workflow: "security-survey", WorkflowVersion: "2.0.0",
	})
	if err != nil || challenge200 == nil || challenge200.Render != "coordinator-security-challenge" {
		t.Fatalf("security challenge 2.0.0 inject: err=%v render=%q", err, bindingRender(challenge200))
	}

	for phase, render := range map[string]string{
		"execute":    "coordinator-fanout-execute",
		"reconcile":  "coordinator-recon-reconcile",
		"drill_plan": "coordinator-recon-drill-plan",
		"drill":      "coordinator-fanout-execute",
		"report":     "coordinator-topology-synthesis",
	} {
		binding, err := reg.ResolveInform(anchor.PhaseEntered, anchor.MatchContext{
			Surface:         "phase",
			Phase:           phase,
			Workflow:        "recon-pack",
			WorkflowVersion: "1.0.0",
		})
		if err != nil || binding == nil || binding.Render != render {
			t.Fatalf("recon-pack %s inject: err=%v render=%q want %q", phase, err, bindingRender(binding), render)
		}
	}

	// Isolation: options does not see recon-pack's plan inject.
	b, err = reg.ResolveInform(anchor.PhaseEntered, anchor.MatchContext{
		Surface:         "phase",
		Phase:           "plan",
		Workflow:        "options",
		WorkflowVersion: "1.0.0",
	})
	if err != nil {
		t.Fatalf("resolve options inject: %v", err)
	}
	if b != nil && b.Render == "coordinator-fanout-plan" {
		t.Fatal("recon-pack inject leaked into options session")
	}
}

func TestReconPackProgressivePhaseShape(t *testing.T) {
	reg, err := workflowdef.RegistryFromDirs("")
	testutil.FailErr(t, "RegistryFromDirs", err)
	manifest, err := reg.Get("recon-pack", "1.0.1")
	testutil.FailErr(t, "Get recon-pack", err)

	wantNext := map[string]string{
		"plan":       "execute",
		"execute":    "reconcile",
		"reconcile":  "report",
		"drill_plan": "drill",
		"drill":      "report",
		"report":     "done",
	}
	for phaseID, next := range wantNext {
		phase, ok := manifest.PhaseByID(phaseID)
		if !ok {
			t.Fatalf("recon-pack missing phase %q", phaseID)
		}
		if phase.Next != next {
			t.Fatalf("recon-pack phase %q next = %q want %q", phaseID, phase.Next, next)
		}
	}

	reconcile, _ := manifest.PhaseByID("reconcile")
	if reconcile.CoordinatorSurface != "recon_reconcile" {
		t.Fatalf("reconcile surface = %q", reconcile.CoordinatorSurface)
	}
	for _, transitionID := range []string{"deepen", "report"} {
		edge, ok := reconcile.TransitionByID(transitionID)
		if !ok {
			t.Fatalf("reconcile missing transition %q", transitionID)
		}
		if len(edge.Actors) != 1 || edge.Actors[0] != workflowdef.TransitionActorCoordinator {
			t.Fatalf("reconcile transition %q actors = %v", transitionID, edge.Actors)
		}
	}
}

func bindingRender(b *anchor.Binding) string {
	if b == nil {
		return ""
	}
	return b.Render
}

func bindingTier(b *anchor.Binding) string {
	if b == nil {
		return ""
	}
	return string(b.Tier)
}

func TestReconPackGuidanceResolvesWithPlanPackDisabled(t *testing.T) {
	packs, err := extpacks.DiscoverStockContent()
	testutil.FailErr(t, "DiscoverStockContent", err)

	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)
	reader, err := prompts.NewReader(prompts.HostFacts{
		Profiles:    profiles,
		RootCount:   1,
		WebSearch:   true,
		SessionMode: "agent",
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		Declared:  true,
	})
	testutil.FailErr(t, "NewReader coordinator", err)

	baseEngine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{
		ModuleRoot: configlayout.FindModuleRoot(),
	})

	matchCtx := anchor.MatchContext{
		Surface:         "phase",
		Phase:           "plan",
		Workflow:        "recon-pack",
		WorkflowVersion: "1.0.0",
	}

	resolveAndRender := func(t *testing.T, eff *extpacks.EffectiveCatalog) (*anchor.Binding, string, string) {
		t.Helper()
		reg, err := anchor.LoadRegistryFromConfigRootWithCatalog(eff)
		testutil.FailErr(t, "LoadRegistryFromConfigRootWithCatalog", err)
		binding, err := reg.ResolveInform(anchor.PhaseEntered, matchCtx)
		testutil.FailErr(t, "ResolveInform recon-pack plan", err)
		if binding == nil || binding.Render == "" {
			t.Fatalf("expected resolved inform binding with render template, got %+v", binding)
		}

		// Render the real selected template through the prompt engine wired to eff.
		realRendered, err := baseEngine.WithEffectiveCatalog(eff).RenderKick(
			t.Context(), reader, binding.Render, map[string]any{"max_fanout_legs": 7},
		)
		testutil.FailErr(t, "RenderKick stock template", err)
		if strings.TrimSpace(realRendered) == "" {
			t.Fatal("expected non-empty rendered guidance from real template")
		}

		// Replace the selected guidance unit in a cloned effective catalog to observe
		// parameter flow without asserting production prose.
		unitKey := "guidance/" + binding.Render
		existing, ok := eff.Loaded[unitKey]
		if !ok {
			t.Fatalf("effective catalog missing loaded unit %q", unitKey)
		}
		clonedLoaded := maps.Clone(eff.Loaded)
		clonedUnits := maps.Clone(eff.Units)
		existing.Content = []byte("captured_max_fanout={{ max_fanout_legs }}")
		clonedLoaded[unitKey] = existing
		clonedUnits[unitKey] = existing
		probeEff := &extpacks.EffectiveCatalog{
			Revision: eff.Revision + "-probe",
			Units:    clonedUnits,
			Loaded:   clonedLoaded,
		}
		probed, err := baseEngine.WithEffectiveCatalog(probeEff).RenderKick(
			t.Context(), reader, binding.Render, map[string]any{"max_fanout_legs": 7},
		)
		testutil.FailErr(t, "RenderKick controlled replacement template", err)
		return binding, realRendered, strings.TrimSpace(probed)
	}

	// Stock control: all packs enabled.
	effStock := extpacks.Resolve(t.Context(), extpacks.ResolveInput{
		Packs:   packs,
		Desired: extpacks.EmptyDesired(),
	})
	stockBinding, _, stockProbe := resolveAndRender(t, effStock)
	if stockProbe != "captured_max_fanout=7" {
		t.Fatalf("stock control parameter flow = %q, want captured_max_fanout=7", stockProbe)
	}

	// Plan pack disabled: recon-pack plan phase still resolves and renders identically.
	disabled := false
	effNoPlan := extpacks.Resolve(t.Context(), extpacks.ResolveInput{
		Packs: packs,
		Desired: extpacks.DesiredState{
			Format: extpacks.DesiredFormat,
			Packs:  []extpacks.DesiredPack{{ID: "painted-wolf/plan", Enabled: &disabled}},
			Own:    map[string]string{},
		},
	})
	if _, _, planStillLoaded := effNoPlan.UnitContent("workflows/plan"); planStillLoaded {
		t.Fatal("painted-wolf/plan workflow must be disabled in this test")
	}
	if _, _, reconLoaded := effNoPlan.UnitContent("workflows/recon-pack"); !reconLoaded {
		t.Fatal("painted-wolf/recon-pack workflow must remain enabled when plan is disabled")
	}
	noPlanBinding, _, noPlanProbe := resolveAndRender(t, effNoPlan)
	if noPlanBinding.Render != stockBinding.Render || noPlanBinding.Tier != stockBinding.Tier {
		t.Fatalf("plan-disabled binding = (%q, %q), want stock (%q, %q)",
			noPlanBinding.Render, noPlanBinding.Tier, stockBinding.Render, stockBinding.Tier)
	}
	if noPlanProbe != "captured_max_fanout=7" {
		t.Fatalf("plan-disabled parameter flow = %q, want captured_max_fanout=7", noPlanProbe)
	}
}
