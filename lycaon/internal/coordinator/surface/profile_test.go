package surface

import (
	"github.com/lycaon/lycaon/internal/toolcontract"

	"strings"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/config/configtest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestResolveTurnProfileImplementInvestigateFirstUser(t *testing.T) {
	p := ResolveTurnProfile(api.CoordinatorRunContext{}, &api.Session{Posture: api.SessionPostureBuild}, []api.Message{visibleTurnMessage("Hello")})
	if p.SurfaceID != toolcontract.SurfaceImplementInvestigate {
		t.Fatalf("surface = %q want investigate default", p.SurfaceID)
	}
	askProfile := ResolveTurnProfileForSurface(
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
	if _, err := CompileToolPlan(askProfile, 1); err != nil {
		testutil.FailErr(t, "CompileToolPlan ask workflow", err)
	}
}

func TestSelectSurfaceInvestigateDefersOperationalTools(t *testing.T) {
	plan, err := CompileToolPlan(TurnProfile{SurfaceID: toolcontract.SurfaceImplementInvestigate}, 1)
	testutil.FailErr(t, "CompileToolPlan", err)
	got := plan.DeferredNames()
	found := map[string]bool{}
	for _, name := range got {
		found[name] = true
	}
	if !found["scan_pack"] {
		t.Fatalf("deferred missing scan_pack: %v", got)
	}
	for _, name := range []string{"capture_page", "page_open"} {
		if !found[name] {
			t.Fatalf("deferred investigate tools missing %q: %v", name, got)
		}
	}
	for _, name := range []string{"terminal_send", "terminal_read", "terminal_snapshot", "terminal_close"} {
		if plan.Addressable(name) {
			t.Fatalf("empty-baseline investigate plan unexpectedly offers %q without live terminal: %v", name, plan.AddressableNames())
		}
	}
	withTerminals := plan.Promote(toolcontract.Implied(toolcontract.ResourcePresence{Terminals: true})...)
	for _, name := range []string{"terminal_send", "terminal_snapshot", "terminal_close"} {
		if !withTerminals.Immediate(name) {
			t.Fatalf("terminal-promoted investigate plan missing %q: %v", name, withTerminals.ImmediateNames())
		}
	}
	if withTerminals.Addressable("terminal_read") {
		t.Fatalf("terminal-promoted investigate plan unexpectedly offered retired terminal_read: %v", withTerminals.AddressableNames())
	}
	sticky := plan.ImmediateNames()
	stickySet := make(map[string]bool, len(sticky))
	for _, name := range sticky {
		stickySet[name] = true
	}
	if !stickySet["command"] || !stickySet["terminal_open"] {
		t.Fatalf("investigate floor must offer command and terminal_open: %v", sticky)
	}
	for _, name := range []string{"capture_page", "page_open", "terminal_snapshot"} {
		if stickySet[name] {
			t.Fatalf("sticky investigate schema includes deferred tool %q: %v", name, sticky)
		}
	}
	if stickySet["scan_pack"] {
		t.Fatalf("scan_pack should remain deferred: %v", sticky)
	}
}

func TestCompileToolPlansFromYAML(t *testing.T) {
	plans, err := CompileToolPlans(1)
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
	_, err := CompileToolPlans(1)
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
	_, err := CompileToolPlans(1)
	if err == nil || !strings.Contains(err.Error(), "mode_ref is required") {
		t.Fatalf("err = %v, want missing mode_ref rejection", err)
	}
}
