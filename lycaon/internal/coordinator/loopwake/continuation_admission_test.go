package loopwake

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestTurnCompletionDeniedContinuation(t *testing.T) {
	deniedCases := []struct {
		name      string
		configure func(deps *LoopDeps, sess *api.Session)
	}{
		{
			name: "wrong role",
			configure: func(deps *LoopDeps, sess *api.Session) {
				sess.AgentType = "implementer"
				deps.IsCoordinatorSession = func(_ context.Context, s *api.Session) bool {
					return s != nil && s.AgentType == "coordinator"
				}
			},
		},
		{
			name: "loop disabled",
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
			name: "escalated",
			configure: func(deps *LoopDeps, _ *api.Session) {
				deps.IsEscalated = func(string) bool { return true }
			},
		},
		{
			name: "inactive workflow",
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
}
