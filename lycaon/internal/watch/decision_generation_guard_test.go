package watch

import (
	"context"
	"testing"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestCollectInitialCoordinatorMatchesGuardsDecisionWatchWithGeneration(t *testing.T) {
	store := &Store{
		coordinatorLookup: func(context.Context, string) (WorkerWatchStateSnapshot, error) {
			return WorkerWatchStateSnapshot{
				HasParentGeneration: true,
				ParentGeneration:    42,
				HasWorkerCycle:      true,
				OpenDecisions: []OpenWorkerDecisionFact{
					{
						WorkerHandle: "worker-a",
						JobID:        "job-a",
						AskedAt:      "2026-05-01T12:00:00Z",
						Request:      api.WorkerDecisionRequest{DecisionID: "decision-a", WorkerID: "job-a", ChildSessionID: "child-a", Question: "Proceed?"},
					},
				},
			}, nil
		},
	}
	req := RegisterRequest{
		Owner: Owner{Kind: OwnerSession, SessionID: "parent-1"},
		Conditions: []awaitstore.Condition{
			{Kind: "worker_decision_needed"},
		},
	}
	matches, _, guard, err := collectInitialCoordinatorMatches(t.Context(), store, req)
	if err != nil {
		t.Fatalf("collectInitialCoordinatorMatches: %v", err)
	}
	if len(matches) != 1 {
		t.Fatalf("matches = %d, want 1", len(matches))
	}
	if guard == nil || guard.ParentSessionID != "parent-1" || guard.Expected != 42 {
		t.Fatalf("generation guard = %+v, want {ParentSessionID:parent-1 Expected:42}", guard)
	}
}
