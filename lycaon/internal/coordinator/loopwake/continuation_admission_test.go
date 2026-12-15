package loopwake

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestOnTurnComplete_HostContinuationAdmissionAndRecovery(t *testing.T) {
	deniedCases := []struct {
		name      string
		configure func(deps *LoopDeps, sess *api.Session)
	}{
		{
			name: "non-coordinator session settles without stranding busy",
			configure: func(deps *LoopDeps, sess *api.Session) {
				sess.AgentType = "implementer"
				deps.IsCoordinatorSession = func(_ context.Context, s *api.Session) bool {
					return s != nil && s.AgentType == "coordinator"
				}
			},
		},
		{
			name: "coordinator loop disabled settles without stranding busy",
			configure: func(deps *LoopDeps, _ *api.Session) {
				deps.Limits = func(context.Context, *api.Session) settings.SessionLimits {
					limits := settings.DefaultSessionLimits()
					disabled := false
					limits.CoordinatorLoop = &disabled
					return limits
				}
			},
		},
		{
			name: "escalated session settles without stranding busy",
			configure: func(deps *LoopDeps, _ *api.Session) {
				deps.IsEscalated = func(string) bool { return true }
			},
		},
		{
			name: "no active workflow run settles without stranding busy",
			configure: func(deps *LoopDeps, _ *api.Session) {
				deps.WorkflowSource = workflowFixturePorts(StubLoopWF{run: nil})
			},
		},
	}

	openProgressFacts := TurnSettlementFacts{
		Origin:               TurnOriginUser,
		TurnID:               "turn-open-progress",
		RunID:                "run-1",
		OpenRequiredProgress: true,
		ProgressVersion:      1,
		HasProgressVersion:   true,
	}

	for _, tc := range deniedCases {
		t.Run(tc.name, func(t *testing.T) {
			h := newWholeSetHarness(t, "sess-cont-denied")
			h.loop.Subscriptions.SetClock(fakeProgramClock{h.clock})
			h.setReading(workeroutcomes.ParentReading{Known: true, Generation: 0}, nil)

			sess := &api.Session{ID: h.sessionID, ProjectID: h.projectID, Status: api.SessionStatusBusy, AgentType: "coordinator"}
			var prompts atomic.Int32
			deps := loopDepsForTest()
			deps.WorkflowSource = workflowFixturePorts(StubLoopWF{
				run: &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusRunning, CurrentPhase: "work"},
			})
			deps.GetSession = func(context.Context, string) (*api.Session, error) { return sess, nil }
			deps.ParentWorkerReading = func(context.Context, *api.Session) (workeroutcomes.ParentReading, error) {
				return workeroutcomes.ParentReading{Known: true, Generation: 0}, nil
			}
			deps.RunPrompt = func(context.Context, HostWakeActionableInput) (*promptresult.Result, error) {
				prompts.Add(1)
				return &promptresult.Result{}, nil
			}
			tc.configure(&deps, sess)
			h.loop.SetDeps(deps)

			if cont := h.loop.Waits.OnTurnComplete(t.Context(), h.sessionID, openProgressFacts); cont != UserTurnSettled {
				t.Fatalf("OnTurnComplete = %v, want UserTurnSettled", cont)
			}
			h.loop.Turns.WaitForAsyncTurns(t.Context())
			if h.loop.Waits.IsSleeping(h.sessionID) {
				t.Fatal("must not arm awaiting-user sleep on ineligible turn")
			}
			if prompts.Load() != 0 || h.loop.Nudges.HasPendingLoopWakes(h.sessionID) {
				t.Fatalf("prompts=%d pending=%v, want 0/false", prompts.Load(), h.loop.Nudges.HasPendingLoopWakes(h.sessionID))
			}
		})
	}

	t.Run("transient lookup error at settlement retries and recovers to run continuation", func(t *testing.T) {
		h := newWholeSetHarness(t, "sess-cont-transient")
		h.loop.Subscriptions.SetClock(fakeProgramClock{h.clock})
		h.loop.Nudges.retryBaseDelay = 5 * time.Millisecond
		h.loop.Nudges.maxReadRetryAttempts = 3
		h.setReading(workeroutcomes.ParentReading{Known: true, Generation: 0}, nil)

		sess := &api.Session{ID: h.sessionID, ProjectID: h.projectID, Status: api.SessionStatusBusy, AgentType: "coordinator"}
		var lookups atomic.Int32
		var prompts atomic.Int32
		deps := loopDepsForTest()
		deps.WorkflowSource = workflowFixturePorts(StubLoopWF{
			run: &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusRunning, CurrentPhase: "work"},
		})
		deps.GetSession = func(context.Context, string) (*api.Session, error) {
			if lookups.Add(1) == 1 {
				return nil, errors.New("sqlite busy")
			}
			return sess, nil
		}
		deps.IsCoordinatorSession = func(_ context.Context, s *api.Session) bool {
			return s != nil && s.AgentType == "coordinator"
		}
		deps.ParentWorkerReading = func(context.Context, *api.Session) (workeroutcomes.ParentReading, error) {
			return workeroutcomes.ParentReading{Known: true, Generation: 0}, nil
		}
		deps.RunPrompt = func(context.Context, HostWakeActionableInput) (*promptresult.Result, error) {
			prompts.Add(1)
			return &promptresult.Result{}, nil
		}
		h.loop.SetDeps(deps)

		if cont := h.loop.Waits.OnTurnComplete(t.Context(), h.sessionID, openProgressFacts); cont != UserTurnContinues {
			t.Fatalf("OnTurnComplete = %v, want UserTurnContinues", cont)
		}
		testutil.WaitFor(t, "transient lookup error recovers and runs continuation", func() bool {
			return prompts.Load() == 1
		})
		h.loop.Turns.WaitForAsyncTurns(t.Context())
	})

	t.Run("persistent lookup error at settlement exhausts into OnReadRecoveryExhausted", func(t *testing.T) {
		h := newWholeSetHarness(t, "sess-cont-persistent")
		h.loop.Subscriptions.SetClock(fakeProgramClock{h.clock})
		h.loop.Nudges.retryBaseDelay = 5 * time.Millisecond
		h.loop.Nudges.maxReadRetryAttempts = 2
		h.setReading(workeroutcomes.ParentReading{Known: true, Generation: 0}, nil)

		var exhausted atomic.Int32
		deps := loopDepsForTest()
		deps.WorkflowSource = workflowFixturePorts(StubLoopWF{
			run: &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusRunning, CurrentPhase: "work"},
		})
		deps.GetSession = func(context.Context, string) (*api.Session, error) {
			return nil, errors.New("sqlite permanently unavailable")
		}
		deps.ParentWorkerReading = func(context.Context, *api.Session) (workeroutcomes.ParentReading, error) {
			return workeroutcomes.ParentReading{Known: true, Generation: 0}, nil
		}
		deps.OnReadRecoveryExhausted = func(context.Context, string, error) {
			exhausted.Add(1)
		}
		deps.RunPrompt = func(context.Context, HostWakeActionableInput) (*promptresult.Result, error) {
			return &promptresult.Result{}, nil
		}
		h.loop.SetDeps(deps)

		if cont := h.loop.Waits.OnTurnComplete(t.Context(), h.sessionID, openProgressFacts); cont != UserTurnContinues {
			t.Fatalf("OnTurnComplete = %v, want UserTurnContinues", cont)
		}
		testutil.WaitFor(t, "persistent lookup error exhausts bounded recovery", func() bool {
			return exhausted.Load() == 1
		})
		h.loop.Turns.WaitForAsyncTurns(t.Context())
	})

	t.Run("eligibility flip between scheduling and dispatch invokes OnSettlementBlocked after releasing turn", func(t *testing.T) {
		h := newWholeSetHarness(t, "sess-cont-flip")
		h.loop.Subscriptions.SetClock(fakeProgramClock{h.clock})
		h.setReading(workeroutcomes.ParentReading{Known: true, Generation: 0}, nil)

		sess := &api.Session{ID: h.sessionID, ProjectID: h.projectID, Status: api.SessionStatusBusy, AgentType: "coordinator"}
		var escalated atomic.Bool
		var blockedReason atomic.Value
		var turnsActiveAtCallback atomic.Bool
		deps := loopDepsForTest()
		deps.WorkflowSource = workflowFixturePorts(StubLoopWF{
			run: &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusRunning, CurrentPhase: "work"},
		})
		deps.GetSession = func(context.Context, string) (*api.Session, error) { return sess, nil }
		deps.IsCoordinatorSession = func(_ context.Context, s *api.Session) bool {
			return s != nil && s.AgentType == "coordinator"
		}
		deps.IsEscalated = func(string) bool { return escalated.Load() }
		deps.ParentWorkerReading = func(context.Context, *api.Session) (workeroutcomes.ParentReading, error) {
			return workeroutcomes.ParentReading{Known: true, Generation: 0}, nil
		}
		deps.OnSettlementBlocked = func(_ context.Context, _ string, reason string) {
			turnsActiveAtCallback.Store(h.loop.Turns.Active(h.sessionID))
			blockedReason.Store(reason)
		}
		deps.RunPrompt = func(context.Context, HostWakeActionableInput) (*promptresult.Result, error) {
			t.Error("RunPrompt should not execute after session escalated")
			return &promptresult.Result{}, nil
		}
		h.loop.SetDeps(deps)

		// Hold prompt execution while scheduling so eligibility can flip before dispatch.
		endPrompt := h.loop.Admission.BeginPromptExecution(t.Context(), h.sessionID)
		if cont := h.loop.Waits.OnTurnComplete(t.Context(), h.sessionID, openProgressFacts); cont != UserTurnContinues {
			endPrompt()
			t.Fatalf("OnTurnComplete = %v, want UserTurnContinues", cont)
		}
		escalated.Store(true)
		endPrompt()

		testutil.WaitFor(t, "OnSettlementBlocked fires after eligibility flip", func() bool {
			r, _ := blockedReason.Load().(string)
			return r == string(api.WakeReasonEscalated)
		})
		h.loop.Turns.WaitForAsyncTurns(t.Context())
		if turnsActiveAtCallback.Load() {
			t.Fatal("Turns.Active was still true during OnSettlementBlocked callback")
		}
	})
}
