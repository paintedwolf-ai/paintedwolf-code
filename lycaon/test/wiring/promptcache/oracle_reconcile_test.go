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
			// Logical call A (attempt 1 fails 429, attempt 2 succeeds at allowed step 2)
			{TransportID: "conn-A", Route: "/v1/messages", ProducerKind: modelcall.ProducerCoordinator, StepIndex: 2, BodyDigest: sameDigest, InputTokens: 4000, StatusCode: 429},
			// Logical call B (byte-identical concurrent call on same route, succeeds immediately)
			{TransportID: "conn-B", Route: "/v1/messages", ProducerKind: modelcall.ProducerCoordinator, StepIndex: 2, BodyDigest: sameDigest, InputTokens: 4000, StatusCode: 200},
			// Retry of logical call A
			{TransportID: "conn-A", Route: "/v1/messages", ProducerKind: modelcall.ProducerCoordinator, StepIndex: 2, BodyDigest: sameDigest, InputTokens: 4000, StatusCode: 200, IsRetry: true},
		}
		rep := ReconcileObservedAttempts(m, attempts)
		if len(rep.Violations) != 0 {
			t.Fatalf("unexpected violations: %v", rep.Violations)
		}
		if got := rep.LogicalCallsByProducer[modelcall.ProducerCoordinator]; got != 2 {
			t.Fatalf("logical calls = %d, want 2 (must not conflate byte-identical calls as retries)", got)
		}
		if got := len(rep.RetriesByProducer[modelcall.ProducerCoordinator]); got != 1 {
			t.Fatalf("retries = %d, want 1", got)
		}
	})

	t.Run("byte-identical concurrent calls without transport identity are marked ambiguous unknown", func(t *testing.T) {
		sameDigest := "sha256:identical-paid-wire-bytes"
		attempts := []ObservedWireAttempt{
			{TransportID: "", Route: "/v1/messages", ProducerKind: modelcall.ProducerCoordinator, StepIndex: 2, BodyDigest: sameDigest, InputTokens: 4000, StatusCode: 200},
			{TransportID: "", Route: "/v1/messages", ProducerKind: modelcall.ProducerCoordinator, StepIndex: 2, BodyDigest: sameDigest, InputTokens: 4000, StatusCode: 200},
		}
		rep := ReconcileObservedAttempts(m, attempts)
		if rep.AmbiguousConcurrent != 1 || len(rep.Violations) == 0 {
			t.Fatalf("expected ambiguous concurrent violation, got %+v", rep)
		}
		if got := len(rep.RetriesByProducer[modelcall.ProducerCoordinator]); got != 0 {
			t.Fatalf("ambiguous concurrent call must never be counted as retry, got %d", got)
		}
	})

	t.Run("extra retry at wrong step fails reconciliation", func(t *testing.T) {
		attempts := []ObservedWireAttempt{
			{TransportID: "conn-X", Route: "/v1/messages", ProducerKind: modelcall.ProducerCoordinator, StepIndex: 5, BodyDigest: "sha256:step5", InputTokens: 4000, StatusCode: 500},
			{TransportID: "conn-X", Route: "/v1/messages", ProducerKind: modelcall.ProducerCoordinator, StepIndex: 5, BodyDigest: "sha256:step5", InputTokens: 4000, StatusCode: 200, IsRetry: true},
		}
		rep := ReconcileObservedAttempts(m, attempts)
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
