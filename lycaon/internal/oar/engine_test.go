package oar

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/testutil"
)

func schemaDir(t *testing.T) string {
	t.Helper()
	return filepath.Join(testutil.CheckoutRoot(t), "schemas")
}

// hintsDir is the shipped platform policy directory. It is bundled config, not
// a host path — the tests below load the same tree the binary ships.
func hintsDir(t *testing.T) extpacks.Source {
	t.Helper()
	return extpacks.Bundled(config.PlatformPolicy)
}

func loadStockRules(t *testing.T) *RuleSet {
	t.Helper()
	ensureCatalog(t)
	l, err := NewLoader(schemaDir(t))
	testutil.FailErr(t, "loader", err)
	rs, err := l.LoadEffectivePolicy()
	testutil.FailErr(t, "load stock", err)
	return rs
}

func TestCounterStoreIncrementReset(t *testing.T) {
	s := NewCounterStore()
	if s.Get("sess", "DOOM_LOOP_REPEAT", CounterFire) != 0 {
		t.Fatal("expected 0")
	}
	if got := s.Increment("sess", "DOOM_LOOP_REPEAT", CounterFire, 1); got != 1 {
		t.Fatalf("got %d", got)
	}
	s.Increment("sess", "DOOM_LOOP_REPEAT", CounterFire, 1)
	if s.Get("sess", "DOOM_LOOP_REPEAT", CounterFire) != 2 {
		t.Fatal("expected 2")
	}
	s.Reset("sess", "DOOM_LOOP_REPEAT", CounterFire)
	if s.Get("sess", "DOOM_LOOP_REPEAT", CounterFire) != 0 {
		t.Fatal("expected reset 0")
	}
}

func TestGuardContextLazyProvider(t *testing.T) {
	gc := NewGuardContext()
	calls := 0
	gc.RegisterProvider("paintedwolf.workers_idle", func(g *GuardContext) error {
		calls++
		g.Workers.WorkersIdle = true
		return nil
	})
	testutil.FailErr(t, "ensure", gc.Ensure("paintedwolf.workers_idle"))
	testutil.FailErr(t, "ensure again", gc.Ensure("paintedwolf.workers_idle"))
	if calls != 1 {
		t.Fatalf("provider called %d times", calls)
	}
	if !gc.Workers.WorkersIdle {
		t.Fatal("expected paintedwolf.workers_idle")
	}
}

func TestEvalHolderActivationCacheTracksLazyVersionAndCounters(t *testing.T) {
	if (*GuardContext)(nil).lazyVersion() != 0 {
		t.Fatal("expected nil GuardContext lazyVersion == 0")
	}
	gc := NewGuardContext()
	testutil.FailErr(t, "ensure unregistered", gc.Ensure("paintedwolf.unregistered"))
	if gc.lazyVersion() != 0 {
		t.Fatalf("unregistered Ensure bumped lazyVersion to %d", gc.lazyVersion())
	}

	holder := newEvalHolder(gc, nil, nil)
	if len((*evalHolder)(nil).obsFuncs()) == 0 {
		t.Fatal("expected nil evalHolder obsFuncs to be populated")
	}
	obs1 := holder.obsFuncs()
	obs2 := holder.obsFuncs()
	if len(obs1) == 0 || len(obs2) != len(obs1) {
		t.Fatal("expected cached obsFuncs")
	}

	gc.Counters.FireCount = 1
	gc.Counters.BreakerCount = 2
	act1 := holder.activationFor(gc, false)
	gc.Counters.FireCount = 3
	gc.Counters.BreakerCount = 4
	act2 := holder.activationFor(gc, false)
	if act2["fire_count"] != int64(3) || act2["breaker_count"] != int64(4) {
		t.Fatalf("expected updated counters in cached activation, got fire=%v breaker=%v", act2["fire_count"], act2["breaker_count"])
	}
	if act1["fire_count"] != int64(3) {
		t.Fatal("expected activationFor to reuse cached map when lazyVersion is unchanged")
	}

	detectorAct := holder.activationFor(gc, true)
	if detectorAct == nil || detectorAct["fire_count"] != int64(3) {
		t.Fatal("expected detector activation to project fresh map")
	}
	if (*evalHolder)(nil).activationFor(gc, false) == nil {
		t.Fatal("expected nil evalHolder activationFor to return map")
	}

	gc.RegisterProvider("paintedwolf.workers_idle", func(g *GuardContext) error {
		g.Workers.WorkersIdle = true
		return nil
	})
	testutil.FailErr(t, "ensure registered", gc.Ensure("paintedwolf.workers_idle"))
	if gc.lazyVersion() != 1 {
		t.Fatalf("expected lazyVersion == 1 after provider run, got %d", gc.lazyVersion())
	}
	act3 := holder.activationFor(gc, false)
	if act3["paintedwolf.workers_idle"] != true {
		t.Fatal("expected recomputed activation to include lazy provider fact")
	}
}

func TestValidateConditionRejectsUnknownFact(t *testing.T) {
	err := checkWhenAgainstSpec("workers_idel == true", nil)
	if err == nil {
		t.Fatal("expected error for unknown fact")
	}
}

func TestEvaluateConditionGroundingFacts(t *testing.T) {
	gc := NewGuardContext()
	gc.Grounding.ClaimsCompletion = true
	gc.Grounding.HasMatchingLedgerJob = false
	gc.Counters.BreakerCount = 2
	when := `paintedwolf.claims_completion && !paintedwolf.has_matching_ledger_job && breaker_count < 3`
	ok, err := EvaluateCondition(when, gc)
	testutil.FailErr(t, "eval", err)
	if !ok {
		t.Fatal("expected fire")
	}
	gc.Counters.BreakerCount = 3
	ok, err = EvaluateCondition(when, gc)
	testutil.FailErr(t, "eval2", err)
	if ok {
		t.Fatal("expected not fire at breaker_count >= 3")
	}
}

func TestPathOutsideScopeReadsTheCurrentTool(t *testing.T) {
	gc := NewGuardContext()
	gc.Access.PathOutsideScopeByTool = map[string]bool{"read": true}
	for tool, want := range map[string]bool{"read": true, "write": false} {
		gc.ObserveToolCall(tool, nil)
		ok, err := EvaluateCondition(`path_outside_scope`, gc)
		testutil.FailErr(t, "eval", err)
		if ok != want {
			t.Fatalf("path_outside_scope for %s = %v, want %v", tool, ok, want)
		}
	}
}

func TestFlowMatches(t *testing.T) {
	if !FlowMatches([]string{"read", "edit", "command"}, []string{"read", "command"}) {
		t.Fatal("expected subsequence match")
	}
	if FlowMatches([]string{"read", "edit"}, []string{"command"}) {
		t.Fatal("expected no match")
	}
}

func TestLoadCorpusValidates(t *testing.T) {
	rs := loadStockRules(t)
	if rs.Len() < 200 {
		t.Fatalf("expected many OAR rules, got %d", rs.Len())
	}
	for _, code := range []string{
		"SPEC_POSTURE_STATE_FORBIDDEN",
		"SPEC_POSTURE_DELEGATION_FORBIDDEN",
		"DISALLOWED_AGENT",
	} {
		r, ok := rs.Get(code)
		if !ok {
			t.Fatalf("missing %s", code)
		}
		if strings.TrimSpace(r.When) == "" {
			t.Fatalf("%s: expected condition", code)
		}
	}
}

func TestEvaluateBlockObservedPostureRefusal(t *testing.T) {
	rs := loadStockRules(t)
	l, err := NewLoader(schemaDir(t))
	testutil.FailErr(t, "loader", err)
	p := NewGuardPipeline(rs, l, NewCounterStore())
	p.EnableAnchor(AnchorToolRejected)

	gc := NewGuardContext()
	gc.Invocation.Tool = "state_start"
	gc.Session.SessionPosture = "spec"
	gc.ObservedRejectCode = "SPEC_POSTURE_STATE_FORBIDDEN"
	res, err := p.EvaluateBlock(t.Context(), AnchorToolRejected, gc)
	testutil.FailErr(t, "eval", err)
	if res.Decision == nil || res.Decision.Code != "SPEC_POSTURE_STATE_FORBIDDEN" {
		t.Fatalf("decision = %#v", res.Decision)
	}
	if res.Decision.Effect != oarcore.EffectBlock {
		t.Fatalf("effect %s", res.Decision.Effect)
	}
}

func TestIntegrityWhenCompile(t *testing.T) {
	ensureCatalog(t)
	l, err := NewLoader(schemaDir(t))
	testutil.FailErr(t, "loader", err)
	rs, err := l.LoadDir(hintsDir(t))
	testutil.FailErr(t, "load", err)
	cfg, err := guidance.LoadHintConfig(hintsDir(t))
	testutil.FailErr(t, "hints", err)
	reg := filepath.Join(t.TempDir(), "guidance_registry.json")
	// Temp registry so the check does not write the repo file.
	testutil.FailErr(t, "sync registry", SyncRegistryFromHintConfig(cfg, reg))
	rep, err := CheckIntegrity(hintsDir(t), reg, rs, cfg)
	testutil.FailErr(t, "integrity", err)
	if rep.ConditionsValidated < 7 {
		t.Fatalf("expected >=7 validated conditions, got %d", rep.ConditionsValidated)
	}
	if len(rep.RegistryMissing) > 0 {
		t.Fatalf("registry missing %d codes (e.g. %v)", len(rep.RegistryMissing), rep.RegistryMissing[:min(5, len(rep.RegistryMissing))])
	}
	if len(rep.RegistryOrphans) > 0 {
		t.Fatalf("registry orphans %v", rep.RegistryOrphans)
	}
}

func TestSyncRegistryThreadsReferences(t *testing.T) {
	dir := t.TempDir()
	body := `hint_codes:
  DEMO_OWASP_TAG:
    spec_version: "1.0"
    id: DEMO_OWASP_TAG
    kind: policy
    on: tool.pre_invoke
    effect: block
    when: "true"
    selector: {}
    what: demo
    references:
      owasp_llm: [LLM01]
      mitre_atlas: [AML.T0051]
    x-paintedwolf-emit: guard:test
    x-paintedwolf-category: recoverable
`
	testutil.FailErr(t, "write", os.WriteFile(filepath.Join(dir, "DEMO_OWASP_TAG.yaml"), []byte(body), 0o600))
	regPath := filepath.Join(t.TempDir(), "guidance_registry.json")
	cfg, err := guidance.LoadHintConfig(extpacks.OnDisk(dir))
	testutil.FailErr(t, "load hints", err)
	testutil.FailErr(t, "sync", SyncRegistryFromHintConfig(cfg, regPath))
	raw, err := os.ReadFile(regPath)
	testutil.FailErr(t, "read", err)
	var doc struct {
		HintCodes map[string]map[string]any `json:"hint_codes"`
	}
	testutil.FailErr(t, "json", json.Unmarshal(raw, &doc))
	row := doc.HintCodes["DEMO_OWASP_TAG"]
	refs, ok := row["references"].(map[string]any)
	if !ok {
		t.Fatalf("missing references: %#v", row)
	}
	owasp, _ := refs["owasp_llm"].([]any)
	if len(owasp) != 1 || owasp[0] != "LLM01" {
		t.Fatalf("owasp_llm=%#v", refs["owasp_llm"])
	}
}

func TestSyncRegistryFromStockIncludesNonPlatformPack(t *testing.T) {
	reg := filepath.Join(t.TempDir(), "guidance_registry.json")
	testutil.FailErr(t, "sync stock", SyncRegistryFromStock(reg))
	raw, err := os.ReadFile(reg)
	testutil.FailErr(t, "read", err)
	var doc struct {
		HintCodes map[string]map[string]any `json:"hint_codes"`
	}
	testutil.FailErr(t, "json", json.Unmarshal(raw, &doc))
	// Non-platform packs must land; a platform-only DefaultDir sync drops these.
	for _, code := range []string{
		"ASK_USER_ALREADY_PENDING",      // hitl
		"BROWSER_UNAVAILABLE",           // browser
		"SECURITY_DISABLED",             // scan-guidance
		"POLICY_WRITE_REQUIRES_COMMAND", // platform
	} {
		if _, ok := doc.HintCodes[code]; !ok {
			t.Fatalf("stock sync missing %s (got %d codes)", code, len(doc.HintCodes))
		}
	}
	if n := len(doc.HintCodes); n < 300 {
		t.Fatalf("stock sync too small: %d codes (expected full pack union)", n)
	}
}

func TestRetiredRiskFactRequiresExplicitToolCategories(t *testing.T) {
	t.Parallel()
	if err := checkWhenAgainstSpec("paintedwolf.high_risk_tool", nil); err == nil || !strings.Contains(err.Error(), "paintedwolf.high_risk_tool") {
		t.Fatalf("retired fact load error = %v", err)
	}
	const condition = `(paintedwolf.tool_is_state || paintedwolf.tool_is_delegation || paintedwolf.tool_is_handoff || paintedwolf.tool_is_task)`
	for _, tc := range []struct {
		tool string
		want bool
	}{
		{"state_start", true}, {"plan_from_blueprint", true}, {"handoff_complete", true}, {"task", true}, {"read", false}, {"command", false},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			t.Parallel()
			facts := NewGuardContext()
			facts.Invocation.Tool = tc.tool
			facts.DeriveToolClassFacts()
			got, err := EvaluateCondition(condition, facts)
			testutil.FailErr(t, "evaluate explicit tool categories", err)
			if got != tc.want {
				t.Fatalf("policy match = %v, want %v", got, tc.want)
			}
		})
	}
}
