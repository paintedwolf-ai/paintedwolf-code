package settings_test

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestEvaluateHostRule(t *testing.T) {
	rules := []settings.ApprovalRule{
		{Category: settings.ApprovalCategoryHost, Pattern: "github.com", Effect: settings.ApprovalEffectAsk},
		{Category: settings.ApprovalCategoryHost, Pattern: "*.npmjs.org", Effect: settings.ApprovalEffectAsk},
		{Category: settings.ApprovalCategoryHost, Pattern: "evil.example", Effect: settings.ApprovalEffectDeny},
		{Category: settings.ApprovalCategoryPath, Pattern: "src/**", Effect: settings.ApprovalEffectAsk}, // ignored
	}
	cases := map[string]struct {
		effect  settings.ApprovalEffect
		matched bool
	}{
		"github.com":         {settings.ApprovalEffectAsk, true},
		"registry.npmjs.org": {settings.ApprovalEffectAsk, true}, // subdomain wildcard
		"npmjs.org":          {settings.ApprovalEffectAsk, true}, // apex matches *.npmjs.org
		"evil.example":       {settings.ApprovalEffectDeny, true},
		"unlisted.example":   {"", false},
	}
	for host, want := range cases {
		rule, matched := settings.EvaluateHostRule(rules, host)
		if matched != want.matched || (matched && rule.Effect != want.effect) {
			t.Fatalf("host %q: got (%q, %v) want (%q, %v)", host, rule.Effect, matched, want.effect, want.matched)
		}
	}
}

// Overlapping host rules in one list resolve to the deny, whatever the order
// or breadth of its pattern.
func TestEvaluateHostRuleDenyWinsWithinList(t *testing.T) {
	deny := settings.ApprovalRule{Category: settings.ApprovalCategoryHost, Pattern: "*.example.com", Effect: settings.ApprovalEffectDeny}
	ask := settings.ApprovalRule{Category: settings.ApprovalCategoryHost, Pattern: "api.example.com", Effect: settings.ApprovalEffectAsk}
	for name, rules := range map[string][]settings.ApprovalRule{
		"deny first": {deny, ask},
		"ask first":  {ask, deny},
	} {
		rule, ok := settings.EvaluateHostRule(rules, "api.example.com")
		if !ok || rule.Effect != settings.ApprovalEffectDeny || rule.Pattern != "*.example.com" {
			t.Fatalf("%s: host rule = %#v matched=%v", name, rule, ok)
		}
	}
	// Among asks the most specific pattern is cited.
	broad := settings.ApprovalRule{Category: settings.ApprovalCategoryHost, Pattern: "*.example.com", Effect: settings.ApprovalEffectAsk}
	rule, ok := settings.EvaluateHostRule([]settings.ApprovalRule{ask, broad}, "api.example.com")
	if !ok || rule.Pattern != "api.example.com" {
		t.Fatalf("ask citation = %#v matched=%v", rule, ok)
	}
}

func TestEvaluateHostAndWriteRootLayersAreAdditive(t *testing.T) {
	hostLayers := settings.ApprovalRuleLayers{
		Device: []settings.ApprovalRule{{
			Category: settings.ApprovalCategoryHost, Pattern: "*.example.com", Effect: settings.ApprovalEffectDeny,
		}},
		Project: []settings.ApprovalRule{{
			Category: settings.ApprovalCategoryHost, Pattern: "api.example.com", Effect: settings.ApprovalEffectAsk,
		}},
	}
	if rule, ok := settings.EvaluateHostRuleLayers(hostLayers, "api.example.com"); !ok || rule.Effect != settings.ApprovalEffectDeny {
		t.Fatalf("host rule = %#v matched=%v", rule, ok)
	}

	root := filepath.Join(t.TempDir(), "cache")
	rootLayers := settings.ApprovalRuleLayers{
		Device: []settings.ApprovalRule{{
			Category: settings.ApprovalCategoryPath, Pattern: root, Effect: settings.ApprovalEffectDeny,
		}},
		Project: []settings.ApprovalRule{{
			Category: settings.ApprovalCategoryPath, Pattern: root, Effect: settings.ApprovalEffectAsk,
		}},
	}
	asking, denying := rulesFor(t, rootLayers, root)
	if len(asking) != 0 || len(denying) != 1 || denying[0].Effect != string(settings.ApprovalEffectDeny) {
		t.Fatalf("path rules = %#v, %#v", asking, denying)
	}
}

type fixedRuleLayers settings.ApprovalRuleLayers

func (l fixedRuleLayers) RuleLayers(context.Context, string) settings.ApprovalRuleLayers {
	return settings.ApprovalRuleLayers(l)
}

func rulesFor(t *testing.T, layers settings.ApprovalRuleLayers, path string) (asking, denying []hitl.ApprovalRuleMatch) {
	t.Helper()
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "open approvals", err)
	sources := settingstest.EmptySources()
	sources.ApprovalRules = fixedRuleLayers(layers)
	asking, denying, err = settings.NewRuleApprovalGate(store, sources).RulesForPath(t.Context(), hitl.ActionScope{}, path)
	testutil.FailErr(t, "find the rules", err)
	return asking, denying
}

func TestEvaluateHostRulePreservesAuthoredPattern(t *testing.T) {
	rule, ok := settings.EvaluateHostRule([]settings.ApprovalRule{{
		Category: settings.ApprovalCategoryHost, Pattern: "*.example.com", Effect: settings.ApprovalEffectAsk,
	}}, "api.example.com")
	if !ok || rule.Pattern != "*.example.com" {
		t.Fatalf("matched rule = %+v/%v", rule, ok)
	}
}

func TestPathRuleCoversTheFolderAndWhatIsInIt(t *testing.T) {
	rules := settings.ApprovalRuleLayers{Device: []settings.ApprovalRule{
		{Category: settings.ApprovalCategoryPath, Pattern: "/opt/cache", Effect: settings.ApprovalEffectAsk},
		{Category: settings.ApprovalCategoryPath, Pattern: "/srv/data", Effect: settings.ApprovalEffectDeny},
	}}
	for root, effect := range map[string]settings.ApprovalEffect{
		"/opt/cache/":       settings.ApprovalEffectAsk,
		"/opt/cache/subdir": settings.ApprovalEffectAsk,
		"/srv/data":         settings.ApprovalEffectDeny,
	} {
		asking, denying := rulesFor(t, rules, root)
		got := slices.Concat(asking, denying)
		if len(got) != 1 || got[0].Effect != string(effect) {
			t.Fatalf("root %q = %+v, want %q", root, got, effect)
		}
	}
	if asking, denying := rulesFor(t, rules, "/opt/cached"); len(asking)+len(denying) > 0 {
		t.Fatal("the rule covers a folder beside the one it names")
	}
}
