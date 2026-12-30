package turnsettlement

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type continuationApproval struct {
	waiting atomic.Bool
}

func (a *continuationApproval) HumanApprovalAwaiting(context.Context, string) (bool, error) {
	return a.waiting.Load(), nil
}

func TestPendingWorkContinuationOwnership(t *testing.T) {
	open := progress.NewSnapshot("run-1", progress.Row{ID: "p1", State: progress.ProgressStatePending, Label: "Open step"})
	for _, tc := range []struct {
		name                                   string
		deny                                   func(*loopwake.LoopDeps)
		escalated, transient, persistent, hold bool
		want                                   api.SessionStatus
	}{
		{name: "wrong role", deny: func(d *loopwake.LoopDeps) {
			d.IsCoordinatorSession = func(context.Context, *api.Session) bool { return false }
		}, want: api.SessionStatusIdle},
		{name: "disabled loop", deny: func(d *loopwake.LoopDeps) {
			d.Limits = func(context.Context, *api.Session) (settings.SessionLimits, error) {
				limits := settings.DefaultSessionLimits()
				disabled := false
				limits.CoordinatorLoop = &disabled
				return limits, nil
			}
		}, want: api.SessionStatusIdle},
		{name: "already escalated", deny: func(d *loopwake.LoopDeps) {
			d.IsEscalated = func(string) bool { return true }
		}, want: api.SessionStatusIdle},
		{name: "no active run", deny: func(d *loopwake.LoopDeps) {
			d.WorkflowSource.Runs = completedNoActiveRunWorkflow{}
		}, want: api.SessionStatusIdle},
		{name: "escalated before dispatch", escalated: true, want: api.SessionStatusIdle},
		{name: "approval released", hold: true, want: api.SessionStatusBusy},
		{name: "escalated during hold", hold: true, escalated: true, want: api.SessionStatusIdle},
		{name: "recovered admission", transient: true, want: api.SessionStatusBusy},
		{name: "read recovery exhausted", persistent: true, want: api.SessionStatusIdle},
		{name: "successor owns the turn", want: api.SessionStatusBusy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			var prompts, failures atomic.Int32
			var escalated, unavailable atomic.Bool
			unavailable.Store(tc.transient || tc.persistent)
			var h *quiescenceHarness
			h = newQuiescenceHarness(t, open, nil, func(context.Context, loopwake.HostWakeActionableInput) (*promptresult.Result, error) {
				prompts.Add(1)
				h.svc.Begin(h.sess.ID)
				return &promptresult.Result{}, nil
			})
			loop := h.rt.CoordinatorLoop()
			deps := h.deps
			approval := &continuationApproval{}
			deps.WorkflowSource.Approvals = approval
			deps.IsEscalated = func(string) bool { return escalated.Load() }
			deps.GetSession = func(c context.Context, id string) (*api.Session, error) {
				if unavailable.Load() {
					return nil, errors.New("session unavailable")
				}
				return h.store.Sessions.Get(c, id)
			}
			deps.OnReadRecoveryExhausted = func(c context.Context, id string, err error) {
				failures.Add(1)
				if settleErr := h.svc.SettleBlocked(c, id, api.SessionIdleDispositionTurnError, ReadFailureCode); settleErr != nil {
					t.Errorf("settle exhausted retry: %v", settleErr)
				}
			}
			if tc.deny != nil {
				tc.deny(deps)
			}
			release := loop.Admission.BeginPromptExecution(ctx, h.sess.ID)
			h.svc.Begin(h.sess.ID)
			testutil.FailErr(t, "finish predecessor", h.svc.Finish(ctx, h.sess.ID, false, false, ""))
			if got := loop.Nudges.HasPendingLoopWakes(h.sess.ID); got != (tc.deny == nil) {
				t.Fatalf("pending before predecessor release = %v", got)
			}
			if tc.transient {
				unavailable.Store(false)
			}
			escalated.Store(tc.escalated && !tc.hold)
			approval.waiting.Store(tc.hold)
			release()
			testutil.FailErr(t, "drain predecessor", h.svc.Drain(ctx, h.sess.ID))
			if tc.hold {
				loop.Turns.WaitForAsyncTurns(ctx)
				record, armed := loop.Waits.ActiveSleepRecord(h.sess.ID)
				if !armed || record.Kind != loopwake.SleepHoldHumanApproval || !h.svc.Pending(h.sess.ID) || prompts.Load() != 0 {
					t.Fatalf("approval hold lost ownership: armed=%v kind=%v pending=%v prompts=%d", armed, record.Kind, h.svc.Pending(h.sess.ID), prompts.Load())
				}
				escalated.Store(tc.escalated)
				approval.waiting.Store(false)
				testutil.FailErr(t, "release approval", h.svc.Drain(ctx, h.sess.ID))
			}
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
			if loop.Waits.IsSleeping(h.sess.ID) {
				t.Fatal("open progress cannot arm idle sleep")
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

func TestDeniedContinuationAfterIdleVersionRace(t *testing.T) {
	for _, tc := range []struct {
		name  string
		fresh bool
		want  api.SessionIdleDisposition
	}{
		{name: "fresh version settles", fresh: true, want: api.SessionIdleDispositionCompleted},
		{name: "persistent mismatch closes with an error", want: api.SessionIdleDispositionTurnError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			done := progress.NewSnapshot("run-1", progress.Row{ID: "p1", State: progress.ProgressStateDone, Label: "Complete"})
			h := newQuiescenceHarness(t, done, nil, func(context.Context, loopwake.HostWakeActionableInput) (*promptresult.Result, error) {
				t.Error("ineligible coordinator ran a continuation")
				return &promptresult.Result{}, nil
			})
			loop := h.rt.CoordinatorLoop()
			h.deps.IsCoordinatorSession = func(context.Context, *api.Session) bool { return false }
			loop.Subscriptions.SetWaitStore(&awaitstore.Store{DB: h.store.DB()})
			var reads atomic.Int32
			h.svc.SetProgress(hookProgressReader{onSnapshot: func(context.Context, string) (progress.Snapshot, error) {
				if n := reads.Add(1); n > 2 {
					t.Errorf("unexpected repeated settlement attempt %d", n)
					return done.WithDocumentVersion(0), nil
				} else if n == 2 && tc.fresh {
					return done.WithDocumentVersion(0), nil
				}
				return done.WithDocumentVersion(1), nil
			}})
			h.svc.Begin(h.sess.ID)
			testutil.FailErr(t, "finish on mismatched version", h.svc.Finish(ctx, h.sess.ID, false, true, ""))
			if !h.svc.Pending(h.sess.ID) || loop.Waits.IsSleeping(h.sess.ID) {
				t.Fatal("stale version should defer settlement without arming sleep")
			}
			testutil.FailErr(t, "recheck idle version", h.svc.Drain(ctx, h.sess.ID))
			idle := collectIdleDispositions(t, h.eventCh)
			if reads.Load() != 2 || len(idle) != 1 || idle[0] != tc.want || h.svc.Pending(h.sess.ID) || loop.Waits.IsSleeping(h.sess.ID) != tc.fresh {
				t.Fatalf("reads=%d idle=%v pending=%t sleeping=%t", reads.Load(), idle, h.svc.Pending(h.sess.ID), loop.Waits.IsSleeping(h.sess.ID))
			}
		})
	}
}

func TestLockedRecoveryStopsAtExhaustionAndAllowsANewTurn(t *testing.T) {
	ctx := t.Context()
	var recovered atomic.Bool
	var h *quiescenceHarness
	var prompts atomic.Int32
	h = newQuiescenceHarness(t, progress.Snapshot{}, nil, func(context.Context, loopwake.HostWakeActionableInput) (*promptresult.Result, error) {
		prompts.Add(1)
		h.svc.Begin(h.sess.ID)
		return &promptresult.Result{}, nil
	})
	id := h.sess.ID
	h.deps.IsCoordinatorSession = func(context.Context, *api.Session) bool { return recovered.Load() }
	h.deps.OnReadRecoveryExhausted = func(context.Context, string, error) {
		t.Error("locked recovery also dispatched an asynchronous failure")
	}
	h.svc.SetProgress(stubProgressReader{err: errors.New("progress unavailable")})
	loop := h.rt.CoordinatorLoop()
	h.svc.Begin(id)
	testutil.FailErr(t, "finish with unavailable progress", h.svc.Finish(ctx, id, false, false, ""))
	testutil.WaitFor(t, "blocked recovery settles the session", func() bool {
		updated, err := h.store.Sessions.Get(ctx, id)
		return err == nil && updated.Status == api.SessionStatusIdle && !loop.Turns.Active(id)
	})
	loop.Turns.WaitForAsyncTurns(ctx)
	idle := collectIdleEvents(t, h.eventCh)
	if len(idle) != 1 || idle[0].IdleDisposition != api.SessionIdleDispositionTurnError || idle[0].LastMessage == "" {
		t.Fatalf("read failure events = %+v", idle)
	}
	if prompts.Load() != 0 || h.svc.Pending(id) || loop.Nudges.HasPendingLoopWakes(id) {
		t.Fatalf("recovery outcome = %+v, prompts = %d, pending = %t", idle, prompts.Load(), h.svc.Pending(id))
	}

	testutil.FailErr(t, "start independent turn", h.store.Sessions.SetSessionStatus(ctx, id, api.SessionStatusBusy))
	release := loop.Admission.BeginPromptExecution(ctx, id)
	h.svc.Begin(id)
	testutil.FailErr(t, "finish next turn", h.svc.Finish(ctx, id, false, false, ""))
	recovered.Store(true)
	release()
	testutil.WaitFor(t, "new recovery episode delivers the wake", func() bool {
		return prompts.Load() > 0 && !loop.Nudges.HasPendingLoopWakes(id)
	})
	loop.Turns.WaitForAsyncTurns(ctx)
	if prompts.Load() != 1 || h.svc.Pending(id) || len(collectIdleEvents(t, h.eventCh)) != 0 {
		t.Fatalf("successor prompts = %d, pending = %t", prompts.Load(), h.svc.Pending(id))
	}
}

func TestLockedContinuationExhaustionPublishesOnce(t *testing.T) {
	ctx := t.Context()
	open := progress.NewSnapshot("run-1", progress.Row{ID: "p1", State: progress.ProgressStatePending, Label: "Open step"})
	var prompts atomic.Int32
	var h *quiescenceHarness
	h = newQuiescenceHarness(t, open, nil, func(context.Context, loopwake.HostWakeActionableInput) (*promptresult.Result, error) {
		prompts.Add(1)
		h.svc.Begin(h.sess.ID)
		return &promptresult.Result{}, nil
	})
	loop := h.rt.CoordinatorLoop()
	h.svc.Begin(h.sess.ID)
	for range 3 {
		lock := h.promptMutex.Acquire(h.sess.ID)
		lock.Lock()
		release := loop.Admission.BeginPromptExecution(ctx, h.sess.ID)
		err := h.svc.Finish(ctx, h.sess.ID, false, true, "")
		release()
		lock.Unlock()
		testutil.FailErr(t, "finish locked turn", err)
		testutil.FailErr(t, "drain continuation", h.svc.Drain(ctx, h.sess.ID))
		loop.Turns.WaitForAsyncTurns(ctx)
	}
	testutil.FailErr(t, "repeat settlement", h.svc.SettlePending(ctx, h.sess.ID))
	idle := collectIdleEvents(t, h.eventCh)
	if prompts.Load() != 2 || len(idle) != 1 || idle[0].IdleDisposition != api.SessionIdleDispositionCompleted ||
		idle[0].LastMessage != h.svc.notices[ContinuationExhaustedCode] {
		t.Fatalf("continuations=%d idle=%+v", prompts.Load(), idle)
	}
}
