package loopwake

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestHoldParksDoNotImpersonateExplicitWaitTool(t *testing.T) {
	cases := []struct {
		name string
		park func(ctx context.Context, loop *Loop, sessionID string, setHold func(bool))
	}{
		{
			name: "pending user ask parked via OnTurnComplete then released",
			park: func(ctx context.Context, loop *Loop, sessionID string, setHold func(bool)) {
				setHold(true)
				if got := loop.Waits.OnTurnComplete(ctx, sessionID, TurnSettlementFacts{Origin: TurnOriginUser}); got != UserTurnContinues {
					t.Fatalf("OnTurnComplete under active pending ask = %v, want UserTurnContinues", got)
				}
				setHold(false)
			},
		},
		{
			name: "pending user ask parked via ParkForPendingUserInput then released",
			park: func(ctx context.Context, loop *Loop, sessionID string, setHold func(bool)) {
				setHold(true)
				loop.Waits.ParkForPendingUserInput(ctx, sessionID, "waiting for user ask")
				setHold(false)
			},
		},
		{
			name: "host obligation parked via ParkForHostObligation then released",
			park: func(ctx context.Context, loop *Loop, sessionID string, setHold func(bool)) {
				setHold(true)
				loop.Waits.ParkForHostObligation(ctx, sessionID)
				setHold(false)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			sessionID := "sess-hold-release"
			var held atomic.Bool
			loop := NewLoop(LoopDeps{
				GetSession: func(context.Context, string) (*api.Session, error) {
					return &api.Session{ID: sessionID}, nil
				},
				PendingUserInput: func(context.Context, string) bool {
					return held.Load()
				},
				HostObligationHeld: func(context.Context, string) bool {
					return held.Load()
				},
				ParentWorkerReading: func(context.Context, *api.Session) (workeroutcomes.ParentReading, error) {
					return workeroutcomes.ParentReading{
						CoordinatorSessionID: sessionID,
						Generation:           12,
						Known:                true,
					}, nil
				},
			})

			tc.park(ctx, loop, sessionID, held.Store)

			// Recovery host turn completes cleanly with no wait() tool call and no new user prompt.
			settled := true
			got := loop.Waits.OnTurnComplete(ctx, sessionID, TurnSettlementFacts{
				Origin:                      TurnOriginHost,
				OrdinarySettled:             &settled,
				ObservedWorkerGeneration:    12,
				HasObservedWorkerGeneration: true,
			})
			if got != UserTurnSettled {
				t.Fatalf("OnTurnComplete after hold release = %v, want UserTurnSettled", got)
			}
			rec, armed := loop.Waits.ActiveSleepRecord(sessionID)
			if !armed || rec.Kind != SleepHoldIdleAfterHost {
				t.Fatalf("expected idle-after-host sleep after settled recovery turn, got armed=%t rec=%+v", armed, rec)
			}
		})
	}
}

func TestExplicitWaitToolStillSurvivesSleepBreakBeforeFinish(t *testing.T) {
	ctx := t.Context()
	sessionID := "sess-explicit-wait"
	loop := NewLoop(LoopDeps{
		GetSession: func(context.Context, string) (*api.Session, error) {
			return &api.Session{ID: sessionID}, nil
		},
		ParentWorkerReading: func(context.Context, *api.Session) (workeroutcomes.ParentReading, error) {
			return workeroutcomes.ParentReading{
				CoordinatorSessionID: sessionID,
				Generation:           4,
				Known:                true,
			}, nil
		},
	})

	loop.Waits.MarkWaitCalled(sessionID)
	loop.Waits.BreakSleep(ctx, sessionID, "interrupted before finish")

	got := loop.Waits.OnTurnComplete(ctx, sessionID, TurnSettlementFacts{Origin: TurnOriginHost})
	if got != UserTurnContinues {
		t.Fatalf("explicit same-turn wait() must still return UserTurnContinues, got %v", got)
	}
}
