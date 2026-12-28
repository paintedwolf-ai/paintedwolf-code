package contract

import (
	"context"
	"errors"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/preflight"
	"github.com/lycaon/lycaon/internal/usernotice"
	wire "github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

// TestUserNoticeVisibleEntriesRenderClean covers every conditional fixture branch.
func TestUserNoticeVisibleEntriesRenderClean(t *testing.T) {
	t.Parallel()
	cfg := loadUserNoticeConfig(t)
	catalog := usernotice.NewCatalog(cfg)

	for code, entry := range cfg.UserNotices {
		if !entry.IsUserVisible() {
			continue
		}
		for _, ctx := range scenarioVarSetsForEntry(entry) {
			copy := catalog.RenderWire(code, ctx.vars)
			blob := strings.Join([]string{copy.Title, copy.Message, copy.SuggestedAction}, "\n")
			if strings.TrimSpace(copy.Title) == "" || strings.TrimSpace(copy.Message) == "" {
				t.Fatalf("%s scenario %q: RenderWire produced empty title/message: %#v", code, ctx.id, copy)
			}
			if strings.TrimSpace(copy.SuggestedAction) == "" {
				t.Fatalf("%s scenario %q: RenderWire produced empty suggested_action", code, ctx.id)
			}
			if strings.Contains(blob, "{{") || strings.Contains(blob, "{%") {
				t.Fatalf("%s scenario %q: unrendered template in copy: %q", code, ctx.id, blob)
			}
			if ctx.resolution != "" {
				res, ok := entry.Notification.Resolve(ctx.vars)
				if !ok || res.ID != ctx.resolution {
					t.Fatalf("%s scenario %q: Resolve(%v) = (%#v, %v), want resolution %q", code, ctx.id, ctx.vars, res, ok, ctx.resolution)
				}
			}
		}
	}
}

func TestOSBelowFloorRealProbeSelectionAndTier(t *testing.T) {
	t.Parallel()
	cfg := loadUserNoticeConfig(t)
	entry, ok := cfg.UserNotices[preflight.CodeOSBelowFloor]
	if !ok {
		t.Fatalf("stock user notices missing %s", preflight.CodeOSBelowFloor)
	}
	catalog := usernotice.NewCatalog(cfg)

	detailToVars := func(detail map[string]string) map[string]any {
		vars := make(map[string]any, len(detail))
		for k, v := range detail {
			vars[k] = v
		}
		return vars
	}

	findOSResult := func(results []preflight.Result) (preflight.Result, bool) {
		for _, r := range results {
			if r.ID == "os_version" {
				return r, true
			}
		}
		return preflight.Result{}, false
	}

	// 1. Real below-floor probe selects catastrophic/app resolution.
	belowEnv := preflight.Env{
		ConfigDir:    t.TempDir(),
		OSProductVer: func() (string, error) { return "1.0", nil },
		LibcVersion:  func() (string, error) { return "99.0", nil },
	}
	belowResults, _ := preflight.Default().Run(context.Background(), belowEnv)
	belowRes, found := findOSResult(belowResults)
	if !found || belowRes.Status != preflight.StatusBlocked || belowRes.Code != preflight.CodeOSBelowFloor {
		t.Fatalf("below-floor os_version result = (%+v, %v), want blocked/%s", belowRes, found, preflight.CodeOSBelowFloor)
	}
	if belowRes.Detail["reason"] != preflight.ReasonOSBelowFloor {
		t.Fatalf("below-floor reason = %q, want %q", belowRes.Detail["reason"], preflight.ReasonOSBelowFloor)
	}
	belowVars := detailToVars(belowRes.Detail)
	belowResolved, ok := entry.Notification.Resolve(belowVars)
	if !ok || belowResolved.ID != "below_floor" || belowResolved.Tier != usernotice.TierCatastrophic || belowResolved.Scope != usernotice.ScopeApp {
		t.Fatalf("below-floor Resolve(%v) = (%#v, %v), want id=below_floor tier=%s scope=%s", belowVars, belowResolved, ok, usernotice.TierCatastrophic, usernotice.ScopeApp)
	}
	belowCopy := catalog.RenderWire(preflight.CodeOSBelowFloor, belowVars)
	if strings.TrimSpace(belowCopy.Title) == "" || strings.TrimSpace(belowCopy.Message) == "" || strings.Contains(belowCopy.Message, "{{") {
		t.Fatalf("below-floor RenderWire invalid: %#v", belowCopy)
	}

	// 2. Real unreadable probe selects non_catastrophic/app resolution.
	unreadableEnv := preflight.Env{
		ConfigDir:    t.TempDir(),
		OSProductVer: func() (string, error) { return "", errors.New("version unreadable") },
		LibcVersion:  func() (string, error) { return "99.0", nil },
	}
	unreadableResults, _ := preflight.Default().Run(context.Background(), unreadableEnv)
	unreadableRes, found := findOSResult(unreadableResults)
	if !found || unreadableRes.Status != preflight.StatusDegraded || unreadableRes.Code != preflight.CodeOSBelowFloor {
		t.Fatalf("unreadable os_version result = (%+v, %v), want degraded/%s", unreadableRes, found, preflight.CodeOSBelowFloor)
	}
	if unreadableRes.Detail["reason"] != preflight.ReasonOSUnreadable {
		t.Fatalf("unreadable reason = %q, want %q", unreadableRes.Detail["reason"], preflight.ReasonOSUnreadable)
	}
	unreadableVars := detailToVars(unreadableRes.Detail)
	unreadableResolved, ok := entry.Notification.Resolve(unreadableVars)
	if !ok || unreadableResolved.ID != "unreadable" || unreadableResolved.Tier != usernotice.TierNonCatastrophic || unreadableResolved.Scope != usernotice.ScopeApp {
		t.Fatalf("unreadable Resolve(%v) = (%#v, %v), want id=unreadable tier=%s scope=%s", unreadableVars, unreadableResolved, ok, usernotice.TierNonCatastrophic, usernotice.ScopeApp)
	}
	unreadableCopy := catalog.RenderWire(preflight.CodeOSBelowFloor, unreadableVars)
	if strings.TrimSpace(unreadableCopy.Title) == "" || strings.TrimSpace(unreadableCopy.Message) == "" || strings.Contains(unreadableCopy.Message, "{{") {
		t.Fatalf("unreadable RenderWire invalid: %#v", unreadableCopy)
	}
	if unreadableCopy.Title == belowCopy.Title || unreadableCopy.Message == belowCopy.Message {
		t.Fatalf("unreadable and below-floor copy must differ: below=%#v unreadable=%#v", belowCopy, unreadableCopy)
	}

	// 3. Healthy control produces StatusOK and never emits OS_BELOW_FLOOR.
	healthyEnv := preflight.Env{
		ConfigDir:    t.TempDir(),
		OSProductVer: func() (string, error) { return "99.0.0", nil },
		LibcVersion:  func() (string, error) { return "99.0", nil },
	}
	healthyResults, _ := preflight.Default().Run(context.Background(), healthyEnv)
	healthyRes, found := findOSResult(healthyResults)
	if !found || healthyRes.Status != preflight.StatusOK || healthyRes.Code != "" {
		t.Fatalf("healthy os_version result = (%+v, %v), want ok with empty code", healthyRes, found)
	}

	// 4. Explicit kernel unreadable vs kernel below-floor resolution against stock YAML
	//    using independent expected tiers (not derived from scenario metadata).
	kernelBelowVars := map[string]any{"reason": "below_floor", "component": "kernel", "want": "6.2", "got": "5.15.0"}
	kernelUnreadableVars := map[string]any{"reason": "unreadable", "component": "kernel"}
	kb, ok := entry.Notification.Resolve(kernelBelowVars)
	if !ok || kb.ID != "below_floor" || kb.Tier != usernotice.TierCatastrophic || kb.Scope != usernotice.ScopeApp {
		t.Fatalf("kernel below_floor Resolve = (%#v, %v), want catastrophic/app", kb, ok)
	}
	ku, ok := entry.Notification.Resolve(kernelUnreadableVars)
	if !ok || ku.ID != "unreadable" || ku.Tier != usernotice.TierNonCatastrophic || ku.Scope != usernotice.ScopeApp {
		t.Fatalf("kernel unreadable Resolve = (%#v, %v), want non_catastrophic/app", ku, ok)
	}
	kbCopy := catalog.RenderWire(preflight.CodeOSBelowFloor, kernelBelowVars)
	kuCopy := catalog.RenderWire(preflight.CodeOSBelowFloor, kernelUnreadableVars)
	if strings.TrimSpace(kuCopy.Title) == "" || strings.TrimSpace(kuCopy.Message) == "" || kuCopy.Title == kbCopy.Title || kuCopy.Message == kbCopy.Message {
		t.Fatalf("kernel unreadable vs below-floor copy invalid: below=%#v unreadable=%#v", kbCopy, kuCopy)
	}
}

func TestUserNoticeContextSchemaDocumented(t *testing.T) {
	cfg := loadUserNoticeConfig(t)
	promptFixtures := contextFromPromptErrorFixtures()
	preflightFixtures := preflightDetailFixtures(t)

	var violations []string
	for code, entry := range cfg.UserNotices {
		keys := contextSchemaKeys(entry)
		if len(keys) == 0 {
			continue
		}
		// HTTP handler details have their own contract.
		if len(entry.Surfaces) == 1 && entry.HasSurface("http") {
			continue
		}
		fixture, ok := preflightFixtures[code]
		producer := "probe Detail"
		if code == string(wire.NoticeCodeCoordinatorNotContinued) {
			fixture, ok = usernotice.ContinuationContext(string(wire.ContinuationReasonNoOpenRequest), wire.ContinuationActionPlanApproval), true
			producer = "ContinuationContext"
		} else if !entry.HasSurface("preflight") {
			fixture, ok = promptFixtures[code]
			producer = "ContextFromPromptError"
		}
		if !ok {
			violations = append(violations, code+": context_schema declared but no "+producer+" fixture in contract test")
			continue
		}
		for _, key := range keys {
			if _, ok := fixture[key]; !ok {
				violations = append(violations, code+": context_schema key "+key+" never emitted by "+producer+" fixture")
			}
		}
	}
	contractcheck.FailViolations(t, "user notice context_schema drift", violations)
}

func TestUserNoticeDefaultsRender(t *testing.T) {
	cfg := loadUserNoticeConfig(t)
	catalog := usernotice.NewCatalog(cfg)
	def := catalog.RenderWire("totally_unknown_code", nil)
	if def.Title != cfg.Defaults.Title {
		t.Fatalf("defaults title = %q want %q", def.Title, cfg.Defaults.Title)
	}
}

func TestUserNoticeUseDefaultsEntriesRenderDefaults(t *testing.T) {
	cfg := loadUserNoticeConfig(t)
	catalog := usernotice.NewCatalog(cfg)
	for code, entry := range cfg.UserNotices {
		if !entry.UsesDefaults() {
			continue
		}
		got := catalog.RenderWire(code, nil)
		want := catalog.RenderWire("totally_unknown_code", nil)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s use_defaults RenderWire = %#v want defaults %#v", code, got, want)
		}
	}
}

type scenarioVarSet struct {
	id         string
	resolution string
	vars       map[string]any
}

// scenarioVarSetsForEntry returns one var set per declared fixture, so callers
// exercise every branch a conditional template can take. An entry with no
// fixtures still yields one empty set, which is the "no vars" case.
func scenarioVarSetsForEntry(entry usernotice.Entry) []scenarioVarSet {
	if len(entry.Scenarios) == 0 {
		return []scenarioVarSet{{id: "(none)"}}
	}
	out := make([]scenarioVarSet, 0, len(entry.Scenarios))
	for _, sc := range entry.Scenarios {
		out = append(out, scenarioVarSet{id: sc.ID, resolution: sc.Resolution, vars: sc.Vars})
	}
	return out
}

// contextSchemaKeys returns every documented context key. Required keys count
// too: a discriminator is required, and an unsupplied discriminator would leave
// the notice with no resolvable tier.
func contextSchemaKeys(entry usernotice.Entry) []string {
	if entry.ContextSchema == nil {
		return nil
	}
	var out []string
	for _, group := range []string{"required", "optional"} {
		raw, ok := entry.ContextSchema[group]
		if !ok {
			continue
		}
		list, ok := raw.([]any)
		if !ok {
			continue
		}
		for _, item := range list {
			s, ok := item.(string)
			if ok && strings.TrimSpace(s) != "" {
				out = append(out, s)
			}
		}
	}
	sort.Strings(out)
	return out
}
