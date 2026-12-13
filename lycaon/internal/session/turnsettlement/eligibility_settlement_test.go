package turnsettlement

import (
	"context"
	"math"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/batchcontrol"
	"github.com/lycaon/lycaon/internal/session/execution"
	"github.com/lycaon/lycaon/internal/session/promptstate"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type spyWorkflowPhases struct{ called int }

func (s *spyWorkflowPhases) ReconcileTurnCompletion(context.Context, string) error {
	s.called++
	return nil
}

type spyWorkflowReports struct{ called int }

func (s *spyWorkflowReports) MaybeDeliverTopologyReport(context.Context, string, string) error {
	s.called++
	return nil
}

type spyWorkflowPolicy struct{ assertCalled int }

func (s *spyWorkflowPolicy) AssertSessionCompletion(context.Context, string) error {
	s.assertCalled++
	return nil
}
func (*spyWorkflowPolicy) CurrentPhase(context.Context, string) string { return "execute" }

func TestFinishAndSettlePending_SideReplyPreservesAssignmentAndDeferredEligibility(t *testing.T) {
	sessionStore := storetest.New(t, "proj-1")
	sess, err := sessionStore.Sessions.Create(t.Context(), api.CreateSessionRequest{}, "proj-1")
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "mark session busy", sessionStore.Sessions.SetSessionStatus(t.Context(), sess.ID, api.SessionStatusBusy))

	status := execution.NewStatus(sessionStore.Sessions, sessionStore.Transcript)
	status.SetPublisher(&events.Publisher{Hub: events.NewMemoryHub()})
	rt := coordinator.NewRuntime(coordinator.RuntimeDeps{})
	phases := &spyWorkflowPhases{}
	reports := &spyWorkflowReports{}
	policy := &spyWorkflowPolicy{}

	svc := New(sessionStore.Sessions, stubGate{}, &promptstate.MutexRegistry{}, status, nil, &batchcontrol.Service{})
	svc.SetRuntime(rt)
	svc.SetWorkflow(&WorkflowDomains{
		Phases:  phases,
		Policy:  policy,
		Reports: reports,
	})

	svc.Begin(sess.ID)
	sideReply := &promptresult.EligibilityDisposition{
		Status:               promptresult.EligibilityStatusSideReply,
		WorkerGeneration:     10,
		ProgressVersion:      3,
		RunID:                "run-1",
		IntentID:             "u2",
		PendingProgressCount: 2,
		HasActiveWorkers:     true,
	}
	svc.NoteEligibility(sess.ID, sideReply)
	if got := svc.Eligibility(sess.ID); !got.IsSideReply() {
		t.Fatalf("Eligibility before Finish = %+v, want side_reply", got)
	}

	testutil.FailErr(t, "finish side reply turn", svc.Finish(t.Context(), sess.ID, false, false, ""))
	if phases.called != 0 || reports.called != 0 || policy.assertCalled != 0 {
		t.Fatalf("side reply must not reconcile/deliver/assert workflow completion: phases=%d reports=%d assert=%d",
			phases.called, reports.called, policy.assertCalled)
	}
	// Deferred eligibility remains readable until SettlePending consumes it.
	if got := svc.Eligibility(sess.ID); !got.IsSideReply() {
		t.Fatalf("deferred Eligibility after Finish = %+v, want side_reply", got)
	}

	testutil.FailErr(t, "settle pending side reply turn", svc.SettlePending(t.Context(), sess.ID))
	if policy.assertCalled != 0 {
		t.Fatalf("SettlePending for side reply must not call AssertSessionCompletion, got %d", policy.assertCalled)
	}
	if got := svc.Eligibility(sess.ID); got != nil {
		t.Fatalf("Eligibility after SettlePending must be cleared, got %+v", got)
	}
}

func TestFinish_OnTurnCompleteObservesEligibilityForOrdinaryAndSideReply(t *testing.T) {
	cases := []struct {
		name        string
		hostTurn    bool
		workersIdle bool
		disp        *promptresult.EligibilityDisposition
		wantStatus  promptresult.EligibilityStatus
		wantPending bool
	}{
		{
			name:        "ordinary eligible host closeout visible during OnTurnComplete",
			hostTurn:    true,
			workersIdle: true,
			disp: &promptresult.EligibilityDisposition{
				Status:           promptresult.EligibilityStatusEligible,
				WorkerGeneration: 14,
				ProgressVersion:  5,
				RunID:            "run-1",
				IntentID:         "u1",
			},
			wantStatus:  promptresult.EligibilityStatusEligible,
			wantPending: true,
		},
		{
			name:        "side reply visible during OnTurnComplete while preserving continuation",
			hostTurn:    true,
			workersIdle: false,
			disp: &promptresult.EligibilityDisposition{
				Status:               promptresult.EligibilityStatusSideReply,
				WorkerGeneration:     15,
				ProgressVersion:      5,
				RunID:                "run-1",
				IntentID:             "u2",
				PendingProgressCount: 2,
				HasActiveWorkers:     true,
			},
			wantStatus:  promptresult.EligibilityStatusSideReply,
			wantPending: true, // Side reply settles itself without installing idle-after-host sleep.
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sessionStore := storetest.New(t, "proj-1")
			sess, err := sessionStore.Sessions.Create(t.Context(), api.CreateSessionRequest{}, "proj-1")
			testutil.FailErr(t, "create session", err)
			testutil.FailErr(t, "mark session busy", sessionStore.Sessions.SetSessionStatus(t.Context(), sess.ID, api.SessionStatusBusy))

			status := execution.NewStatus(sessionStore.Sessions, sessionStore.Transcript)
			status.SetPublisher(&events.Publisher{Hub: events.NewMemoryHub()})
			rt := coordinator.NewRuntime(coordinator.RuntimeDeps{})
			svc := New(sessionStore.Sessions, stubGate{}, &promptstate.MutexRegistry{}, status, nil, &batchcontrol.Service{})
			svc.SetRuntime(rt)

			var observedInOnTurnComplete *promptresult.EligibilityDisposition
			rt.CoordinatorLoop().SetDeps(loopwake.LoopDeps{
				GetSession: func(context.Context, string) (*api.Session, error) {
					return sess, nil
				},
				WorkerCycleIdle: func(context.Context, *api.Session, string) (bool, error) {
					observedInOnTurnComplete = svc.Eligibility(sess.ID)
					return tc.workersIdle, nil
				},
			})

			svc.Begin(sess.ID)
			svc.NoteEligibility(sess.ID, tc.disp)
			testutil.FailErr(t, "finish turn", svc.Finish(t.Context(), sess.ID, false, tc.hostTurn, ""))

			if observedInOnTurnComplete == nil || observedInOnTurnComplete.Status != tc.wantStatus {
				t.Fatalf("OnTurnComplete observed eligibility = %+v, want status %q", observedInOnTurnComplete, tc.wantStatus)
			}
			if observedInOnTurnComplete.WorkerGeneration != tc.disp.WorkerGeneration || observedInOnTurnComplete.ProgressVersion != tc.disp.ProgressVersion {
				t.Fatalf("OnTurnComplete observed versions = (%d, %d), want (%d, %d)",
					observedInOnTurnComplete.WorkerGeneration, observedInOnTurnComplete.ProgressVersion,
					tc.disp.WorkerGeneration, tc.disp.ProgressVersion)
			}
			if gotPending := svc.Pending(sess.ID); gotPending != tc.wantPending {
				t.Fatalf("Pending = %v, want %v", gotPending, tc.wantPending)
			}
			if !tc.wantPending {
				if got := svc.Eligibility(sess.ID); got != nil {
					t.Fatalf("continuing turn must clear transient eligibility after Finish, got %+v", got)
				}
			} else {
				if got := svc.Eligibility(sess.ID); got == nil || got.Status != tc.wantStatus {
					t.Fatalf("deferred eligibility after Finish = %+v, want %q", got, tc.wantStatus)
				}
			}
		})
	}
}

func TestFinish_DC03DC04DispositionGovernsIdleSleepRegistration(t *testing.T) {
	cases := []struct {
		name          string
		disp          *promptresult.EligibilityDisposition
		snap          progress.Snapshot
		liveWorkerGen int64
		wantIdleArmed bool
		wantPending   bool
	}{
		{
			name: "eligible settled report installs awaiting-user idle sleep",
			disp: &promptresult.EligibilityDisposition{
				Status:           promptresult.EligibilityStatusEligible,
				WorkerGeneration: 7,
				ProgressVersion:  2,
			},
			snap: progress.Snapshot{
				Rows: []progress.Row{{ID: "p1", State: progress.ProgressStateDone, Label: "Done"}},
			}.WithDocumentVersion(2),
			liveWorkerGen: 7,
			wantIdleArmed: true,
			wantPending:   true,
		},
		{
			name: "blocked report never installs awaiting-user idle sleep",
			disp: &promptresult.EligibilityDisposition{
				Status:               promptresult.EligibilityStatusBlocked,
				BlockReason:          string(workeroutcomes.EligibilityBlockOpenProgress),
				WorkerGeneration:     7,
				ProgressVersion:      2,
				PendingProgressCount: 2,
			},
			snap: progress.Snapshot{
				Rows: []progress.Row{{ID: "p1", State: progress.ProgressStatePending, Label: "Open"}},
			}.WithDocumentVersion(2),
			liveWorkerGen: 7,
			wantIdleArmed: false,
			wantPending:   false,
		},
		{
			name: "worker generation drift between validation and Finish fails closed",
			disp: &promptresult.EligibilityDisposition{
				Status:           promptresult.EligibilityStatusEligible,
				WorkerGeneration: 7,
				ProgressVersion:  2,
			},
			snap: progress.Snapshot{
				Rows: []progress.Row{{ID: "p1", State: progress.ProgressStateDone, Label: "Done"}},
			}.WithDocumentVersion(2),
			liveWorkerGen: 8,
			wantIdleArmed: false,
			wantPending:   false,
		},
		{
			name: "progress version drift between validation and Finish fails closed",
			disp: &promptresult.EligibilityDisposition{
				Status:           promptresult.EligibilityStatusEligible,
				WorkerGeneration: 7,
				ProgressVersion:  2,
			},
			snap: progress.Snapshot{
				Rows: []progress.Row{{ID: "p1", State: progress.ProgressStateDone, Label: "Done"}},
			}.WithDocumentVersion(3),
			liveWorkerGen: 7,
			wantIdleArmed: false,
			wantPending:   false,
		},
		{
			name: "out-of-range progress version fails closed without idle sleep",
			disp: &promptresult.EligibilityDisposition{
				Status:           promptresult.EligibilityStatusUnknown,
				BlockReason:      string(workeroutcomes.EligibilityBlockUnknownProgressRead),
				WorkerGeneration: 7,
				ProgressVersion:  0,
			},
			snap: progress.Snapshot{
				Rows: []progress.Row{{ID: "p1", State: progress.ProgressStateDone, Label: "Done"}},
			}.WithDocumentVersion(uint64(math.MaxInt64) + 1),
			liveWorkerGen: 7,
			wantIdleArmed: false,
			wantPending:   false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sessionStore := storetest.New(t, "proj-1")
			sess, err := sessionStore.Sessions.Create(t.Context(), api.CreateSessionRequest{}, "proj-1")
			testutil.FailErr(t, "create session", err)
			testutil.FailErr(t, "mark session busy", sessionStore.Sessions.SetSessionStatus(t.Context(), sess.ID, api.SessionStatusBusy))

			status := execution.NewStatus(sessionStore.Sessions, sessionStore.Transcript)
			status.SetPublisher(&events.Publisher{Hub: events.NewMemoryHub()})
			rt := coordinator.NewRuntime(coordinator.RuntimeDeps{})
			svc := New(sessionStore.Sessions, stubGate{}, &promptstate.MutexRegistry{}, status, nil, &batchcontrol.Service{})
			svc.SetRuntime(rt)
			svc.SetProgress(stubProgressReader{snap: tc.snap})

			rt.CoordinatorLoop().SetDeps(loopwake.LoopDeps{
				GetSession: func(context.Context, string) (*api.Session, error) {
					return sess, nil
				},
				ParentWorkerReading: func(context.Context, *api.Session) (workeroutcomes.ParentReading, error) {
					return workeroutcomes.ParentReading{
						CoordinatorSessionID: sess.ID,
						Generation:           tc.liveWorkerGen,
						Known:                true,
					}, nil
				},
			})

			svc.Begin(sess.ID)
			svc.NoteEligibility(sess.ID, tc.disp)
			testutil.FailErr(t, "finish turn", svc.Finish(t.Context(), sess.ID, false, true, ""))

			rec, armed := rt.CoordinatorLoop().Waits.ActiveSleepRecord(sess.ID)
			gotIdleArmed := armed && rec.Kind == loopwake.SleepHoldIdleAfterHost
			if gotIdleArmed != tc.wantIdleArmed {
				t.Fatalf("idle-after-host armed = %v (record=%+v), want %v", gotIdleArmed, rec, tc.wantIdleArmed)
			}
			if gotPending := svc.Pending(sess.ID); gotPending != tc.wantPending {
				t.Fatalf("Pending = %v, want %v", gotPending, tc.wantPending)
			}
		})
	}
}

type dynamicProgressReader struct {
	version *atomic.Int64
	calls   *atomic.Int32
}

func (d dynamicProgressReader) Snapshot(context.Context, string) (progress.Snapshot, error) {
	if d.calls != nil {
		d.calls.Add(1)
	}
	v := uint64(max(0, d.version.Load()))
	return progress.Snapshot{
		Rows: []progress.Row{{ID: "p1", State: progress.ProgressStateDone, Label: "Done"}},
	}.WithDocumentVersion(v), nil
}

func TestDeferredQuiescenceSettlement_RechecksEligibilityAndContendedHandoff(t *testing.T) {
	cases := []struct {
		name           string
		advanceProgVer bool
		wantStatus     api.SessionStatus
	}{
		{
			name:           "contended handoff settles idle when eligibility stays current",
			advanceProgVer: false,
			wantStatus:     api.SessionStatusIdle,
		},
		{
			name:           "contended handoff refuses stale idle when progress version advances",
			advanceProgVer: true,
			wantStatus:     api.SessionStatusBusy,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			sessionStore := storetest.New(t, "proj-1")
			sess, err := sessionStore.Sessions.Create(ctx, api.CreateSessionRequest{}, "proj-1")
			testutil.FailErr(t, "create session", err)
			testutil.FailErr(t, "mark session busy", sessionStore.Sessions.SetSessionStatus(ctx, sess.ID, api.SessionStatusBusy))

			status := execution.NewStatus(sessionStore.Sessions, sessionStore.Transcript)
			status.SetPublisher(&events.Publisher{Hub: events.NewMemoryHub()})
			rt := coordinator.NewRuntime(coordinator.RuntimeDeps{})
			mutexes := &promptstate.MutexRegistry{}
			svc := New(sessionStore.Sessions, stubGate{}, mutexes, status, nil, &batchcontrol.Service{})
			svc.SetRuntime(rt)

			var progVer atomic.Int64
			var snapCalls atomic.Int32
			progVer.Store(2)
			svc.SetProgress(dynamicProgressReader{version: &progVer, calls: &snapCalls})

			rt.CoordinatorLoop().SetDeps(loopwake.LoopDeps{
				GetSession: func(context.Context, string) (*api.Session, error) {
					return sess, nil
				},
				ParentWorkerReading: func(context.Context, *api.Session) (workeroutcomes.ParentReading, error) {
					return workeroutcomes.ParentReading{
						CoordinatorSessionID: sess.ID,
						Generation:           7,
						Known:                true,
					}, nil
				},
			})

			// Hold prompt execution while queuing a loop wake so Finish defers with UserTurnSettleOnQuiescence.
			endExec := rt.CoordinatorLoop().Admission.BeginPromptExecution(ctx, sess.ID)
			svc.Begin(sess.ID)
			_ = rt.CoordinatorLoop().Nudges.Nudge(ctx, sess.ID, anchor.PhaseAdvanced, anchor.PhaseAdvanced, "", anchor.Envelope{})
			svc.NoteEligibility(sess.ID, &promptresult.EligibilityDisposition{
				Status:           promptresult.EligibilityStatusEligible,
				WorkerGeneration: 7,
				ProgressVersion:  2,
			})
			testutil.FailErr(t, "finish deferred quiescence turn", svc.Finish(ctx, sess.ID, false, true, ""))
			if !svc.Pending(sess.ID) {
				endExec()
				t.Fatal("expected deferred quiescence settlement to stay pending while loop wake is queued")
			}
			if got := svc.Eligibility(sess.ID); got == nil || got.WorkerGeneration != 7 || got.ProgressVersion != 2 {
				endExec()
				t.Fatalf("deferred Eligibility after Finish = %+v, want (gen=7, ver=2)", got)
			}

			// Acquire the prompt lock as the existing holder and run pass 1 while the wake is still pending.
			lock := mutexes.Acquire(sess.ID)
			lock.Lock()
			err1, keepChecking := svc.settlePendingLocked(ctx, sess.ID)
			testutil.FailErr(t, "locked pass 1 observing pending wake", err1)
			if !keepChecking || !svc.Pending(sess.ID) {
				endExec()
				lock.Unlock()
				t.Fatalf("expected locked pass 1 to preserve entry with keepChecking=true, got keepChecking=%t pending=%t", keepChecking, svc.Pending(sess.ID))
			}

			// Strictly AFTER pass 1 observed pending and while lock is STILL held:
			// release the wake, optionally advance progress version, and invoke the
			// contending SettlePending against the held prompt lock.
			endExec()
			rt.CoordinatorLoop().Nudges.ClearPending(sess.ID, api.WakeReasonTurnSettled)
			if tc.advanceProgVer {
				progVer.Store(3)
			}
			beforeRecheck := snapCalls.Load()
			testutil.FailErr(t, "contended SettlePending while locked", svc.SettlePending(ctx, sess.ID))
			lock.Unlock()

			// Run ONLY the original holder's post-unlock handoff (no second public SettlePending).
			testutil.FailErr(t, "original holder settlePendingAfterUnlock", svc.settlePendingAfterUnlock(ctx, sess.ID, err1, keepChecking))
			if gotCalls := snapCalls.Load() - beforeRecheck; gotCalls < 1 {
				t.Fatalf("expected deferred quiescence recheck to read progress snapshot, got %d reads", gotCalls)
			}

			after, err := sessionStore.Sessions.Get(ctx, sess.ID)
			testutil.FailErr(t, "read session after contended settlement", err)
			if after.Status != tc.wantStatus {
				t.Fatalf("session status = %q, want %q", after.Status, tc.wantStatus)
			}
			if tc.advanceProgVer && svc.Pending(sess.ID) {
				t.Fatal("stale progress version must clear deferred settlement via UserTurnContinues")
			}
		})
	}
}
