package turnsettlement

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPendingWorkContinuationOwnership(t *testing.T) {
	open := progress.NewSnapshot("run-1", progress.Row{ID: "p1", State: progress.ProgressStatePending, Label: "Open step"})
	for _, tc := range []struct {
		name                                     string
		denied, escalated, transient, persistent bool
		want                                     api.SessionStatus
	}{
		{name: "wrong role", denied: true, want: api.SessionStatusIdle},
		{name: "escalated before dispatch", escalated: true, want: api.SessionStatusIdle},
		{name: "recovered admission", transient: true, want: api.SessionStatusBusy},
		{name: "read recovery exhausted", persistent: true, want: api.SessionStatusIdle},
		{name: "successor owns the turn", want: api.SessionStatusBusy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			var prompts, failures atomic.Int32
			var escalated, failedOnce atomic.Bool
			var h *quiescenceHarness
			h = newQuiescenceHarness(t, open, nil, func(context.Context, loopwake.HostWakeActionableInput) (*promptresult.Result, error) {
				prompts.Add(1)
				h.svc.Begin(h.sess.ID)
				return &promptresult.Result{}, nil
			})
			loop := h.rt.CoordinatorLoop()
			deps := h.deps
			deps.IsCoordinatorSession = func(context.Context, *api.Session) bool { return !tc.denied }
			deps.IsEscalated = func(string) bool { return escalated.Load() }
			deps.GetSession = func(c context.Context, id string) (*api.Session, error) {
				if tc.persistent || tc.transient && failedOnce.CompareAndSwap(false, true) {
					return nil, errors.New("session unavailable")
				}
				return h.store.Sessions.Get(c, id)
			}
			deps.OnReadRecoveryExhausted = func(c context.Context, id string, err error) {
				failures.Add(1)
				if settleErr := h.svc.SettleBlocked(c, id, api.SessionIdleDispositionTurnError, "COORDINATOR_STATE_READ_UNKNOWN", err.Error()); settleErr != nil {
					t.Errorf("settle exhausted retry: %v", settleErr)
				}
			}
			loop.SetDeps(deps)
			release := loop.Admission.BeginPromptExecution(ctx, h.sess.ID)
			h.svc.Begin(h.sess.ID)
			testutil.FailErr(t, "finish predecessor", h.svc.Finish(ctx, h.sess.ID, false, false, ""))
			if !tc.denied && !loop.Nudges.HasPendingLoopWakes(h.sess.ID) {
				t.Fatal("expected continuation or retry before releasing predecessor")
			}
			escalated.Store(tc.escalated)
			release()
			testutil.FailErr(t, "drain predecessor", h.svc.Drain(ctx, h.sess.ID))
			if tc.persistent || tc.transient {
				testutil.WaitFor(t, "settlement retry completes", func() bool {
					return !loop.Nudges.HasPendingLoopWakes(h.sess.ID) && !loop.Turns.Active(h.sess.ID)
				})
			}
			loop.Turns.WaitForAsyncTurns(ctx)
			updated, err := h.store.Sessions.Get(ctx, h.sess.ID)
			testutil.FailErr(t, "read persisted status", err)
			if updated.Status != tc.want || h.svc.Pending(h.sess.ID) || loop.Nudges.HasPendingLoopWakes(h.sess.ID) {
				t.Fatalf("status=%s want=%s deferred=%v pending=%v", updated.Status, tc.want, h.svc.Pending(h.sess.ID), loop.Nudges.HasPendingLoopWakes(h.sess.ID))
			}
			idle := collectIdleDispositions(t, h.eventCh)
			if tc.want == api.SessionStatusBusy {
				if prompts.Load() != 1 || failures.Load() != 0 || len(idle) != 0 {
					t.Fatalf("successor prompts=%d failures=%d idle=%v", prompts.Load(), failures.Load(), idle)
				}
				return
			}
			wantDisposition := api.SessionIdleDispositionCompleted
			var wantFailures int32
			if tc.persistent {
				wantDisposition = api.SessionIdleDispositionTurnError
				wantFailures = 1
			}
			if prompts.Load() != 0 || failures.Load() != wantFailures || len(idle) != 1 || idle[0] != wantDisposition {
				t.Fatalf("prompts=%d failures=%d idle=%v", prompts.Load(), failures.Load(), idle)
			}
		})
	}
}
