package execution

import (
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/session/lifecycle"
)

func TestCancelRegistrationReplacementAndRelease(t *testing.T) {
	var state Lifetime
	var order []string
	state.RegisterCancel("session", func(error) { order = append(order, "replaced") })
	state.RegisterCancel("session", func(error) {
		if state.Running("session") {
			t.Error("cancel callback observed an active registration")
		}
		order = append(order, "current")
	})
	if len(order) != 1 || order[0] != "replaced" || !state.Running("session") {
		t.Fatalf("replacement changed cancellation order: %v", order)
	}
	state.Cancel("session")
	state.Cancel("session")
	if len(order) != 2 || order[1] != "current" || state.Running("session") {
		t.Fatalf("cancel did not release exactly once: %v", order)
	}
}

func TestContinuationCaptureCancelAndUserStopPrecedence(t *testing.T) {
	var state Lifetime
	// Capture with no active turn returns a harmless no-op.
	state.CaptureForContinuation("sess")()
	if state.UserStoppedTurn("sess") {
		t.Fatal("UserStoppedTurn = true before any stop")
	}

	// CaptureForContinuation cancels only the exact captured turn with ErrHostContinuation.
	var firstCause error
	state.RegisterCancel("sess", func(cause error) { firstCause = cause })
	cancelFirst := state.CaptureForContinuation("sess")
	cancelFirst()
	if !errors.Is(firstCause, lifecycle.ErrHostContinuation) {
		t.Fatalf("first turn cause = %v, want ErrHostContinuation", firstCause)
	}

	// A captured callback for a superseded turn must not cancel a newer turn.
	state.RegisterCancel("sess", func(error) {})
	cancelOld := state.CaptureForContinuation("sess")
	var secondCause error
	state.RegisterCancel("sess", func(cause error) { secondCause = cause })
	cancelOld()
	if secondCause != nil || !state.Running("sess") {
		t.Fatalf("superseded capture affected newer turn: cause=%v running=%v", secondCause, state.Running("sess"))
	}

	// CancelForContinuation cancels with ErrHostContinuation, and a subsequent
	// CancelByUser still records UserStoppedTurn until a fresh turn registers.
	state.CancelForContinuation("sess")
	if !errors.Is(secondCause, lifecycle.ErrHostContinuation) {
		t.Fatalf("CancelForContinuation cause = %v, want ErrHostContinuation", secondCause)
	}
	state.CancelByUser("sess")
	if !state.UserStoppedTurn("sess") {
		t.Fatal("UserStoppedTurn = false after CancelByUser")
	}
	state.RegisterCancel("sess", func(error) {})
	if state.UserStoppedTurn("sess") {
		t.Fatal("UserStoppedTurn = true after new turn registered")
	}
}
