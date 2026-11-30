package actionoutcome

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

func TestTurnPreservesAttributedCancellationInItsContinuation(t *testing.T) {
	for _, tc := range []struct {
		source api.TurnCancellationSource
		reason api.ContinuationReason
	}{
		{api.TurnCancellationSourceUser, api.ContinuationReasonUserInterrupted},
		{api.TurnCancellationSourceHost, api.ContinuationReasonActionInterrupted},
		{api.TurnCancellationSourceShutdown, api.ContinuationReasonSessionClosed},
	} {
		t.Run(string(tc.source), func(t *testing.T) {
			var sessions Sessions
			s := sessions.For("chat")
			ctx, action := Capture(t.Context(), api.ContinuationActionFeedback)
			wake := s.Receive(ctx, "chat", 1, "phase_advanced")
			_, turn := BeginTurn(WithTicket(ctx, wake), s.Turns, "chat", "turn")
			action.Commit(s, "chat", nil)
			turn.Finish(nil, context.DeadlineExceeded, tc.source)

			readCtx, cancel := context.WithCancel(t.Context())
			cancel()
			gotTurn, err := s.Turns.Await(readCtx, "turn")
			if err != nil || gotTurn.Outcome != api.TurnOutcomeKindCanceled || gotTurn.CanceledBy != tc.source || gotTurn.SettledAt.IsZero() {
				t.Fatalf("canceled turn = %+v, %v", gotTurn, err)
			}
			gotAction, err := s.Actions.Await(readCtx, action.ID())
			if err != nil || gotAction.State != api.ContinuationStateNotContinued || gotAction.Reason != tc.reason || gotAction.TurnID != "turn" {
				t.Fatalf("canceled continuation = %+v, %v", gotAction, err)
			}
		})
	}
}
