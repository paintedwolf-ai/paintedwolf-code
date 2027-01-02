package oar

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestConcurrentEvaluationsKeepRulesSessionAndSnapshotTogether(t *testing.T) {
	readA := &Rule{ID: "READ", Namespace: "publisher.a", Kind: KindPolicy, Anchor: AnchorToolPreInvoke, Effect: oarcore.EffectBlock, Enforcement: "enforce", When: `paintedwolf.workers_idle && fire_count == 1`}
	readB := &Rule{ID: "READ", Namespace: "publisher.b", Kind: KindPolicy, Anchor: AnchorToolPreInvoke, Effect: oarcore.EffectBlock, Enforcement: "enforce", When: `paintedwolf.workers_idle && fire_count == 1`}
	rulesA := NewRuleSet([]*Rule{readA})
	rulesB := NewRuleSet([]*Rule{readB})
	loader, err := NewLoader("")
	testutil.FailErr(t, "create loader", err)
	pipeline := NewGuardPipeline(rulesA, loader, NewCounterStore())
	pipeline.EnableAnchor(AnchorToolPreInvoke)
	pipeline.SetRuleSetFor(func(_ context.Context, sessionID string) *RuleSet {
		if sessionID == "session-b" {
			return rulesB
		}
		return rulesA
	})
	pipeline.Counters().Increment("session-a", "publisher.a/READ", CounterFire, 1)

	var ready sync.WaitGroup
	ready.Add(2)
	start := make(chan struct{})
	type evaluation struct {
		result *PipelineResult
		err    error
	}
	evaluate := func(sessionID string) evaluation {
		gc := NewGuardContext()
		gc.Session.SessionID = sessionID
		gc.RegisterProvider("paintedwolf.workers_idle", func(target *GuardContext) error {
			ready.Done()
			<-start
			target.Workers.WorkersIdle = true
			return nil
		})
		res, evalErr := pipeline.EvaluateBlock(t.Context(), AnchorToolPreInvoke, gc)
		return evaluation{result: res, err: evalErr}
	}

	results := make(chan evaluation, 2)
	go func() { results <- evaluate("session-a") }()
	go func() { results <- evaluate("session-b") }()
	ready.Wait()
	close(start)
	firstResult, secondResult := <-results, <-results
	testutil.FailErr(t, "evaluate first concurrent occurrence", firstResult.err)
	testutil.FailErr(t, "evaluate second concurrent occurrence", secondResult.err)
	first, second := firstResult.result, secondResult.result
	byRule := map[string]*PipelineResult{}
	for _, result := range []*PipelineResult{first, second} {
		if result.Decision != nil {
			byRule[result.Decision.Rule] = result
		} else {
			byRule["none"] = result
		}
	}
	if byRule["publisher.a/READ"] == nil || byRule["none"] == nil {
		t.Fatalf("concurrent decisions = %#v, want publisher.a/READ and none", byRule)
	}
	traceByRule := map[string]TraceOutcome{}
	for _, result := range []*PipelineResult{first, second} {
		for _, entry := range result.Trace.Entries {
			traceByRule[entry.Rule] = entry.Outcome
		}
	}
	if traceByRule["publisher.a/READ"] != TraceFired || traceByRule["publisher.b/READ"] != TracePassed {
		t.Fatalf("concurrent trace outcomes = %#v, want publisher.a/READ fired and publisher.b/READ passed", traceByRule)
	}
}

func TestSameCodeRejectRunDistinguishesDifferentDocumentRules(t *testing.T) {
	ruleA := &Rule{ID: "DOC_RULE_A", Namespace: "acme", Kind: KindPolicy, Anchor: AnchorToolPreInvoke, Effect: oarcore.EffectBlock, Enforcement: "enforce", When: `tool == "edit"`}
	ruleB := &Rule{ID: "DOC_RULE_B", Namespace: "acme", Kind: KindPolicy, Anchor: AnchorToolPreInvoke, Effect: oarcore.EffectBlock, Enforcement: "enforce", When: `tool == "write"`}
	loader, err := NewLoader("")
	testutil.FailErr(t, "create loader", err)
	store := NewCounterStore()
	pipeline := NewGuardPipeline(NewRuleSet([]*Rule{ruleA, ruleB}), loader, store)
	pipeline.EnableAnchor(AnchorToolPreInvoke)

	gc1 := NewGuardContext()
	gc1.Session.SessionID = "sess-run"
	gc1.Invocation.Tool = "edit"
	res1, err := pipeline.EvaluateBlock(t.Context(), AnchorToolPreInvoke, gc1)
	testutil.FailErr(t, "first block", err)
	if res1.Decision == nil || res1.Decision.Rule != "acme/DOC_RULE_A" {
		t.Fatalf("first decision = %+v, want acme/DOC_RULE_A", res1.Decision)
	}

	gc2 := NewGuardContext()
	gc2.Session.SessionID = "sess-run"
	gc2.Invocation.Tool = "write"
	res2, err := pipeline.EvaluateBlock(t.Context(), AnchorToolPreInvoke, gc2)
	testutil.FailErr(t, "second block", err)
	if res2.Decision == nil || res2.Decision.Rule != "acme/DOC_RULE_B" {
		t.Fatalf("second decision = %+v, want acme/DOC_RULE_B", res2.Decision)
	}

	probe := NewGuardContext()
	probe.Session.SessionID = "sess-run"
	store.applyRunCounts(probe, AnchorToolPreInvoke)
	if probe.Counters.SameCodeRejectRun != 1 {
		t.Fatalf("SameCodeRejectRun after two different document rules = %d, want 1", probe.Counters.SameCodeRejectRun)
	}
}

func TestRuleReadsOtherRuleCounterFromBeforeOccurrence(t *testing.T) {
	first := &Rule{
		ID: "A_COUNT", Namespace: "acme", Kind: KindPolicy, Anchor: AnchorToolPreInvoke,
		Effect: oarcore.EffectWarn, Enforcement: "enforce", When: `tool == "read"`,
		OnFire: []OnFireAction{OnFireIncrementCounter},
	}
	second := &Rule{
		ID: "B_ESCALATE", Namespace: "acme", Kind: KindPolicy, Anchor: AnchorToolPreInvoke,
		Effect: oarcore.EffectBlock, Enforcement: "enforce",
		When: `fire_count_of("A_COUNT") >= 1`,
	}
	loader, err := NewLoader("")
	testutil.FailErr(t, "create loader", err)
	pipeline := NewGuardPipeline(NewRuleSet([]*Rule{first, second}), loader, NewCounterStore())
	pipeline.EnableAnchor(AnchorToolPreInvoke)

	gc1 := NewGuardContext()
	gc1.Session.SessionID = "sess-snap"
	gc1.Invocation.Tool = "read"
	res1, err := pipeline.EvaluateBlock(t.Context(), AnchorToolPreInvoke, gc1)
	testutil.FailErr(t, "occurrence 1", err)
	if res1.Decision == nil || res1.Decision.Rule != "acme/A_COUNT" || res1.Decision.Effect != oarcore.EffectWarn {
		t.Fatalf("occurrence 1 decision = %+v, want warn from acme/A_COUNT (B must read pre-occurrence snapshot)", res1.Decision)
	}

	gc2 := NewGuardContext()
	gc2.Session.SessionID = "sess-snap"
	gc2.Invocation.Tool = "read"
	res2, err := pipeline.EvaluateBlock(t.Context(), AnchorToolPreInvoke, gc2)
	testutil.FailErr(t, "occurrence 2", err)
	if res2.Decision == nil || res2.Decision.Rule != "acme/B_ESCALATE" || res2.Decision.Effect != oarcore.EffectBlock {
		t.Fatalf("occurrence 2 decision = %+v, want block from acme/B_ESCALATE", res2.Decision)
	}
}

func TestCopyProviderFailureUsesRuleOnError(t *testing.T) {
	rule := &Rule{
		ID: "COPY", Kind: KindPolicy, Anchor: AnchorToolPreInvoke, Effect: oarcore.EffectWarn,
		Enforcement: "enforce", OnError: "fail_open", Copy: Copy{Title: "Role {{ paintedwolf.session_role }}"},
	}
	pipeline := NewGuardPipeline(NewRuleSet([]*Rule{rule}), nil, nil)
	pipeline.EnableAnchor(AnchorToolPreInvoke)
	gc := NewGuardContext()
	gc.RegisterProvider("paintedwolf.session_role", func(*GuardContext) error { return errors.New("session role unavailable") })
	res, err := pipeline.EvaluateBlock(t.Context(), AnchorToolPreInvoke, gc)
	testutil.FailErr(t, "evaluate copy provider failure", err)
	if res.Decision != nil || len(res.Trace.Entries) != 1 || res.Trace.Entries[0].Outcome != TraceErrored {
		t.Fatalf("result = %#v, want fail-open errored trace", res)
	}
}

type fixedDetector struct {
	name     string
	findings []Finding
}

func (d fixedDetector) Name() string { return d.name }
func (d fixedDetector) Inspect(*GuardContext) ([]Finding, error) {
	return append([]Finding(nil), d.findings...), nil
}

func TestDetectorFactsAreRuleLocal(t *testing.T) {
	first := &Rule{ID: "A_FIRST", Kind: KindDetector, Anchor: AnchorContentOutput, Effect: oarcore.EffectWarn, Enforcement: "enforce", Detector: &DetectorRef{Ref: "detector://high"}, When: "jailbreak_score > 0.5"}
	second := &Rule{ID: "B_SECOND", Kind: KindDetector, Anchor: AnchorContentOutput, Effect: oarcore.EffectWarn, Enforcement: "enforce", Detector: &DetectorRef{Ref: "detector://none"}, When: "jailbreak_score > 0.5"}
	third := &Rule{ID: "C_THIRD", Kind: KindPolicy, Anchor: AnchorContentOutput, Effect: oarcore.EffectWarn, Enforcement: "enforce", When: "paintedwolf.worker_leg"}
	registry := NewDetectorRegistry()
	registry.Register(fixedDetector{name: "high", findings: []Finding{{Fact: "jailbreak_score", Score: 0.9}}})
	registry.Register(fixedDetector{name: "none"})
	loader, err := NewLoader("")
	testutil.FailErr(t, "detector loader", err)
	first = loadDetectorTestRule(t, loader, registry, first, "jailbreak_score")
	second = loadDetectorTestRule(t, loader, registry, second, "jailbreak_score")
	pipeline := NewGuardPipeline(NewRuleSet([]*Rule{first, second, third}), loader, nil)
	pipeline.SetDetectors(registry)
	pipeline.EnableAnchor(AnchorContentOutput)
	recorder := &RuleBranchRecorder{ObserveConditions: true}
	previous := ActiveRuleBranchRecorder.Swap(recorder)
	t.Cleanup(func() { ActiveRuleBranchRecorder.Store(previous) })
	res, err := pipeline.EvaluateBlock(t.Context(), AnchorContentOutput, NewGuardContext())
	testutil.FailErr(t, "evaluate detector rules", err)
	if res.Decision == nil || res.Decision.Rule != "A_FIRST" {
		t.Fatalf("decision = %#v, want A_FIRST", res.Decision)
	}
	if len(res.Trace.Entries) != 3 {
		t.Fatalf("trace = %#v, want three trace entries", res.Trace.Entries)
	}
	outcomes := make(map[string]TraceOutcome, len(res.Trace.Entries))
	for _, entry := range res.Trace.Entries {
		outcomes[entry.Rule] = entry.Outcome
	}
	if outcomes["A_FIRST"] != TraceFired || outcomes["B_SECOND"] != TracePassed || outcomes["C_THIRD"] != TracePassed {
		t.Fatalf("trace = %#v, want A_FIRST fired and B_SECOND/C_THIRD passed", res.Trace.Entries)
	}
	for rule, expected := range map[*Rule]bool{first: true, second: false, third: false} {
		hit := recorder.Conditions[rule.Qualified()+"#when"]
		if hit == nil || len(hit.Vectors) != 1 || !hit.Vectors[0].Recomposes || hit.Vectors[0].Decision != expected {
			t.Fatalf("rule %s observed facts disagree with the decision: %+v", rule.ID, hit)
		}
	}
}

func TestOccurrenceActivationCacheReflectsLazyProvidersAndCounters(t *testing.T) {
	first := &Rule{ID: "A_FIRST", Kind: KindPolicy, Anchor: AnchorToolPreInvoke, Effect: oarcore.EffectWarn, Enforcement: "enforce", When: "fire_count == 1 && breaker_count == 2"}
	second := &Rule{ID: "B_SECOND", Kind: KindPolicy, Anchor: AnchorToolPreInvoke, Effect: oarcore.EffectWarn, Enforcement: "enforce", When: "fire_count == 0 && breaker_count == 0 && paintedwolf.workers_idle", RequiresFacts: []string{"paintedwolf.workers_idle"}}
	third := &Rule{ID: "C_THIRD", Kind: KindPolicy, Anchor: AnchorToolPreInvoke, Effect: oarcore.EffectWarn, Enforcement: "enforce", When: "fire_count == 2 && breaker_count == 1 && paintedwolf.workers_idle", RequiresFacts: []string{"paintedwolf.workers_idle"}}
	fourth := &Rule{ID: "D_FOURTH", Kind: KindPolicy, Anchor: AnchorToolPreInvoke, Effect: oarcore.EffectWarn, Enforcement: "enforce", When: "fire_count == 2 || breaker_count == 1"}

	loader, err := NewLoader("")
	testutil.FailErr(t, "create loader", err)
	counters := NewCounterStore()
	counters.Increment("session-cache", first.Qualified(), CounterFire, 1)
	counters.Increment("session-cache", first.Qualified(), CounterBreaker, 2)
	counters.Increment("session-cache", third.Qualified(), CounterFire, 2)
	counters.Increment("session-cache", third.Qualified(), CounterBreaker, 1)

	pipeline := NewGuardPipeline(NewRuleSet([]*Rule{first, second, third, fourth}), loader, counters)
	pipeline.EnableAnchor(AnchorToolPreInvoke)

	gc := NewGuardContext()
	gc.Session.SessionID = "session-cache"
	providerCalls := 0
	gc.RegisterProvider("paintedwolf.workers_idle", func(g *GuardContext) error {
		providerCalls++
		g.Workers.WorkersIdle = true
		return nil
	})

	recorder := &RuleBranchRecorder{ObserveConditions: true}
	prev := ActiveRuleBranchRecorder.Swap(recorder)
	defer ActiveRuleBranchRecorder.Store(prev)
	res, err := pipeline.EvaluateBlock(t.Context(), AnchorToolPreInvoke, gc)
	testutil.FailErr(t, "evaluate successive rules", err)

	if providerCalls != 1 {
		t.Fatalf("lazy provider called %d times, want 1", providerCalls)
	}
	if len(res.Trace.Entries) != 4 {
		t.Fatalf("trace = %#v, want four trace entries", res.Trace.Entries)
	}
	outcomes := make(map[string]TraceOutcome, len(res.Trace.Entries))
	for _, entry := range res.Trace.Entries {
		outcomes[entry.Rule] = entry.Outcome
	}
	wantOutcomes := map[string]TraceOutcome{
		"A_FIRST":  TraceFired,
		"B_SECOND": TraceFired,
		"C_THIRD":  TraceFired,
		"D_FOURTH": TracePassed,
	}
	for id, want := range wantOutcomes {
		if outcomes[id] != want {
			t.Fatalf("rule %s outcome = %s, want %s (trace=%#v)", id, outcomes[id], want, res.Trace.Entries)
		}
	}
	for rule, expected := range map[*Rule]bool{first: true, second: true, third: true, fourth: false} {
		hit := recorder.Conditions[rule.Qualified()+"#when"]
		if hit == nil || len(hit.Vectors) != 1 || !hit.Vectors[0].Recomposes || hit.Vectors[0].Decision != expected {
			t.Fatalf("rule %s observed facts disagree with the decision: %+v", rule.ID, hit)
		}
	}
}

func TestBlockRunKeyGroupsRegisteredCodeAndCountsSameDocumentRule(t *testing.T) {
	counters := NewCounterStore()
	gc := NewGuardContext()
	gc.Session.SessionID = "sess-run-key"
	gc.Invocation.Tool = "read"

	// Same document rule twice counts twice.
	docRuleA := &Decision{Rule: "DOC_RULE_A", Effect: oarcore.EffectBlock}
	counters.recordOccurrence(gc, AnchorToolPreInvoke, docRuleA)
	counters.recordOccurrence(gc, AnchorToolPreInvoke, docRuleA)
	counters.applyRunCounts(gc, AnchorToolPreInvoke)
	if got := gc.Counters.SameCodeRejectRun; got != 2 {
		t.Fatalf("same document rule twice: SameCodeRejectRun = %d, want 2", got)
	}

	// Different document rule resets the streak to 1.
	docRuleB := &Decision{Rule: "DOC_RULE_B", Effect: oarcore.EffectBlock}
	counters.recordOccurrence(gc, AnchorToolPreInvoke, docRuleB)
	counters.applyRunCounts(gc, AnchorToolPreInvoke)
	if got := gc.Counters.SameCodeRejectRun; got != 1 {
		t.Fatalf("different document rule: SameCodeRejectRun = %d, want 1", got)
	}

	// Two different rules with the same registered code (other than ApprovalRuleDenied) count together.
	regA := &Decision{Rule: "REG_A", Code: policycode.CommandEffectNotAllowed, Effect: oarcore.EffectBlock}
	regB := &Decision{Rule: "REG_B", Code: policycode.CommandEffectNotAllowed, Effect: oarcore.EffectBlock}
	counters.recordOccurrence(gc, AnchorToolPreInvoke, regA)
	counters.recordOccurrence(gc, AnchorToolPreInvoke, regB)
	counters.applyRunCounts(gc, AnchorToolPreInvoke)
	if got := gc.Counters.SameCodeRejectRun; got != 2 {
		t.Fatalf("two rules sharing registered code: SameCodeRejectRun = %d, want 2", got)
	}
}
