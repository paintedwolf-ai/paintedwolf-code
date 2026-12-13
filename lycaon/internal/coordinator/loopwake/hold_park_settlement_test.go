package loopwake

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestHoldParksDoNotImpersonateExplicitWaitTool(t *testing.T) {
	cases := []struct {
		name     string
		wantKind SleepHoldKind
		park     func(t *testing.T, ctx context.Context, h *wholeSetHarness, wf *toggleHoldWF)
	}{
		{
			name:     "pending user ask parked via OnTurnComplete then released",
			wantKind: SleepHoldPendingAsk,
			park: func(t *testing.T, ctx context.Context, h *wholeSetHarness, wf *toggleHoldWF) {
				t.Helper()
				wf.setHolds(true, false, false)
				if got := h.loop.Waits.OnTurnComplete(ctx, h.sessionID, TurnSettlementFacts{Origin: TurnOriginUser}); got != UserTurnContinues {
					t.Fatalf("OnTurnComplete under active pending ask = %v, want UserTurnContinues", got)
				}
			},
		},
		{
			name:     "pending user ask parked via ParkForPendingUserInput then released",
			wantKind: SleepHoldPendingAsk,
			park: func(t *testing.T, ctx context.Context, h *wholeSetHarness, wf *toggleHoldWF) {
				t.Helper()
				wf.setHolds(true, false, false)
				h.loop.Waits.ParkForPendingUserInput(ctx, h.sessionID, "waiting for user ask")
			},
		},
		{
			name:     "host obligation parked via ParkForHostObligation then released",
			wantKind: SleepHoldHostObligation,
			park: func(t *testing.T, ctx context.Context, h *wholeSetHarness, wf *toggleHoldWF) {
				t.Helper()
				wf.setHolds(false, false, true)
				h.loop.Waits.ParkForHostObligation(ctx, h.sessionID)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			h := newWholeSetHarness(t, "sess-hold-release")
			wf := &toggleHoldWF{
				run:       &api.WorkflowRun{ID: "run-hold", Status: api.WorkflowRunStatusRunning, CurrentPhase: "work"},
				holdKinds: []string{"scan"},
			}
			deps := loopDepsForTest()
			deps.WorkflowSource = workflowFixturePorts(wf)
			deps.GetSession = func(_ context.Context, id string) (*api.Session, error) {
				return &api.Session{ID: id, ProjectID: h.projectID, Status: api.SessionStatusBusy}, nil
			}
			deps.ParentWorkerReading = func(context.Context, *api.Session) (workeroutcomes.ParentReading, error) {
				return workeroutcomes.ParentReading{
					CoordinatorSessionID: h.sessionID,
					Generation:           12,
					Known:                true,
				}, nil
			}
			h.loop.SetDeps(deps)

			tc.park(t, ctx, h, wf)

			// Verify the expected genuine hold was actually armed before release.
			recBefore, armedBefore := h.loop.Waits.ActiveSleepRecord(h.sessionID)
			if !armedBefore || recBefore.Kind != tc.wantKind {
				t.Fatalf("expected hold %q armed before release, got armed=%t rec=%+v", tc.wantKind, armedBefore, recBefore)
			}

			// Release hold without a new user prompt and settle the recovery host turn.
			wf.setHolds(false, false, false)
			settled := true
			got := h.loop.Waits.OnTurnComplete(ctx, h.sessionID, TurnSettlementFacts{
				Origin:                      TurnOriginHost,
				OrdinarySettled:             &settled,
				ObservedWorkerGeneration:    12,
				HasObservedWorkerGeneration: true,
			})
			if got != UserTurnSettled {
				t.Fatalf("OnTurnComplete after hold release = %v, want UserTurnSettled", got)
			}
			rec, armed := h.loop.Waits.ActiveSleepRecord(h.sessionID)
			if !armed || rec.Kind != SleepHoldIdleAfterHost {
				t.Fatalf("expected idle-after-host sleep after settled recovery turn, got armed=%t rec=%+v", armed, rec)
			}
		})
	}
}

func TestExplicitWaitToolStillSurvivesSleepBreakBeforeFinish(t *testing.T) {
	ctx := t.Context()
	h := newWholeSetHarness(t, "sess-explicit-wait")
	deps := loopDepsForTest()
	deps.GetSession = func(_ context.Context, id string) (*api.Session, error) {
		return &api.Session{ID: id, ProjectID: h.projectID, Status: api.SessionStatusBusy}, nil
	}
	deps.ParentWorkerReading = func(context.Context, *api.Session) (workeroutcomes.ParentReading, error) {
		return workeroutcomes.ParentReading{
			CoordinatorSessionID: h.sessionID,
			Generation:           4,
			Known:                true,
		}, nil
	}
	h.loop.SetDeps(deps)

	h.loop.Waits.MarkWaitCalled(h.sessionID)
	h.loop.Waits.BreakSleep(ctx, h.sessionID, "interrupted before finish", false)

	// Turn is otherwise fully eligible to settle; only the preserved waitThisTurn
	// marker from MarkWaitCalled keeps OnTurnComplete returning UserTurnContinues.
	settled := true
	got := h.loop.Waits.OnTurnComplete(ctx, h.sessionID, TurnSettlementFacts{
		Origin:                      TurnOriginHost,
		OrdinarySettled:             &settled,
		ObservedWorkerGeneration:    4,
		HasObservedWorkerGeneration: true,
	})
	if got != UserTurnContinues {
		t.Fatalf("explicit same-turn wait() must still return UserTurnContinues, got %v", got)
	}
}
