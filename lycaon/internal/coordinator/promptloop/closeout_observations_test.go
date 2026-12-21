package promptloop

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestBuildTurnRequestPropagatesAndPreventsCloseoutObservationCarryover(t *testing.T) {
	obs := &modelcall.CloseoutObservations{
		VerificationSummary: &api.CompletionReportVerificationSummary{
			Attempts: []api.CompletionReportVerificationAttempt{{
				CheckRef:        "verify-call-1",
				ToolCallID:      "verify-call-1",
				DisplayName:     "echo VERIFY_OK gate.go",
				RunDisposition:  api.VerificationRunDispositionObservation,
				ExecutionState:  api.VerificationExecutionStateExecuted,
				ObservedVerdict: api.VerificationObservedVerdictPassed,
				SourceMatch:     "unknown",
				Coverage:        api.VerificationCoverageUndeclared,
			}},
		},
	}
	var nextObs *modelcall.CloseoutObservations = obs
	var incomingFrameObs []*modelcall.CloseoutObservations

	reg := tools.NewRegistry()
	mt := &modelTurn{
		Context: &promptContext{
			Deps: ContextDeps{
				Tools: reg,
				Limits: func(context.Context, *api.Session) settings.SessionLimits {
					return settings.DefaultSessionLimits()
				},
				BuildMessages: func(_ context.Context, _ *api.Session, history []api.Message, frame *inject.CoordinatorTurnFrame) ([]api.Message, error) {
					if frame != nil {
						incomingFrameObs = append(incomingFrameObs, frame.CloseoutObservations)
						frame.CloseoutObservations = nextObs
					}
					return history, nil
				},
			},
		},
		Tools:    &turnTools{},
		Inbox:    &turnInbox{},
		Closeout: &turnCloseout{},
	}

	sess := &api.Session{ID: "sess-1", ProjectID: "proj-1", AgentType: "coordinator"}
	history := []api.Message{{ID: "m1", Role: api.MessageRoleUser, Content: "Check gate.go"}}
	st := &promptLoopTurnState{
		coordinatorFrameReady: true,
		offeredToolSchemas:    map[string]map[string]any{},
	}

	// Turn 1: observations produced by assembly land on req.Debug, and st.coordinatorFrame is cleared.
	req1, err := mt.buildTurnRequest(t.Context(), sess, sess.ID, history, "coordinator", 0, 5, false, st)
	testutil.FailErr(t, "build request 1", err)
	if req1.Req.Debug.CloseoutObservations != obs {
		t.Fatalf("req1 CloseoutObservations = %+v, want %+v", req1.Req.Debug.CloseoutObservations, obs)
	}
	if st.coordinatorFrame.CloseoutObservations != nil {
		t.Fatalf("st.coordinatorFrame retained CloseoutObservations after buildTurnRequest: %+v", st.coordinatorFrame.CloseoutObservations)
	}

	// Turn 2 / retry / absent inject: no carryover from Turn 1.
	nextObs = nil
	req2, err := mt.buildTurnRequest(t.Context(), sess, sess.ID, history, "coordinator", 1, 5, false, st)
	testutil.FailErr(t, "build request 2", err)
	if req2.Req.Debug.CloseoutObservations != nil {
		t.Fatalf("req2 carried over CloseoutObservations: %+v", req2.Req.Debug.CloseoutObservations)
	}
	for i, seen := range incomingFrameObs {
		if seen != nil {
			t.Fatalf("incoming frame[%d] carried stale CloseoutObservations: %+v", i, seen)
		}
	}

	// clearCallObservations also drops any stamped observations.
	st.coordinatorFrame.CloseoutObservations = obs
	st.clearCallObservations()
	if st.coordinatorFrame.CloseoutObservations != nil {
		t.Fatalf("clearCallObservations did not clear CloseoutObservations: %+v", st.coordinatorFrame.CloseoutObservations)
	}
}
