package oar

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolreach"
)

// countPublications counts how often an occurrence's complete facts are
// published, seen from the binding every anchor has.
func countPublications(t *testing.T) *int {
	t.Helper()
	i := slices.IndexFunc(hostTypedDomainBindings, func(b domainFactBinding) bool { return b.registration.Name == KeyFireCount.Name })
	if i < 0 {
		t.Fatal("no fire_count binding")
	}
	count, publish := 0, hostTypedDomainBindings[i].publish
	hostTypedDomainBindings[i].publish = func(sp *SourcePublisher, gc *GuardContext) error {
		count++
		return publish(sp, gc)
	}
	t.Cleanup(func() { hostTypedDomainBindings[i].publish = publish })
	return &count
}

// recoveryFacts lists the recovery facts a rejected call can read.
func recoveryFacts(t *testing.T) []BindingRegistration {
	t.Helper()
	bindings, err := InstalledEngineDeclaration().HostBindingSet()
	testutil.FailErr(t, "host bindings", err)
	var out []BindingRegistration
	for name := range bindings.facts {
		reg, err := bindings.selectFactBinding(name, EvaluationContext{Anchor: bindings.normalizeAnchor(AnchorToolRejected)})
		if err == nil && reg.Source.Symbol == RecoveryToolsSourceSymbol {
			out = append(out, reg)
		}
	}
	slices.SortFunc(out, func(a, b BindingRegistration) int { return strings.Compare(a.Name, b.Name) })
	if len(out) == 0 {
		t.Fatal("no recovery facts")
	}
	return out
}

func nonZeroFact(t *testing.T, reg BindingRegistration) any {
	t.Helper()
	switch reg.FactType {
	case oarcore.TypeBool:
		return true
	case oarcore.TypeString:
		return "observed " + reg.Name
	case oarcore.TypeListString:
		return []string{"observed " + reg.Name}
	default:
		t.Fatalf("recovery fact %s has type %s", reg.Name, reg.FactType)
		return nil
	}
}

// Every reader of an occurrence sees the facts a fresh publication would hold,
// whatever its providers added since the last reader.
func TestSharedOccurrenceFactsEqualAFreshPublication(t *testing.T) {
	gc := reachContext(toolreach.Offered([]string{"recall"}))
	gc.Anchor = AnchorToolRejected
	gc.RegisterProvider("paintedwolf.listed", func(target *GuardContext) error {
		target.Session.SessionPosture = "changed by a provider"
		return nil
	})
	decl := InstalledEngineDeclaration()
	shared := &occurrenceFacts{}
	check := func(after string) {
		t.Helper()
		got, err := shared.project(gc, decl)
		testutil.FailErr(t, "shared facts after "+after, err)
		want, err := activationWithDeclaration(gc, decl)
		testutil.FailErr(t, "fresh facts after "+after, err)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("shared facts after %s differ from a fresh publication", after)
		}
	}
	check("the start")
	for i, reg := range recoveryFacts(t) {
		value := nonZeroFact(t, reg)
		gc.registerObserver(reg.Name, func(target *GuardContext) {
			target.publishLazyObservation(RecoveryToolsSourceSymbol, reg.Name, value)
		})
		testutil.FailErr(t, "assemble "+reg.Name, AssembleFacts(gc, []string{reg.Name}))
		gc.Counters.FireCount = int64(i)
		check(reg.Name)
	}
	testutil.FailErr(t, "assemble listed", AssembleFacts(gc, []string{"paintedwolf.listed"}))
	check("a provider that changes the occurrence")
}

// Selection, conditions, the decision and its next steps read one publication,
// however many recovery facts they assemble on the way.
func TestAnOccurrencePublishesItsFactsOnce(t *testing.T) {
	var flags []BindingRegistration
	for _, reg := range recoveryFacts(t) {
		if reg.FactType == oarcore.TypeBool {
			flags = append(flags, reg)
		}
	}
	const steps = 3
	if len(flags) < 2*steps {
		t.Fatalf("%d recovery flags, want at least %d", len(flags), 2*steps)
	}
	rule := func(i int) *Rule {
		return &Rule{
			SpecVersion: "1.0", ID: fmt.Sprintf("FACTS_%02d", i), Kind: KindPolicy, Anchor: AnchorToolRejected,
			Selector: Selector{"tools": {"read"}}, When: flags[i].Name, Effect: oarcore.EffectNudge, Enforcement: "enforce", OnError: "fail_closed",
		}
	}
	var rules []*Rule
	for i := range flags[steps:] {
		rules = append(rules, rule(i+steps))
	}
	last := rules[len(rules)-1]
	last.Copy = Copy{What: "{{ " + NextStepsFact + " }}"}
	last.NextSteps = &NextSteps{}
	for _, flag := range flags[:steps] {
		last.NextSteps.Steps = append(last.NextSteps.Steps, NextStep{When: flag.Name, Tool: "recall", Say: "{% if load %}{{ load }}, then {% endif %}{{ call }}"})
	}
	gc := reachContext(toolreach.Offered([]string{"recall"}))
	for _, flag := range flags {
		gc.registerObserver(flag.Name, func(target *GuardContext) {
			target.publishLazyObservation(RecoveryToolsSourceSymbol, flag.Name, true)
		})
	}
	var steppedCalls int
	ActiveNextStepObservers.Store(t.Name(), NextStepObserver(func(_ *Rule, got ResolvedSteps) { steppedCalls += len(got.Calls) }))
	t.Cleanup(func() { ActiveNextStepObservers.Delete(t.Name()) })
	publications := countPublications(t)

	pipeline := NewGuardPipeline(NewRuleSet(rules), nil, NewCounterStore())
	pipeline.EnableAnchor(AnchorToolRejected)
	result, err := pipeline.EvaluateBlock(t.Context(), AnchorToolRejected, gc)

	testutil.FailErr(t, "evaluate", err)
	if result.Decision == nil || steppedCalls != steps {
		t.Fatalf("decision = %v with %d stepped calls, want one with %d", result.Decision, steppedCalls, steps)
	}
	fired := 0
	for _, entry := range result.Trace.Entries {
		if entry.Outcome == TraceFired {
			fired++
		}
	}
	if fired != len(rules) {
		t.Fatalf("%d of %d rules fired", fired, len(rules))
	}
	if *publications != 1 {
		t.Fatalf("one occurrence published its facts %d times", *publications)
	}
}
