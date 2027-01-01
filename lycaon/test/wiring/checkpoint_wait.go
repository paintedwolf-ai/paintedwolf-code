package wiring

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// WaitForCard returns the one card of kind that the session waits for. It fails
// when ended delivers first, because then no card can come any more, and when
// the session asks for something else.
func WaitForCard[T any](ctx context.Context, t testing.TB, h *Harness, sessionID string, kind wire.CheckpointKind, ended <-chan T) wire.CheckpointEvent {
	t.Helper()
	var card wire.CheckpointEvent
	testutil.WaitFor(t, "the "+string(kind)+" card is pending", func() bool {
		select {
		case result := <-ended:
			t.Fatalf("the work ended without a %s card: %+v\nlast tool result: %s", kind, result, lastToolResult(ctx, h, sessionID))
		default:
		}
		pending, err := h.Sessions.Checkpoints.ListPending(ctx, sessionID, nil)
		testutil.FailErr(t, "list pending cards", err)
		if len(pending) == 0 {
			return false
		}
		if len(pending) > 1 || pending[0].Kind != kind {
			t.Fatalf("%d cards wait, the first of kind %s, want one %s", len(pending), pending[0].Kind, kind)
		}
		card = pending[0]
		return true
	})
	return card
}

// WaitForEnd returns what ended delivers. It fails when the session waits for a
// card instead, because then nobody would answer it.
func WaitForEnd[T any](ctx context.Context, t testing.TB, h *Harness, sessionID string, ended <-chan T) T {
	t.Helper()
	var result T
	testutil.WaitFor(t, "the work ends", func() bool {
		select {
		case result = <-ended:
			return true
		default:
		}
		pending, err := h.Sessions.Checkpoints.ListPending(ctx, sessionID, nil)
		testutil.FailErr(t, "list pending cards", err)
		if len(pending) != 0 {
			t.Fatalf("the work waits for another card: %+v", pending[0])
		}
		return false
	})
	return result
}

// lastToolResult tells why the work did not come as far as its card.
func lastToolResult(ctx context.Context, h *Harness, sessionID string) string {
	messages, err := h.Store.Transcript.GetMessages(ctx, sessionID)
	if err != nil {
		return err.Error()
	}
	for _, message := range slices.Backward(messages) {
		if message.ToolResult != nil {
			return fmt.Sprintf("%+v", *message.ToolResult)
		}
	}
	return "none"
}
