package oar

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/oarcore"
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
	policyBefore := &Rule{ID: "C_POLICY_BEFORE", Kind: KindPolicy, Anchor: AnchorContentOutput, Effect: oarcore.EffectWarn, Enforcement: "enforce", When: "jailbreak_score > 0.5"}
	registry := NewDetectorRegistry()
	registry.Register(fixedDetector{name: "high", findings: []Finding{{Fact: "jailbreak_score", Score: 0.9}}})
	registry.Register(fixedDetector{name: "none"})
	loader, err := NewLoader("")
	testutil.FailErr(t, "detector loader", err)
	first = loadDetectorTestRule(t, loader, registry, first, "jailbreak_score")
	second = loadDetectorTestRule(t, loader, registry, second, "jailbreak_score")
	pipeline := NewGuardPipeline(NewRuleSet([]*Rule{first, second, policyBefore}), loader, nil)
	pipeline.SetDetectors(registry)
	pipeline.EnableAnchor(AnchorContentOutput)
	recorder := &RuleBranchRecorder{ObserveConditions: true}
	prev := ActiveRuleBranchRecorder.Swap(recorder)
	defer ActiveRuleBranchRecorder.Store(prev)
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
	if outcomes["C_POLICY_BEFORE"] != TracePassed || outcomes["A_FIRST"] != TraceFired || outcomes["B_SECOND"] != TracePassed {
		t.Fatalf("trace = %#v, want C_POLICY_BEFORE passed, A_FIRST fired, and B_SECOND passed", res.Trace.Entries)
	}
	for rule, expected := range map[*Rule]bool{policyBefore: false, first: true, second: false} {
		hit := recorder.Conditions[rule.Qualified()+"#when"]
		if hit == nil || len(hit.Vectors) != 1 || !hit.Vectors[0].Recomposes || hit.Vectors[0].Decision != expected {
			t.Fatalf("rule %s observed facts disagree with the decision: %+v", rule.ID, hit)
		}
	}

	// Prove a detector rule sees its own findings while a later ordinary rule in
	// the same occurrence does not.
	policyAfter := &Rule{ID: "D_POLICY_AFTER", Kind: KindPolicy, Anchor: AnchorContentOutput, Effect: oarcore.EffectWarn, Enforcement: "enforce", When: "jailbreak_score > 0.5"}
	afterRec := &RuleBranchRecorder{ObserveConditions: true}
	ActiveRuleBranchRecorder.Store(afterRec)
	gc := NewGuardContext()
	holder := newEvalHolderWithDecl(gc, NewRuleSet([]*Rule{first, policyAfter}), pipeline.counters, pipeline.declaration())
	afterRes := &PipelineResult{Enforced: true}
	testutil.FailErr(t, "evaluate detector followed by ordinary rule", pipeline.evaluateMatched(t.Context(), holder, gc, []*Rule{first, policyAfter}, nil, StageFromAnchor(AnchorContentOutput), afterRes))
	if len(afterRes.Trace.Entries) != 2 {
		t.Fatalf("after trace = %#v, want two trace entries", afterRes.Trace.Entries)
	}
	if afterRes.Trace.Entries[0].Rule != "A_FIRST" || afterRes.Trace.Entries[0].Outcome != TraceFired {
		t.Fatalf("first entry = %#v, want A_FIRST fired", afterRes.Trace.Entries[0])
	}
	if afterRes.Trace.Entries[1].Rule != "D_POLICY_AFTER" || afterRes.Trace.Entries[1].Outcome != TracePassed {
		t.Fatalf("second entry = %#v, want D_POLICY_AFTER passed", afterRes.Trace.Entries[1])
	}
	for rule, expected := range map[*Rule]bool{first: true, policyAfter: false} {
		hit := afterRec.Conditions[rule.Qualified()+"#when"]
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
