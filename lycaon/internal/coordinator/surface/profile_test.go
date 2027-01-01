package surface_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/config/configtest"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestResolveTurnProfileImplementInvestigateFirstUser(t *testing.T) {
	p := surface.ResolveTurnProfile(api.CoordinatorRunContext{}, &api.Session{Posture: api.SessionPostureBuild}, []api.Message{visibleTurnMessage("Hello")})
	if p.SurfaceID != toolcontract.SurfaceImplementInvestigate {
		t.Fatalf("surface = %q want investigate default", p.SurfaceID)
	}
	askProfile := surface.ResolveTurnProfileForSurface(
		toolcontract.SurfaceImplementInvestigate,
		api.CoordinatorRunContext{
			RunID:                   "run-1",
			PhaseCoordinatorSurface: "plan_research",
			AdvanceWhenGateMet:      "coordinator",
		},
		&api.Session{Mode: api.SessionModeAsk},
	)
	if askProfile.SessionMode != api.SessionModeAsk || !askProfile.WorkflowActive {
		t.Fatalf("askProfile = %+v", askProfile)
	}
	if _, err := surface.CompileToolPlan(askProfile, 1); err != nil {
		testutil.FailErr(t, "CompileToolPlan ask workflow", err)
	}
}

func TestSelectSurfaceInvestigateDefersOperationalTools(t *testing.T) {
	plan, err := surface.CompileToolPlan(surface.TurnProfile{SurfaceID: toolcontract.SurfaceImplementInvestigate}, 1)
	testutil.FailErr(t, "CompileToolPlan", err)
	got := plan.DeferredNames()
	found := map[string]bool{}
	for _, name := range got {
		found[name] = true
	}
	if !found["scan_pack"] {
		t.Fatalf("deferred missing scan_pack: %v", got)
	}
	for _, name := range []string{"capture_page", "page_open", "page_act", "page_snapshot", "page_close"} {
		if !found[name] {
			t.Fatalf("deferred investigate tools missing %q: %v", name, got)
		}
	}
	sticky := plan.ImmediateNames()
	stickySet := make(map[string]bool, len(sticky))
	for _, name := range sticky {
		stickySet[name] = true
	}
	for _, name := range []string{"command", "command_output", "terminal_open", "terminal_send", "terminal_read", "terminal_snapshot", "terminal_close"} {
		if !stickySet[name] {
			t.Fatalf("investigate floor must offer %s: %v", name, sticky)
		}
	}
	for _, name := range []string{"capture_page", "page_open", "page_act"} {
		if stickySet[name] {
			t.Fatalf("sticky investigate schema includes deferred tool %q: %v", name, sticky)
		}
	}
	if stickySet["scan_pack"] {
		t.Fatalf("scan_pack should remain deferred: %v", sticky)
	}
}

func TestCompileToolPlansFromYAML(t *testing.T) {
	plans, err := surface.CompileToolPlans(1)
	testutil.FailErr(t, "CompileToolPlans", err)
	if len(plans) == 0 {
		t.Fatal("expected non-empty coordinator surfaces from YAML")
	}
	for _, id := range []string{"await_user", "plan_research", toolcontract.SurfaceImplementInvestigate} {
		if _, ok := plans[id]; !ok {
			t.Fatalf("missing surface %q", id)
		}
	}
}

func TestCompileToolPlansFailClosedOnEmpty(t *testing.T) {
	// Exclude the bundled catalog.
	configtest.Only(t, map[config.Rel]string{config.CoordinatorSurface: "{}\n"})
	_, err := surface.CompileToolPlans(1)
	if err == nil {
		t.Fatal("expected error for empty coordinator-surfaces.yaml")
	}
}

func TestCompileToolPlansFailClosedWithoutModeRef(t *testing.T) {
	configtest.Only(t, map[config.Rel]string{config.CoordinatorSurface: `
review_adjudicate:
  activity_label: Reviewing
  exit: submit_verdict
  floor: [submit_verdict]
no_folder_allowlist:
  floor: [submit_verdict]
`})
	_, err := surface.CompileToolPlans(1)
	if err == nil || !strings.Contains(err.Error(), "mode_ref is required") {
		t.Fatalf("err = %v, want missing mode_ref rejection", err)
	}
}

func TestCompileToolPlansAdmittedCommandMutationsCarryProgressTool(t *testing.T) {
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)
	catalog, err := surfacecatalog.Load()
	testutil.FailErr(t, "surfacecatalog.Load", err)
	plans, err := surface.CompileToolPlans(1)
	testutil.FailErr(t, "CompileToolPlans", err)

	mutation, err := toolcontract.NewCommandEffects(toolcontract.CommandMutation)
	testutil.FailErr(t, "NewCommandEffects(mutation)", err)

	mutating, readOnly := 0, 0
	for _, id := range catalog.SurfaceIDs() {
		plan := plans[id]
		if !plan.Addressable("command") {
			continue
		}
		effects, effErr := surfacecatalog.AdmittedCommandEffects(profiles, "coordinator", id)
		testutil.FailErr(t, "AdmittedCommandEffects("+id+")", effErr)
		if effects.Allows(mutation) {
			mutating++
			if !plan.Addressable(toolcontract.ToolUpdateProgress) {
				t.Errorf("surface %q admits command mutation without %s reach", id, toolcontract.ToolUpdateProgress)
			}
		} else {
			readOnly++
		}
	}
	if mutating == 0 || readOnly == 0 {
		t.Fatalf("expected both command-mutating and read-only surfaces, got mutating=%d readOnly=%d", mutating, readOnly)
	}
}
