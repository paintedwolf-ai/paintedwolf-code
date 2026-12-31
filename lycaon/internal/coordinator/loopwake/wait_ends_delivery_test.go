package loopwake

import (
	"errors"
	"slices"
	"testing"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestDeliverEndedWaitsRetainsUnsavedWaitsOnFailureWithoutDuplicatingFirst(t *testing.T) {
	deliveries := &WaitDeliveries{}
	sessionID := "session-wait-ends"
	deliveries.rememberEndedWait(sessionID, EndedWait{MessageID: "w1", Condition: awaitstore.Condition{Handle: "w1", Report: "first wait"}})
	deliveries.rememberEndedWait(sessionID, EndedWait{MessageID: "w2", Condition: awaitstore.Condition{Handle: "w2", Report: "second wait"}})
	deliveries.rememberEndedWait(sessionID, EndedWait{MessageID: "w3", Condition: awaitstore.Condition{Handle: "w3", Report: "third wait"}})

	saveErr := errors.New("transcript append failed")
	var saved []string
	failSecond := true
	err := deliveries.DeliverEndedWaits(t.Context(), sessionID, func(ended EndedWait) error {
		if failSecond && ended.Condition.Handle == "w2" {
			failSecond = false
			return saveErr
		}
		saved = append(saved, ended.Condition.Handle)
		return nil
	})
	if !errors.Is(err, saveErr) {
		t.Fatalf("first delivery error = %v, want %v", err, saveErr)
	}
	if !slices.Equal(saved, []string{"w1"}) {
		t.Fatalf("saved after failure on second wait = %v, want [w1]", saved)
	}

	testutil.FailErr(t, "retry remaining ended waits", deliveries.DeliverEndedWaits(t.Context(), sessionID, func(ended EndedWait) error {
		saved = append(saved, ended.Condition.Handle)
		return nil
	}))
	if !slices.Equal(saved, []string{"w1", "w2", "w3"}) {
		t.Fatalf("saved after retry = %v, want [w1 w2 w3]", saved)
	}
	testutil.FailErr(t, "check drained waits", deliveries.DeliverEndedWaits(t.Context(), sessionID, func(ended EndedWait) error {
		t.Fatalf("redelivered wait %s", ended.MessageID)
		return nil
	}))
}

func TestDeliverEndedWaitsDistinguishesIdenticalContentEntries(t *testing.T) {
	deliveries := &WaitDeliveries{}
	sessionID := "session-equal-waits"
	identical := awaitstore.Condition{Kind: "process_exit", Handle: "proc-1", Report: "exited 0"}
	deliveries.rememberEndedWait(sessionID, EndedWait{MessageID: "first", Condition: identical})
	deliveries.rememberEndedWait(sessionID, EndedWait{MessageID: "second", Condition: identical})

	saveErr := errors.New("transient save error on second identical wait")
	delivered := 0
	err := deliveries.DeliverEndedWaits(t.Context(), sessionID, func(_ EndedWait) error {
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
	testutil.FailErr(t, "retry second identical wait", deliveries.DeliverEndedWaits(t.Context(), sessionID, func(_ EndedWait) error {
		retryDelivered++
		return nil
	}))
	if retryDelivered != 1 {
		t.Fatalf("retry delivered count = %d, want 1", retryDelivered)
	}
	testutil.FailErr(t, "check drained waits", deliveries.DeliverEndedWaits(t.Context(), sessionID, func(ended EndedWait) error {
		t.Fatalf("redelivered wait %s", ended.MessageID)
		return nil
	}))
}
