package modelcall

import (
	"context"
	"testing"
)

func TestRegisteredSessionProducersCompleteAndUnique(t *testing.T) {
	specs := registeredSessionProducers
	if len(specs) == 0 {
		t.Fatal("registeredSessionProducers is empty")
	}
	seen := make(map[SessionProducerKind]bool, len(specs))
	for _, spec := range specs {
		if spec.Kind == "" {
			t.Fatal("empty SessionProducerKind in registry")
		}
		if seen[spec.Kind] {
			t.Fatalf("duplicate SessionProducerKind %q", spec.Kind)
		}
		seen[spec.Kind] = true
		looked, ok := LookupSessionProducer(spec.Kind)
		if !ok || looked.Kind != spec.Kind {
			t.Fatalf("LookupSessionProducer(%q) = (%+v, %v)", spec.Kind, looked, ok)
		}
	}
}

func TestResolveSessionProducerBudget(t *testing.T) {
	spec, ok := LookupSessionProducer(ProducerCurate)
	if !ok {
		t.Fatal("curate not registered")
	}
	got := spec.ResolveBudget(ProducerBudgetInput{RouteWindow: 16384, OutputReserve: 1024, Headroom: 512})
	if got.EffectiveInputCap != 16384-1024-512 || got.OutputReserve != 1024 || got.Headroom != 512 {
		t.Fatalf("curate = %+v, want residual cap %d", got, 16384-1024-512)
	}
	defaulted := spec.ResolveBudget(ProducerBudgetInput{RouteWindow: 4096})
	if defaulted.Headroom != defaultProducerHeadroomTokens || defaulted.EffectiveInputCap != 4096-defaultProducerHeadroomTokens {
		t.Fatalf("defaulted = %+v", defaulted)
	}
	if exhausted := spec.ResolveBudget(ProducerBudgetInput{RouteWindow: 1000, OutputReserve: 2000}); exhausted.EffectiveInputCap != 0 {
		t.Fatalf("exhausted window cap = %d, want 0", exhausted.EffectiveInputCap)
	}
}

// Every registered purpose resolves to its producer when exactly one producer
// declares it; a shared or undeclared purpose names no producer.
func TestProducerForPurposeFollowsTheRegistry(t *testing.T) {
	owners := map[string][]SessionProducerKind{}
	for _, spec := range registeredSessionProducers {
		owners[spec.Purpose] = append(owners[spec.Purpose], spec.Kind)
	}
	for purpose, kinds := range owners {
		got, err := ProducerForPurpose(purpose)
		if len(kinds) == 1 {
			if err != nil || got != kinds[0] {
				t.Fatalf("ProducerForPurpose(%q) = (%q, %v), want %q", purpose, got, err, kinds[0])
			}
			continue
		}
		if err == nil {
			t.Fatalf("ProducerForPurpose(%q) = %q for a purpose shared by %v", purpose, got, kinds)
		}
	}
	if got, err := ProducerForPurpose("undeclared_purpose"); err == nil {
		t.Fatalf("ProducerForPurpose(undeclared) = %q, want an error", got)
	}
}

func TestSessionProducerKindContextRoundTrip(t *testing.T) {
	if got := SessionProducerKindFromContext(context.Background()); got != "" {
		t.Fatalf("empty context returned %q", got)
	}
	ctx := WithSessionProducerKind(context.Background(), ProducerCompactionRetry)
	if got := SessionProducerKindFromContext(ctx); got != ProducerCompactionRetry {
		t.Fatalf("SessionProducerKindFromContext = %q want %q", got, ProducerCompactionRetry)
	}
}
