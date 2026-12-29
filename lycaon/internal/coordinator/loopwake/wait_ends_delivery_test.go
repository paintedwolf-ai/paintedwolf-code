package loopwake

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/awaitstore"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestDeliverEndedWaitsRetainsUnsavedWaitsOnFailureWithoutDuplicatingFirst(t *testing.T) {
	deliveries := &WaitDeliveries{}
	sessionID := "session-wait-ends"
	deliveries.rememberEndedWait(sessionID, awaitstore.Condition{ID: "w1", Summary: "first wait"})
	deliveries.rememberEndedWait(sessionID, awaitstore.Condition{ID: "w2", Summary: "second wait"})
	deliveries.rememberEndedWait(sessionID, awaitstore.Condition{ID: "w3", Summary: "third wait"})

	saveErr := errors.New("transcript append failed")
	var saved []string
	failSecond := true
	err := deliveries.DeliverEndedWaits(t.Context(), sessionID, func(_ context.Context, ended awaitstore.Condition) error {
		if failSecond && ended.ID == "w2" {
			failSecond = false
			return saveErr
		}
		saved = append(saved, ended.ID)
		return nil
	})
	if !errors.Is(err, saveErr) {
		t.Fatalf("first delivery error = %v, want %v", err, saveErr)
	}
	if !slices.Equal(saved, []string{"w1"}) {
		t.Fatalf("saved after failure on second wait = %v, want [w1]", saved)
	}

	testutil.FailErr(t, "retry remaining ended waits", deliveries.DeliverEndedWaits(t.Context(), sessionID, func(_ context.Context, ended awaitstore.Condition) error {
		saved = append(saved, ended.ID)
		return nil
	}))
	if !slices.Equal(saved, []string{"w1", "w2", "w3"}) {
		t.Fatalf("saved after retry = %v, want [w1 w2 w3]", saved)
	}
	if remaining := deliveries.TakeEndedWaits(t.Context(), sessionID); len(remaining) != 0 {
		t.Fatalf("remaining ended waits after full delivery = %v, want empty", remaining)
	}
}
