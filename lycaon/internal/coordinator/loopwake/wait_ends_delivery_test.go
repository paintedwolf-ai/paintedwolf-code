package loopwake

import (
	"context"
	"errors"
	"slices"
	"testing"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestDeliverEndedWaitsRetainsUnsavedWaitsOnFailureWithoutDuplicatingFirst(t *testing.T) {
	deliveries := &WaitDeliveries{}
	sessionID := "session-wait-ends"
	deliveries.rememberEndedWait(sessionID, awaitstore.Condition{Handle: "w1", Summary: "first wait"})
	deliveries.rememberEndedWait(sessionID, awaitstore.Condition{Handle: "w2", Summary: "second wait"})
	deliveries.rememberEndedWait(sessionID, awaitstore.Condition{Handle: "w3", Summary: "third wait"})

	saveErr := errors.New("transcript append failed")
	var saved []string
	failSecond := true
	err := deliveries.DeliverEndedWaits(t.Context(), sessionID, func(_ context.Context, ended awaitstore.Condition) error {
		if failSecond && ended.Handle == "w2" {
			failSecond = false
			return saveErr
		}
		saved = append(saved, ended.Handle)
		return nil
	})
	if !errors.Is(err, saveErr) {
		t.Fatalf("first delivery error = %v, want %v", err, saveErr)
	}
	if !slices.Equal(saved, []string{"w1"}) {
		t.Fatalf("saved after failure on second wait = %v, want [w1]", saved)
	}

	testutil.FailErr(t, "retry remaining ended waits", deliveries.DeliverEndedWaits(t.Context(), sessionID, func(_ context.Context, ended awaitstore.Condition) error {
		saved = append(saved, ended.Handle)
		return nil
	}))
	if !slices.Equal(saved, []string{"w1", "w2", "w3"}) {
		t.Fatalf("saved after retry = %v, want [w1 w2 w3]", saved)
	}
	if remaining := deliveries.TakeEndedWaits(t.Context(), sessionID); len(remaining) != 0 {
		t.Fatalf("remaining ended waits after full delivery = %v, want empty", remaining)
	}
}

func TestDeliverEndedWaitsDistinguishesIdenticalContentEntries(t *testing.T) {
	deliveries := &WaitDeliveries{}
	sessionID := "session-equal-waits"
	identical := awaitstore.Condition{Kind: "process_exit", Handle: "proc-1", Summary: "exited 0"}
	deliveries.rememberEndedWait(sessionID, identical)
	deliveries.rememberEndedWait(sessionID, identical)

	saveErr := errors.New("transient save error on second identical wait")
	delivered := 0
	err := deliveries.DeliverEndedWaits(t.Context(), sessionID, func(_ context.Context, _ awaitstore.Condition) error {
		delivered++
		if delivered == 2 {
			return saveErr
		}
		return nil
	})
	if !errors.Is(err, saveErr) {
		t.Fatalf("first pass error = %v, want %v", err, saveErr)
	}
	if delivered != 2 {
		t.Fatalf("deliver attempts before failure = %d, want 2", delivered)
	}

	// Only the first identical entry was removed; the second remains queued and
	// delivers cleanly on retry without duplicating the first.
	retryDelivered := 0
	testutil.FailErr(t, "retry second identical wait", deliveries.DeliverEndedWaits(t.Context(), sessionID, func(_ context.Context, _ awaitstore.Condition) error {
		retryDelivered++
		return nil
	}))
	if retryDelivered != 1 {
		t.Fatalf("retry delivered count = %d, want 1", retryDelivered)
	}
	if remaining := deliveries.TakeEndedWaits(t.Context(), sessionID); len(remaining) != 0 {
		t.Fatalf("remaining ended waits after retry = %v, want empty", remaining)
	}
}
