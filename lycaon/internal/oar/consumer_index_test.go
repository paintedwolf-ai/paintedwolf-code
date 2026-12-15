package oar

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestIndexRuleSetConsumersParsesConditionsCopyNextStepsAndHints(t *testing.T) {
	t.Parallel()

	env := &oarcore.Environment{
		Facts: map[string]oarcore.FactDecl{
			"tool":                  {Type: oarcore.TypeString},
			"fire_count":            {Type: oarcore.TypeInt},
			"breaker_count":         {Type: oarcore.TypeInt},
			"paintedwolf.alpha":     {Type: oarcore.TypeBool},
			"paintedwolf.beta":      {Type: oarcore.TypeString},
			"paintedwolf.gamma":     {Type: oarcore.TypeString},
			"paintedwolf.delta":     {Type: oarcore.TypeString},
			"paintedwolf.req_only":  {Type: oarcore.TypeString},
			"paintedwolf.prog_fact": {Type: oarcore.TypeString},
			"paintedwolf.probe_ref": {Type: oarcore.TypeString},
			"paintedwolf.arg_fact":  {Type: oarcore.TypeString},
			"paintedwolf.pick_fact": {Type: oarcore.TypeString},
			"paintedwolf.ext_only":  {Type: oarcore.TypeBool},
			"paintedwolf.hint_slot": {Type: oarcore.TypeString},
		},
		Functions: map[string]oarcore.FunctionDecl{
			"fire_count_of": {Sig: oarcore.FunctionSig{Arg: oarcore.TypeString, Ret: oarcore.TypeInt}},
		},
	}

	r := &Rule{
		ID:            "TEST_RULE",
		Selector:      Selector{"tools": []string{"read_file"}},
		RequiresFacts: []string{"paintedwolf.req_only"},
		When:          `paintedwolf.alpha && fire_count_of("OTHER") > 0`,
		Flow:          []string{`paintedwolf.beta == "x"`},
		OnFire:        []OnFireAction{OnFireIncrementBreaker},
		Copy: Copy{
			What: `observed {{ paintedwolf.gamma }}`,
		},
		NextSteps: &NextSteps{
			Steps: []NextStep{
				{
					When:    `paintedwolf.alpha && fire_count_of("STEP") > 0`,
					Say:     `use {{ paintedwolf.delta }}`,
					Program: []string{"git", "{{ paintedwolf.prog_fact }}"},
					Probe:   []string{"{{ paintedwolf.probe_ref }}"},
					Args:    map[string]any{"path": "{{ paintedwolf.arg_fact }}"},
					Pick:    map[string]string{"handle": "paintedwolf.pick_fact"},
					Or: []NextStep{
						{Otherwise: `fallback {{ paintedwolf.beta }}`},
					},
				},
			},
		},
	}
	rs := NewRuleSet([]*Rule{r})
	rs.setHints([]*oarcore.Hint{
		{
			ID:   "TEST_HINT",
			Copy: map[string]string{"what": `hint {{ paintedwolf.hint_slot }}`},
		},
	})

	idx, err := IndexRuleSetConsumers(rs, env)
	testutil.FailErr(t, "IndexRuleSetConsumers", err)

	wantFact := func(name string, want FactConsumer) {
		t.Helper()
		got := idx.ConsumersForFact(name)
		if !slices.Contains(got, want) {
			t.Fatalf("ConsumersForFact(%q) = %v, want %v included", name, got, want)
		}
	}
	wantFact("tool", FactConsumer{Kind: ConsumerRuleCondition, ID: "TEST_RULE"})
	wantFact("fire_count", FactConsumer{Kind: ConsumerRuleCondition, ID: "TEST_RULE"})
	wantFact("breaker_count", FactConsumer{Kind: ConsumerRuleCondition, ID: "TEST_RULE"})
	wantFact("paintedwolf.req_only", FactConsumer{Kind: ConsumerRuleCondition, ID: "TEST_RULE"})
	wantFact("paintedwolf.alpha", FactConsumer{Kind: ConsumerRuleCondition, ID: "TEST_RULE"})
	wantFact("paintedwolf.alpha", FactConsumer{Kind: ConsumerRuleNextSteps, ID: "TEST_RULE"})
	wantFact("paintedwolf.beta", FactConsumer{Kind: ConsumerRuleCondition, ID: "TEST_RULE"})
	wantFact("paintedwolf.beta", FactConsumer{Kind: ConsumerRuleNextSteps, ID: "TEST_RULE"})
	wantFact("paintedwolf.gamma", FactConsumer{Kind: ConsumerRuleCopy, ID: "TEST_RULE"})
	wantFact("paintedwolf.delta", FactConsumer{Kind: ConsumerRuleNextSteps, ID: "TEST_RULE"})
	wantFact("paintedwolf.prog_fact", FactConsumer{Kind: ConsumerRuleNextSteps, ID: "TEST_RULE"})
	wantFact("paintedwolf.probe_ref", FactConsumer{Kind: ConsumerRuleNextSteps, ID: "TEST_RULE"})
	wantFact("paintedwolf.arg_fact", FactConsumer{Kind: ConsumerRuleNextSteps, ID: "TEST_RULE"})
	wantFact("paintedwolf.pick_fact", FactConsumer{Kind: ConsumerRuleNextSteps, ID: "TEST_RULE"})
	wantFact("paintedwolf.hint_slot", FactConsumer{Kind: ConsumerHintCopy, ID: "TEST_HINT"})

	if got := idx.ConsumersForFact("paintedwolf.ext_only"); len(got) != 0 {
		t.Fatalf("extension-only fact should have 0 shipped consumers, got %v", got)
	}
	gotFn := idx.ConsumersForFunction("fire_count_of")
	for _, wantFn := range []FactConsumer{
		{Kind: ConsumerRuleCondition, ID: "TEST_RULE"},
		{Kind: ConsumerRuleNextSteps, ID: "TEST_RULE"},
	} {
		if !slices.Contains(gotFn, wantFn) {
			t.Fatalf("ConsumersForFunction(fire_count_of) = %v, want %v", gotFn, wantFn)
		}
	}
	if s := (FactConsumer{Kind: ConsumerRuleCopy, ID: "R"}).String(); s != "R (copy)" {
		t.Fatalf("FactConsumer.String() = %q", s)
	}
	if s := (FactConsumer{Kind: ConsumerRuleNextSteps, ID: "R"}).String(); s != "R (next-steps)" {
		t.Fatalf("FactConsumer.String() = %q", s)
	}
	if s := (FactConsumer{Kind: ConsumerHintCopy, ID: "H"}).String(); s != "H (hint copy)" {
		t.Fatalf("FactConsumer.String() = %q", s)
	}
	if s := (FactConsumer{Kind: ConsumerRuleCondition, ID: "R"}).String(); s != "R" {
		t.Fatalf("FactConsumer.String() = %q", s)
	}

	if _, err := IndexRuleSetConsumers(nil, env); err == nil {
		t.Fatal("expected error for nil rule set")
	}
	if _, err := IndexRuleSetConsumers(rs, nil); err == nil {
		t.Fatal("expected error for nil environment")
	}
	badHintRS := NewRuleSet(nil)
	badHintRS.setHints([]*oarcore.Hint{{ID: "BAD", Copy: map[string]string{"what": "{{ unclosed"}}})
	if _, err := IndexRuleSetConsumers(badHintRS, env); err == nil {
		t.Fatal("expected error for malformed hint copy")
	}
}

func TestIndexEffectiveConsumersIndexesStockCatalogDeterministically(t *testing.T) {
	moduleRoot := configlayout.FindModuleRoot()
	if moduleRoot == "" {
		t.Fatal("module root not found")
	}
	schemaDir := filepath.Join(filepath.Dir(moduleRoot), "schemas")
	decl := InstalledEngineDeclaration()
	if decl == nil {
		t.Fatal("installed engine declaration is nil")
	}
	eff, err := extpacks.ResolveStockCatalog(context.Background(), nil)
	testutil.FailErr(t, "ResolveStockCatalog", err)

	if _, err := IndexEffectiveConsumers(nil, schemaDir, decl); err == nil {
		t.Fatal("expected error for nil effective catalog")
	}
	if _, err := IndexEffectiveConsumers(eff, schemaDir, nil); err == nil {
		t.Fatal("expected error for nil declaration")
	}

	idx1, err := IndexEffectiveConsumers(eff, schemaDir, decl)
	testutil.FailErr(t, "IndexEffectiveConsumers #1", err)
	idx2, err := IndexEffectiveConsumers(eff, schemaDir, decl)
	testutil.FailErr(t, "IndexEffectiveConsumers #2", err)

	if len(idx1.Facts) == 0 {
		t.Fatal("expected non-empty shipped OAR fact consumer index")
	}
	if len(idx1.Facts) != len(idx2.Facts) {
		t.Fatalf("non-deterministic fact consumer count: %d vs %d", len(idx1.Facts), len(idx2.Facts))
	}
	for name, c1 := range idx1.Facts {
		if !slices.Equal(c1, idx2.Facts[name]) {
			t.Fatalf("non-deterministic consumers for %s: %v vs %v", name, c1, idx2.Facts[name])
		}
	}
	if got := idx1.ConsumersForFact("tool"); len(got) == 0 {
		t.Fatal("expected shipped rules referencing core fact tool")
	}

	bindings, err := HostBindings(decl)
	testutil.FailErr(t, "HostBindings", err)
	if bindings.Environment() == nil || len(bindings.Anchors()) == 0 {
		t.Fatal("expected populated BindingSet Environment() and Anchors()")
	}
	if len(bindings.FactBindings("paintedwolf.anchor")) == 0 {
		t.Fatal("expected FactBindings for paintedwolf.anchor")
	}
}
