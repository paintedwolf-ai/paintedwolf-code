package loopwake

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/actionoutcome"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestWatchWakesCarryTheirSuppliedRequestAndContinuation(t *testing.T) {
	for _, source := range []string{"ambient_watch", "standing_watch"} {
		t.Run(source, func(t *testing.T) {
			loop := NewLoopEngine()
			const session, turn = "session", "turn"
			records := loop.Outcomes.For(session)
			ctx, action := actionoutcome.Capture(t.Context(), api.ContinuationActionFeedback)
			err := loop.Nudges.RunWatchWake(ctx, session, source, func(ctx context.Context) error {
				ctx, outcome := actionoutcome.BeginTurn(ctx, records.Turns, session, turn)
				if actionoutcome.RequiresWakeRequest(ctx) {
					t.Fatal("watch lost its admitted request")
				}
				actionoutcome.Dispatch(ctx)
				outcome.Finish(nil, nil, "")
				return nil
			})
			testutil.FailErr(t, "dispatch watch wake", err)
			action.Commit(records, session, nil)
			trail := loop.Outcomes.Trails()[session]
			if len(trail.Wakes) != 1 || trail.Wakes[0].Anchor != source ||
				trail.Wakes[0].State != api.WakeStateDelivered || trail.Wakes[0].TurnID != turn {
				t.Fatalf("watch wake trail = %+v", trail.Wakes)
			}
			if len(trail.Continuations) != 1 || trail.Continuations[0].State != api.ContinuationStateContinued ||
				trail.Continuations[0].TurnID != turn {
				t.Fatalf("watch continuation trail = %+v", trail.Continuations)
			}
		})
	}
}

func TestPromotedProgramRefusalSharesTheLeaseContinuation(t *testing.T) {
	loop := NewLoopEngine()
	const session, lease, turn = "session", "park-lease", "resume"
	records := loop.Outcomes.For(session)
	ctx, action := actionoutcome.Capture(t.Context(), api.ContinuationActionFeedback)
	handoff := &actionoutcome.Handoff{}
	loop.Nudges.routeProgramRefusal(ctx, session, lease, handoff)
	action.Commit(records, session, nil)

	ctx, outcome := actionoutcome.BeginTurn(actionoutcome.WithLease(t.Context(), lease, handoff), records.Turns, session, turn)
	actionoutcome.Dispatch(ctx)
	outcome.Finish(nil, nil, "")

	trail := loop.Outcomes.Trails()[session]
	if len(trail.Wakes) != 1 || trail.Wakes[0].State != api.WakeStateRoutedToWait || trail.Wakes[0].LeaseID != lease ||
		len(trail.Turns) != 1 || trail.Turns[0].LeaseID != lease {
		t.Fatalf("parked refusal trail = %+v", trail)
	}
	if len(trail.Continuations) != 1 || trail.Continuations[0].State != api.ContinuationStateContinued || trail.Continuations[0].TurnID != turn {
		t.Fatalf("parked refusal continuation = %+v", trail.Continuations)
	}
}
