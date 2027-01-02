package usernotice

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// OS_BELOW_FLOOR must declare scenarios for all six (component, reason) pairs
// and resolve each pair to its expected tier and scope without inferring from
// the YAML under test.
func TestOSBelowFloorScenariosCoverAllComponentReasonPairs(t *testing.T) {
	cfg, err := LoadNoticeDir(filepath.Join("..", "..", "config", "packs", "painted-wolf", "platform", "host", "user-notices"))
	testutil.FailErr(t, "load host/user-notices", err)

	entry, ok := cfg.UserNotices["OS_BELOW_FLOOR"]
	if !ok {
		t.Fatal("OS_BELOW_FLOOR entry missing from catalog")
	}
	catalog := NewCatalog(cfg)

	type pair struct {
		component string
		reason    string
	}
	type expectation struct {
		resolution string
		tier       string
		scope      string
		wantToken  string
	}
	required := map[pair]expectation{
		{component: "macos", reason: "below_floor"}:  {resolution: "below_floor", tier: TierCatastrophic, scope: ScopeApp, wantToken: "macOS"},
		{component: "macos", reason: "unreadable"}:   {resolution: "unreadable", tier: TierNonCatastrophic, scope: ScopeApp, wantToken: "macOS"},
		{component: "kernel", reason: "below_floor"}: {resolution: "below_floor", tier: TierCatastrophic, scope: ScopeApp, wantToken: "kernel"},
		{component: "kernel", reason: "unreadable"}:  {resolution: "unreadable", tier: TierNonCatastrophic, scope: ScopeApp, wantToken: "kernel"},
		{component: "glibc", reason: "below_floor"}:  {resolution: "below_floor", tier: TierCatastrophic, scope: ScopeApp, wantToken: "glibc"},
		{component: "glibc", reason: "unreadable"}:   {resolution: "unreadable", tier: TierNonCatastrophic, scope: ScopeApp, wantToken: "glibc"},
	}

	seen := map[pair]ScenarioEntry{}
	for _, s := range entry.Scenarios {
		comp, _ := s.Vars["component"].(string)
		reason, _ := s.Vars["reason"].(string)
		seen[pair{component: comp, reason: reason}] = s
	}

	for key, want := range required {
		scenario, found := seen[key]
		if !found {
			t.Errorf("OS_BELOW_FLOOR missing declared scenario for component=%q reason=%q", key.component, key.reason)
			continue
		}
		if scenario.Resolution != want.resolution {
			t.Errorf("scenario %q resolution = %q, want %q", scenario.ID, scenario.Resolution, want.resolution)
		}
		placement, ok := catalog.Placement("OS_BELOW_FLOOR", scenario.Vars)
		if !ok {
			t.Errorf("scenario %q did not resolve a placement", scenario.ID)
			continue
		}
		if placement.ID != want.resolution || placement.Tier != want.tier || placement.Scope != want.scope {
			t.Errorf("scenario %q placement = %+v, want id=%q tier=%q scope=%q",
				scenario.ID, placement, want.resolution, want.tier, want.scope)
		}
		copy, ok := catalog.Render("OS_BELOW_FLOOR", scenario.Vars)
		if !ok {
			t.Errorf("scenario %q did not render", scenario.ID)
			continue
		}
		if strings.Contains(copy.Title, "{{") || strings.Contains(copy.Message, "{{") || strings.Contains(copy.SuggestedAction, "{{") {
			t.Errorf("scenario %q left unrendered template tokens: %+v", scenario.ID, copy)
		}
		if !strings.Contains(copy.Message, want.wantToken) {
			t.Errorf("scenario %q message %q does not identify component %q", scenario.ID, copy.Message, want.wantToken)
		}
	}
}
