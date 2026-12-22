package promptcache

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestOracleReconcileFaultsAndIdenticalConcurrentCalls(t *testing.T) {
	cfg, err := LoadConfigBudgetSnapshot()
	testutil.FailErr(t, "load config", err)
	matrix, err := BuildAllowanceMatrix(cfg)
	testutil.FailErr(t, "build matrix", err)
	m := matrix[0]

	t.Run("byte-identical concurrent logical calls on one route with one retry reconcile cleanly", func(t *testing.T) {
		sameDigest := "sha256:identical-paid-wire-bytes"
		attempts := []ObservedWireAttempt{
			{TransportID: "conn-A", Route: "/messages", ProducerKind: modelcall.ProducerCoordinator, StepIndex: 2, BodyDigest: sameDigest, InputTokens: 4000, StatusCode: 429},
			{TransportID: "conn-B", Route: "/messages", ProducerKind: modelcall.ProducerCoordinator, StepIndex: 2, BodyDigest: sameDigest, InputTokens: 4000, StatusCode: 200},
			{TransportID: "conn-A", Route: "/messages", ProducerKind: modelcall.ProducerCoordinator, StepIndex: 2, BodyDigest: sameDigest, InputTokens: 4000, StatusCode: 200, IsRetry: true},
		}
		rep := ReconcileObservedAttempts(m, attempts, ReconcileOptions{AllowedRoutes: []string{"/messages"}})
		if len(rep.Violations) != 0 {
			t.Fatalf("unexpected violations: %v", rep.Violations)
		}
		if got := rep.LogicalCallsByProducer[modelcall.ProducerCoordinator]; got != 2 {
			t.Fatalf("logical calls = %d, want 2", got)
		}
		if got := len(rep.RetriesByProducer[modelcall.ProducerCoordinator]); got != 1 {
			t.Fatalf("retries = %d, want 1", got)
		}
	})

	t.Run("missing, extra, wrong-producer, wrong-route, excess retry, and refusal mismatch all fail", func(t *testing.T) {
		// Wrong route + undeclared producer
		rep1 := ReconcileObservedAttempts(m, []ObservedWireAttempt{
			{TransportID: "c1", Route: "/v1/evil", ProducerKind: modelcall.ProducerProjectName, StepIndex: 1, BodyDigest: "d1", InputTokens: 100, StatusCode: 200},
		}, ReconcileOptions{AllowedRoutes: []string{"/messages"}, EnforceExactCounts: true})
		joined := strings.Join(rep1.Violations, "\n")
		for _, want := range []string{"wrong route", "undeclared producer", "missing logical sends", "pre-send refusals"} {
			if !strings.Contains(joined, want) {
				t.Fatalf("expected %q violation, got:\n%s", want, joined)
			}
		}

		// Excess retries / duplicate retry at one step even when multiple distinct steps are authorized
		multiStepManifest := m
		multiStepManifest.SendInventory = append([]ProducerOccurrenceAllowance(nil), m.SendInventory...)
		for i := range multiStepManifest.SendInventory {
			if multiStepManifest.SendInventory[i].Kind == modelcall.ProducerCoordinator {
				multiStepManifest.SendInventory[i].AllowedRetrySteps = []int{2, 9}
			}
		}
		rep2 := ReconcileObservedAttempts(multiStepManifest, []ObservedWireAttempt{
			{TransportID: "c1", Route: "/messages", ProducerKind: modelcall.ProducerCoordinator, StepIndex: 2, BodyDigest: "d1", InputTokens: 100, StatusCode: 429},
			{TransportID: "c1", Route: "/messages", ProducerKind: modelcall.ProducerCoordinator, StepIndex: 2, BodyDigest: "d1", InputTokens: 100, StatusCode: 429, IsRetry: true},
			{TransportID: "c1", Route: "/messages", ProducerKind: modelcall.ProducerCoordinator, StepIndex: 2, BodyDigest: "d1", InputTokens: 100, StatusCode: 200, IsRetry: true},
		}, ReconcileOptions{AllowedRoutes: []string{"/messages"}})
		if !strings.Contains(strings.Join(rep2.Violations, "\n"), "duplicate retry at step 2") {
			t.Fatalf("expected duplicate retry at step 2 violation, got %v", rep2.Violations)
		}

		// Retry after 200, wrong step on retry, wrong route on retry, and missing producer on retry
		rep3 := ReconcileObservedAttempts(m, []ObservedWireAttempt{
			{TransportID: "c2", Route: "/messages", ProducerKind: modelcall.ProducerCoordinator, StepIndex: 2, BodyDigest: "d2", InputTokens: 100, StatusCode: 200},
			{TransportID: "c2", Route: "/chat/completions", ProducerKind: modelcall.ProducerCoordinator, StepIndex: 3, BodyDigest: "d2", InputTokens: 100, StatusCode: 200},
			{TransportID: "c2", Route: "/messages", ProducerKind: "", StepIndex: 2, BodyDigest: "d2", InputTokens: 100, StatusCode: 200},
		}, ReconcileOptions{AllowedRoutes: []string{"/messages", "/chat/completions"}})
		joined3 := strings.Join(rep3.Violations, "\n")
		for _, want := range []string{"retry after successful HTTP 200", "route changed on retry", "step changed on retry", "missing producer kind"} {
			if !strings.Contains(joined3, want) {
				t.Fatalf("expected %q violation, got:\n%s", want, joined3)
			}
		}
	})

	t.Run("byte-identical concurrent calls without transport identity are marked ambiguous unknown", func(t *testing.T) {
		sameDigest := "sha256:identical-paid-wire-bytes"
		attempts := []ObservedWireAttempt{
			{TransportID: "", Route: "/messages", ProducerKind: modelcall.ProducerCoordinator, StepIndex: 2, BodyDigest: sameDigest, InputTokens: 4000, StatusCode: 200},
			{TransportID: "", Route: "/messages", ProducerKind: modelcall.ProducerCoordinator, StepIndex: 2, BodyDigest: sameDigest, InputTokens: 4000, StatusCode: 200},
		}
		rep := ReconcileObservedAttempts(m, attempts, ReconcileOptions{})
		if rep.AmbiguousConcurrent != 1 || len(rep.Violations) == 0 {
			t.Fatalf("expected ambiguous concurrent violation, got %+v", rep)
		}
		if got := len(rep.RetriesByProducer[modelcall.ProducerCoordinator]); got != 0 {
			t.Fatalf("ambiguous concurrent call must never be counted as retry, got %d", got)
		}
	})

	t.Run("extra retry at wrong step fails reconciliation", func(t *testing.T) {
		attempts := []ObservedWireAttempt{
			{TransportID: "conn-X", Route: "/messages", ProducerKind: modelcall.ProducerCoordinator, StepIndex: 5, BodyDigest: "sha256:step5", InputTokens: 4000, StatusCode: 500},
			{TransportID: "conn-X", Route: "/messages", ProducerKind: modelcall.ProducerCoordinator, StepIndex: 5, BodyDigest: "sha256:step5", InputTokens: 4000, StatusCode: 200, IsRetry: true},
		}
		rep := ReconcileObservedAttempts(m, attempts, ReconcileOptions{})
		if len(rep.Violations) == 0 || !strings.Contains(rep.Violations[0], "not in allowed_retry_steps") {
			t.Fatalf("expected wrong-step retry violation, got %+v", rep)
		}
	})

	t.Run("defective production resolver returning inflated cap fails independent check", func(t *testing.T) {
		inflatedCap := cfg.SummaryInputTokens + 4096
		err := CheckCandidateResolverCap(m, modelcall.ProducerCompactionInitial, inflatedCap)
		if err == nil {
			t.Fatalf("expected inflated cap %d to fail against independent YAML allowance %d", inflatedCap, cfg.SummaryInputTokens)
		}
	})
}
