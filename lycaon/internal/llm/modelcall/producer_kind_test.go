package modelcall

import (
	"context"
	"testing"
)

func TestRegisteredSessionProducersCompleteAndUnique(t *testing.T) {
	specs := RegisteredSessionProducers()
	kinds := RegisteredSessionProducerKinds()
	if len(specs) != len(kinds) || len(specs) == 0 {
		t.Fatalf("specs=%d kinds=%d want non-empty match", len(specs), len(kinds))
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
		if spec.BudgetSource == "" {
			t.Fatalf("producer %q missing BudgetSource", spec.Kind)
		}
		looked, ok := LookupSessionProducer(spec.Kind)
		if !ok || looked.Kind != spec.Kind {
			t.Fatalf("LookupSessionProducer(%q) = (%+v, %v)", spec.Kind, looked, ok)
		}
	}
}

func TestResolveSessionProducerBudget(t *testing.T) {
	// Config-capped producer respects config cap when smaller than residual window.
	comp, ok := ResolveSessionProducerBudget(ProducerCompactionInitial, ProducerBudgetInput{
		RouteWindow: 32768,
	})
	if !ok {
		t.Fatal("compaction_initial not registered")
	}
	if comp.UsesResidualCap || comp.EffectiveInputCap != 8192 {
		t.Fatalf("compaction_initial = %+v, want config cap 8192", comp)
	}

	// Config-capped producer clamps down to residual capacity when route window is tiny.
	tight, ok := ResolveSessionProducerBudget(ProducerCompactionInitial, ProducerBudgetInput{
		RouteWindow: 4096,
	})
	if !ok || tight.EffectiveInputCap != 4096-1536-1024 {
		t.Fatalf("tight compaction_initial = %+v, want clamped residual %d", tight, 4096-1536-1024)
	}

	// Residual-capped producer derives cap from route window minus reserves.
	curate, ok := ResolveSessionProducerBudget(ProducerCurate, ProducerBudgetInput{
		RouteWindow:       16384,
		OutputReserve:     1024,
		Headroom:          1024,
		InstructionTokens: 512,
	})
	if !ok || !curate.UsesResidualCap || curate.EffectiveInputCap != 16384-1024-1024-512 {
		t.Fatalf("curate = %+v, want residual cap %d", curate, 16384-1024-1024-512)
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

func TestSessionProducerKindForPurpose(t *testing.T) {
	cases := map[string]SessionProducerKind{
		"compaction":         ProducerCompactionInitial,
		"file_briefing":      ProducerFileBriefing,
		"tool_activity":      ProducerBriefingToolActivity,
		"worker_result":      ProducerBriefingWorkerResult,
		"source_step":        ProducerBriefingSourceStep,
		"approval_rationale": ProducerBriefingApprovalRationale,
		"curate":             ProducerCurate,
		"session_title":      ProducerSessionTitle,
		"project_name":       ProducerProjectName,
		"warm_seed":          ProducerWarmSeed,
		"refresh":            ProducerRefresh,
		"unknown":            "",
	}
	for purpose, want := range cases {
		if got := SessionProducerKindForPurpose(purpose); got != want {
			t.Fatalf("SessionProducerKindForPurpose(%q) = %q want %q", purpose, got, want)
		}
	}
}
