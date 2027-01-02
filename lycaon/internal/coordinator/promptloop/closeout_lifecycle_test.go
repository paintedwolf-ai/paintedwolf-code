package promptloop

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestAssembledCloseoutClearsRetryStateOnlyAfterCommit(t *testing.T) {
	for _, result := range []string{"committed", "empty", "failed"} {
		t.Run(result, func(t *testing.T) {
			cleared := 0
			failure := errors.New("commit failed")
			loop := NewPromptLoopForTest(PromptLoopDeps{
				Closeout: CloseoutDeps{
					CloseoutTrackingDeps: CloseoutTrackingDeps{
						ClearCloseoutStall: func(context.Context, string) { cleared++ },
					},
					AssembleLedgerCloseout: func(context.Context, string, string, []string, guidance.CloseoutDraft, int) (guidance.CoordinatorCompletionReport, *api.CitationGrounding) {
						text := "retained report"
						if result == "empty" {
							text = ""
						}
						return guidance.CoordinatorCompletionReport{Synthesis: text}, &api.CitationGrounding{HostAssembled: true}
					},
				},
				Projection: ProjectionDeps{
					UpdateMessage: func(context.Context, string, string, api.Message) error {
						if result == "failed" {
							return failure
						}
						return nil
					},
				},
			})
			st := &promptLoopTurnState{draftSlotID: "draft", draftSlotAppended: true,
				turnCloseoutState: turnCloseoutState{closeoutRetry: closeoutRetryState{attempt: 3, prevKey: "offender", codes: []string{"citation"}}}}
			out, err := loop.Closeout.emitAssembledCloseout(t.Context(), &api.Session{ID: "session"}, "session", "implement_investigate", markdownRead("draft", false).Draft, nil, st, nil)
			if result == "failed" {
				if !errors.Is(err, failure) {
					t.Fatalf("error = %v, want commit failure", err)
				}
			} else {
				testutil.FailErr(t, "assemble closeout", err)
			}
			if result == "committed" {
				if !out.committed || cleared != 1 || st.closeoutRetry.attempt != 0 || st.closeoutRetry.prevKey != "" || len(st.closeoutRetry.codes) != 0 {
					t.Fatalf("committed retry state not cleared: cleared=%d state=%+v", cleared, st)
				}
			} else if out.committed || cleared != 0 || st.closeoutRetry.attempt != 3 || st.closeoutRetry.prevKey != "offender" || len(st.closeoutRetry.codes) != 1 {
				t.Fatalf("uncommitted retry state changed: cleared=%d state=%+v", cleared, st)
			}
		})
	}
}

func TestUserSendStartsCloseoutIntentOnlyOnDelivery(t *testing.T) {
	for _, delivery := range []string{"delivered", "empty", "failed"} {
		t.Run(delivery, func(t *testing.T) {
			resets := 0
			failure := errors.New("delivery failed")
			loop := NewPromptLoopForTest(PromptLoopDeps{
				Closeout: CloseoutDeps{
					CloseoutTrackingDeps: CloseoutTrackingDeps{
						BeginCloseoutIntent: func(context.Context, string) { resets++ },
					},
				},
				Inbox: InboxDeps{
					TakeUserSend: func(context.Context, string) ([]api.Message, error) {
						switch delivery {
						case "failed":
							return nil, failure
						case "empty":
							return nil, nil
						default:
							return []api.Message{{Role: api.MessageRoleUser, Content: "new direction"}}, nil
						}
					},
				},
			})
			st := &promptLoopTurnState{turnCloseoutState: turnCloseoutState{closeoutRetry: closeoutRetryState{attempt: 3, prevKey: "offender", codes: []string{"citation"}}}}
			prompt := "original"
			sent, err := loop.Inbox.takeUserSend(t.Context(), "session", st, &prompt)
			if delivery == "failed" {
				if !errors.Is(err, failure) {
					t.Fatalf("delivery error = %v", err)
				}
			} else {
				testutil.FailErr(t, "deliver user direction", err)
			}
			if delivery == "delivered" {
				if !sent || resets != 1 || st.closeoutRetry.attempt != 0 || st.closeoutRetry.prevKey != "" || len(st.closeoutRetry.codes) != 0 {
					t.Fatalf("new intent retained retry state: resets=%d state=%+v", resets, st)
				}
			} else if sent || resets != 0 || st.closeoutRetry.attempt != 3 || st.closeoutRetry.prevKey != "offender" || len(st.closeoutRetry.codes) != 1 {
				t.Fatalf("no direction changed retry state: resets=%d state=%+v", resets, st)
			}
		})
	}
}

func TestCloseoutContinuationRestoresWholeRetryProjection(t *testing.T) {
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Closeout: CloseoutDeps{
			CloseoutStallState: func(context.Context, string) guidance.RetainedCloseout {
				return guidance.RetainedCloseout{Active: true, Attempt: 3, PrevKey: "offender", Draft: markdownRead("retained draft", false).Draft, ForcedBy: []string{"first", "second"}}
			},
		},
	})
	setup, err := loop.preparePromptLoop(t.Context(), PromptRunInput{
		SessionID: "session", Session: &api.Session{ID: "session"}, ProfileID: "coordinator",
	})
	testutil.FailErr(t, "prepare continued closeout", err)
	got := setup.state.closeoutRetry
	if got.attempt != 3 || got.prevKey != "offender" || len(got.codes) != 2 || got.codes[0] != "first" || got.codes[1] != "second" {
		t.Fatalf("incomplete retry projection: %+v", got)
	}
}

func TestCloseoutContinuationRestoresRetiredRetryBudgets(t *testing.T) {
	loop := NewPromptLoopForTest(PromptLoopDeps{Closeout: CloseoutDeps{
		CloseoutStallState: func(context.Context, string) guidance.RetainedCloseout {
			return guidance.RetainedCloseout{Attempt: 2, DocumentAttempt: 1}
		},
	}})
	setup, err := loop.preparePromptLoop(t.Context(), PromptRunInput{SessionID: "session", Session: &api.Session{ID: "session"}, ProfileID: "coordinator"})
	testutil.FailErr(t, "prepare resumed work", err)
	if got := setup.state.closeoutRetry; got.attempt != 2 || got.documentAttempt != 1 || got.prevKey != "" || len(got.codes) != 0 {
		t.Fatalf("retired retry budgets = %+v", got)
	}
}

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
	nextObs := obs
	var incomingFrameObs []*modelcall.CloseoutObservations

	loop := NewPromptLoopForTest(PromptLoopDeps{
		Context: ContextDeps{
			Tools: toolstest.NewRegistry(),
			Limits: func(context.Context, *api.Session) (settings.SessionLimits, error) {
				return settings.DefaultSessionLimits(), nil
			},
			BuildMessages: func(_ context.Context, _ *api.Session, history []api.Message, frame *inject.CoordinatorTurnFrame) ([]api.Message, error) {
				if frame != nil {
					incomingFrameObs = append(incomingFrameObs, frame.CloseoutObservations)
					frame.CloseoutObservations = nextObs
				}
				return history, nil
			},
		},
	})

	sess := &api.Session{ID: "sess-1", ProjectID: "proj-1", AgentType: "coordinator"}
	history := []api.Message{{ID: "m1", Role: api.MessageRoleUser, Content: "Check gate.go"}}
	st := &promptLoopTurnState{
		coordinatorFrameReady: true,
		offeredToolSchemas:    map[string]map[string]any{},
	}

	// Turn 1: observations produced by assembly land on req.Debug, and st.coordinatorFrame is cleared.
	req1, err := loop.Model.buildTurnRequest(t.Context(), sess, sess.ID, history, "coordinator", 0, 5, false, st)
	testutil.FailErr(t, "build request 1", err)
	if req1.Req.Debug.CloseoutObservations != obs {
		t.Fatalf("req1 CloseoutObservations = %+v, want %+v", req1.Req.Debug.CloseoutObservations, obs)
	}
	if st.coordinatorFrame.CloseoutObservations != nil {
		t.Fatalf("st.coordinatorFrame retained CloseoutObservations after buildTurnRequest: %+v", st.coordinatorFrame.CloseoutObservations)
	}

	// Turn 2 / retry / absent inject: no carryover from Turn 1.
	nextObs = nil
	req2, err := loop.Model.buildTurnRequest(t.Context(), sess, sess.ID, history, "coordinator", 1, 5, false, st)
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
