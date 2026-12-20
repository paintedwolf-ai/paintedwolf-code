package loopwake

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSettlementReadRetryOwnership(t *testing.T) {
	for _, tc := range []struct {
		name    string
		retire  bool
		coBatch bool
	}{
		{name: "unreadable workers"},
		{name: "session retired", retire: true},
		{name: "admission retry owns successor", coBatch: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				const id = "session"
				engine := NewLoopEngine()
				deps := loopDepsForTest()
				deps.GetSession = func(context.Context, string) (*api.Session, error) {
					return &api.Session{ID: id, Status: api.SessionStatusBusy}, nil
				}
				deps.WorkflowSource = workflowFixturePorts(StubLoopWF{
					run: &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusRunning, CurrentPhase: "work"},
				})
				unavailable := errors.New("read unavailable")
				if !tc.coBatch {
					deps.ParentWorkerReading = func(context.Context, *api.Session) (workeroutcomes.ParentReading, error) {
						return workeroutcomes.ParentReading{}, unavailable
					}
				}
				var checks, prompts atomic.Int32
				deps.OnLoopQuiescent = func(context.Context, string) {
					if prompts.Load() == 0 {
						checks.Add(1)
						engine.Nudges.ResetSettlement(id)
					}
				}
				deps.RunPrompt = func(context.Context, HostWakeActionableInput) (*promptresult.Result, error) {
					prompts.Add(1)
					return &promptresult.Result{}, nil
				}
				engine.SetDeps(deps)
				recheck := func() {
					if got := engine.Nudges.RetrySettlementCheck(ctx, id, unavailable); got != UserTurnSettleOnQuiescence {
						t.Fatalf("recheck ownership = %v", got)
					}
				}
				recheck()
				if tc.retire {
					engine.Nudges.ClearPending(id, api.WakeReasonSessionClosed)
				}
				if tc.coBatch {
					pending := newSettlementWake("run-1")
					if got := engine.Nudges.retrySettlementRead(ctx, id, &pending, unavailable); got != UserTurnSettleOnQuiescence {
						t.Fatalf("admission ownership = %v", got)
					}
				}
				time.Sleep(defaultReadRetryBaseDelay)
				synctest.Wait()
				var wantChecks, wantPrompts int32
				switch {
				case tc.coBatch:
					wantPrompts = 1
				case !tc.retire:
					// A successful recheck starts the next episode at its first delay.
					recheck()
					time.Sleep(defaultReadRetryBaseDelay)
					synctest.Wait()
					wantChecks = 2
				}
				if checks.Load() != wantChecks || prompts.Load() != wantPrompts || engine.Nudges.HasPendingLoopWakes(id) {
					t.Fatalf("checks=%d prompts=%d pending=%t", checks.Load(), prompts.Load(), engine.Nudges.HasPendingLoopWakes(id))
				}
			})
		})
	}
}
