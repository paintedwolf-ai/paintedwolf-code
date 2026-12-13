package promptloop

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/citationmd"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/jsonshape"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestHandleAcceptedCloseoutReport_BlocksIneligibleBeforeCitationRepair(t *testing.T) {
	resumeCalled := 0
	noteRejectCalled := 0
	committedCalled := 0

	loop := &PromptLoop{
		Closeout: &turnCloseout{
			Deps: CloseoutDeps{
				EvaluateCloseoutBlock: func(context.Context, *api.Session, *oar.GuardContext) (*oar.Decision, error) {
					t.Fatal("citation grounding OAR must not run when assignment is ineligible")
					return nil, nil
				},
				CloseoutTrackingDeps: CloseoutTrackingDeps{
					CheckReportEligibility: func(context.Context, *api.Session, []api.Message, string, []string, bool) *promptresult.EligibilityDisposition {
						return &promptresult.EligibilityDisposition{
							Status:               promptresult.EligibilityStatusBlocked,
							BlockReason:          "open_progress",
							RemedyCode:           "PROGRESS_OPEN_BEFORE_CLOSEOUT",
							WorkerGeneration:     12,
							ProgressVersion:      4,
							PendingProgressCount: 4,
							PendingRows:          []string{"p2", "p3", "p4", "p5"},
						}
					},
					ResumeCloseoutWork: func(context.Context, string) { resumeCalled++ },
					NoteCloseoutGroundingReject: func(context.Context, string, string, string, guidance.CloseoutDraft, []jsonshape.Issue) (int, string) {
						noteRejectCalled++
						return 1, ""
					},
				},
			},
			Projection: &turnProjection{
				Deps: ProjectionDeps{
					UpdateMessage: func(context.Context, string, string, api.Message) error {
						committedCalled++
						return nil
					},
				},
			},
		},
	}

	st := &promptLoopTurnState{}
	draft := guidance.ParseCloseoutDraft("Card 1 is verified [cite: bad#1]; cards 2-5 remain pending.", citationmd.Options{})
	history := []api.Message{
		{ID: "a1", Role: api.MessageRoleAssistant, Content: draft.Synthesis},
	}
	out, err := loop.Closeout.handleAcceptedCloseoutReport(
		t.Context(),
		&api.Session{ID: "coord-1", ProjectID: "proj-1"},
		"coord-1",
		"implement_investigate",
		st,
		history,
		history[0],
		guidance.CloseoutRead{Draft: draft},
	)
	testutil.FailErr(t, "handleAcceptedCloseoutReport", err)
	if out.committed || !out.retry {
		t.Fatalf("ineligible draft must retry instead of committing or opening citation repair: out=%+v", out)
	}
	if resumeCalled != 1 {
		t.Fatalf("expected ResumeCloseoutWork to retire repair state once, got %d", resumeCalled)
	}
	if noteRejectCalled != 0 {
		t.Fatalf("citation repair must not be opened on ineligible state, got %d rejects", noteRejectCalled)
	}
	if committedCalled != 0 {
		t.Fatalf("expected no committed report, got %d updates", committedCalled)
	}
	if len(out.history) != 0 {
		t.Fatalf("expected retracted draft removed from history, got %d rows", len(out.history))
	}
}

func TestHandleAcceptedCloseoutReport_GenerationChangeInvalidatesCitationRepairAndPublication(t *testing.T) {
	resumeCalled := 0
	var currentDisp *promptresult.EligibilityDisposition

	loop := &PromptLoop{
		Closeout: &turnCloseout{
			Deps: CloseoutDeps{
				EvaluateCloseoutBlock: func(context.Context, *api.Session, *oar.GuardContext) (*oar.Decision, error) {
					return nil, nil
				},
				CloseoutTrackingDeps: CloseoutTrackingDeps{
					CheckReportEligibility: func(context.Context, *api.Session, []api.Message, string, []string, bool) *promptresult.EligibilityDisposition {
						return currentDisp
					},
					ResumeCloseoutWork: func(context.Context, string) { resumeCalled++ },
				},
			},
			Projection: &turnProjection{},
			Nudges:     &turnNudges{},
		},
	}

	// Repair was opened at WorkerGeneration=10.
	st := &promptLoopTurnState{
		turnCloseoutState: turnCloseoutState{
			closeoutRetry: closeoutRetryState{
				admittedEligibility: &promptresult.EligibilityDisposition{
					Status:           promptresult.EligibilityStatusEligible,
					WorkerGeneration: 10,
					ProgressVersion:  5,
					RunID:            "run-1",
					IntentID:         "intent-1",
				},
			},
		},
	}
	// Late worker result arrives, bumping WorkerGeneration to 11.
	currentDisp = &promptresult.EligibilityDisposition{
		Status:                promptresult.EligibilityStatusBlocked,
		BlockReason:           "unaccounted_results",
		RemedyCode:            "COORDINATOR_HOST_TURN_REQUIRES_WAIT",
		WorkerGeneration:      11,
		ProgressVersion:       5,
		RunID:                 "run-1",
		IntentID:              "intent-1",
		HasUnaccountedResults: true,
	}

	draft := guidance.ParseCloseoutDraft("Repaired final report.", citationmd.Options{})
	history := []api.Message{{ID: "a2", Role: api.MessageRoleAssistant, Content: draft.Synthesis}}
	out, err := loop.Closeout.handleAcceptedCloseoutReport(
		t.Context(),
		&api.Session{ID: "coord-1", ProjectID: "proj-1"},
		"coord-1",
		"implement_investigate",
		st,
		history,
		history[0],
		guidance.CloseoutRead{Draft: draft},
	)
	testutil.FailErr(t, "handleAcceptedCloseoutReport", err)
	if out.committed || !out.retry {
		t.Fatalf("generation bump during citation repair must invalidate and return to work: out=%+v", out)
	}
	if resumeCalled != 1 {
		t.Fatalf("expected obsolete repair directives retired once, got %d", resumeCalled)
	}
	if st.closeoutRetry.admittedEligibility != nil {
		t.Fatal("expected admittedEligibility cleared on invalidation")
	}
}

func TestHandleAcceptedCloseoutReport_FinalPublicationRevalidationCatchesRace(t *testing.T) {
	checks := 0
	resumeCalled := 0
	committed := 0
	loop := &PromptLoop{
		Closeout: &turnCloseout{
			Deps: CloseoutDeps{
				EvaluateCloseoutBlock: func(context.Context, *api.Session, *oar.GuardContext) (*oar.Decision, error) {
					return nil, nil
				},
				CloseoutTrackingDeps: CloseoutTrackingDeps{
					CheckReportEligibility: func(context.Context, *api.Session, []api.Message, string, []string, bool) *promptresult.EligibilityDisposition {
						checks++
						if checks == 1 {
							return &promptresult.EligibilityDisposition{
								Status:           promptresult.EligibilityStatusEligible,
								WorkerGeneration: 20,
								ProgressVersion:  6,
								RunID:            "run-1",
								IntentID:         "intent-1",
							}
						}
						// Late worker result raced publication and bumped WorkerGeneration.
						return &promptresult.EligibilityDisposition{
							Status:                promptresult.EligibilityStatusBlocked,
							BlockReason:           "pending_deliveries",
							RemedyCode:            "COORDINATOR_HOST_TURN_REQUIRES_WAIT",
							WorkerGeneration:      21,
							ProgressVersion:       6,
							RunID:                 "run-1",
							IntentID:              "intent-1",
							HasPendingDeliveries:  true,
						}
					},
					ResumeCloseoutWork: func(context.Context, string) { resumeCalled++ },
				},
			},
			Projection: &turnProjection{
				Deps: ProjectionDeps{
					UpdateMessage: func(context.Context, string, string, api.Message) error {
						committed++
						return nil
					},
				},
			},
			Nudges: &turnNudges{},
		},
	}

	st := &promptLoopTurnState{}
	draft := guidance.ParseCloseoutDraft("All verified.", citationmd.Options{})
	history := []api.Message{{ID: "a3", Role: api.MessageRoleAssistant, Content: draft.Synthesis}}
	out, err := loop.Closeout.handleAcceptedCloseoutReport(
		t.Context(),
		&api.Session{ID: "coord-1", ProjectID: "proj-1"},
		"coord-1",
		"implement_investigate",
		st,
		history,
		history[0],
		guidance.CloseoutRead{Draft: draft},
	)
	testutil.FailErr(t, "handleAcceptedCloseoutReport", err)
	if out.committed || !out.retry || committed != 0 {
		t.Fatalf("race at publication must abort commit and return to work: out=%+v committed=%d", out, committed)
	}
	if checks != 2 || resumeCalled != 1 {
		t.Fatalf("expected 2 eligibility checks and 1 resumeWork, got checks=%d resume=%d", checks, resumeCalled)
	}
}

func TestBuildCloseoutBlocked_CarriesPendingRows(t *testing.T) {
	refusal := guidance.NewRefusal("PROGRESS_OPEN_BEFORE_CLOSEOUT", "open steps").
		WithDetails(map[string]any{
			"pending":      2,
			"pending_rows": []string{"p2", "p3"},
		}, nil)
	refusal.Copy = map[string]string{"message": "Continue unfinished work before answering"}

	var frame inject.CoordinatorTurnFrame
	frame.RunContext.CurrentPhase = "execute"
	blocked := buildCloseoutBlocked(refusal, frame)
	if blocked.Code != "PROGRESS_OPEN_BEFORE_CLOSEOUT" {
		t.Fatalf("Code = %q", blocked.Code)
	}
	if len(blocked.PendingRows) != 2 || blocked.PendingRows[0] != "p2" || blocked.PendingRows[1] != "p3" {
		t.Fatalf("PendingRows = %v, want [p2 p3]", blocked.PendingRows)
	}
	if !strings.Contains(blocked.Notice, "Continue unfinished work") {
		t.Fatalf("Notice = %q", blocked.Notice)
	}
}

func TestHandleAcceptedCloseoutReport_RaceDuringDurablePromotionAbortsCommit(t *testing.T) {
	resumeCalled := 0
	promoted := 0
	gen := int64(30)
	eligible := true

	loop := &PromptLoop{
		Closeout: &turnCloseout{
			Deps: CloseoutDeps{
				EvaluateCloseoutBlock: func(context.Context, *api.Session, *oar.GuardContext) (*oar.Decision, error) {
					return nil, nil
				},
				CloseoutTrackingDeps: CloseoutTrackingDeps{
					CheckReportEligibility: func(context.Context, *api.Session, []api.Message, string, []string, bool) *promptresult.EligibilityDisposition {
						status := promptresult.EligibilityStatusEligible
						reason := ""
						if !eligible {
							status = promptresult.EligibilityStatusBlocked
							reason = "unaccounted_results"
						}
						return &promptresult.EligibilityDisposition{
							Status:                status,
							BlockReason:           reason,
							RemedyCode:            "COORDINATOR_HOST_TURN_REQUIRES_WAIT",
							WorkerGeneration:      gen,
							ProgressVersion:       7,
							RunID:                 "run-1",
							IntentID:              "intent-1",
							HasUnaccountedResults: !eligible,
						}
					},
					ResumeCloseoutWork: func(context.Context, string) { resumeCalled++ },
				},
			},
			Projection: &turnProjection{
				Deps: ProjectionDeps{
					CountDraftVersions: func(context.Context, string, string) (int, error) {
						// Simulate a worker completion racing INSIDE commitGuardedAssistantTurn
						// after the pre-commit check and immediately before durable UpdateMessage.
						gen = 31
						eligible = false
						return 1, nil
					},
					UpdateMessage: func(context.Context, string, string, api.Message) error {
						promoted++
						return nil
					},
				},
				Nudges: &turnNudges{},
			},
			Nudges: &turnNudges{},
		},
	}
	loop.Closeout.Projection.Closeout = loop.Closeout
	loop.Closeout.Projection.Nudges.Projection = loop.Closeout.Projection

	st := &promptLoopTurnState{}
	draft := guidance.ParseCloseoutDraft("All verified.", citationmd.Options{})
	msg := api.Message{
		ID:          "a-race",
		Role:        api.MessageRoleAssistant,
		Content:     draft.Synthesis,
		DraftStatus: api.DraftStatusLive,
	}
	history := []api.Message{msg}
	out, err := loop.Closeout.handleAcceptedCloseoutReport(
		t.Context(),
		&api.Session{ID: "coord-1", ProjectID: "proj-1"},
		"coord-1",
		"implement_investigate",
		st,
		history,
		msg,
		guidance.CloseoutRead{Draft: draft},
	)
	testutil.FailErr(t, "handleAcceptedCloseoutReport", err)
	if out.committed || !out.retry {
		t.Fatalf("race inside commitGuardedAssistantTurn before durable promotion must abort and retry: out=%+v", out)
	}
	if promoted != 0 {
		t.Fatalf("UpdateMessage must NOT durably promote stale report, got %d calls", promoted)
	}
	if resumeCalled != 1 {
		t.Fatalf("expected obsolete repair state retired once, got %d", resumeCalled)
	}
	if st.eligibility == nil || st.eligibility.WorkerGeneration != 31 || st.eligibility.AllowsOrdinaryCompletion() {
		t.Fatalf("expected st.eligibility updated to gen 31 blocked, got %+v", st.eligibility)
	}
}

func TestProcessPromptLoopAssistantTurn_SideReplyPromotesAsDraftWithoutCompletionMeta(t *testing.T) {
	assertCompletionCalled := 0
	var promotedMsgs []api.Message

	projection := &turnProjection{
		Deps: ProjectionDeps{
			UpdateMessage: func(_ context.Context, _ string, _ string, msg api.Message) error {
				promotedMsgs = append(promotedMsgs, msg)
				return nil
			},
		},
	}
	nudges := &turnNudges{Projection: projection}
	projection.Nudges = nudges
	closeout := &turnCloseout{
		Deps: CloseoutDeps{
			AssertCompletion: func(context.Context, *api.Session) error {
				assertCompletionCalled++
				return nil
			},
			CloseoutTrackingDeps: CloseoutTrackingDeps{
				CheckReportEligibility: func(context.Context, *api.Session, []api.Message, string, []string, bool) *promptresult.EligibilityDisposition {
					return &promptresult.EligibilityDisposition{
						Status:               promptresult.EligibilityStatusSideReply,
						WorkerGeneration:     10,
						ProgressVersion:      3,
						RunID:                "run-1",
						IntentID:             "u2",
						PendingProgressCount: 2,
						HasActiveWorkers:     true,
					}
				},
			},
		},
		Projection: projection,
		Nudges:     nudges,
	}
	projection.Closeout = closeout
	loop := &PromptLoop{
		Closeout:   closeout,
		Projection: projection,
		Nudges:     nudges,
		Tools:      &toolInvocations{Closeout: closeout, Projection: projection, Nudges: nudges, Context: &promptContext{}},
		Context:    &promptContext{},
	}

	sess := &api.Session{ID: "coord-1", ProjectID: "proj-1"}
	st := &promptLoopTurnState{
		history: []api.Message{
			{ID: "u1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Run review"},
			{ID: "u2", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "What is the status?"},
		},
	}
	assistantMsg := api.Message{
		ID:          "a-side",
		Role:        api.MessageRoleAssistant,
		Content:     "Worker w1 is still reviewing auth; 2 rows remain.",
		Visibility:  api.MessageVisibilityInternal,
		DraftStatus: api.DraftStatusLive,
	}
	res, err := loop.processPromptLoopAssistantTurn(
		t.Context(), sess, sess.ID, PromptRunInput{}, 0, 10, "implement_investigate", "What is the status?", st, assistantMsg, nil,
	)
	testutil.FailErr(t, "processPromptLoopAssistantTurn", err)
	if !res.breakLoop || res.exit != loopExitCompleted {
		t.Fatalf("side reply turn exit = %+v, want completed", res)
	}
	if assertCompletionCalled != 0 {
		t.Fatalf("side reply must not invoke AssertCompletion, got %d calls", assertCompletionCalled)
	}
	if len(promotedMsgs) != 1 {
		t.Fatalf("expected 1 promoted transcript message, got %d", len(promotedMsgs))
	}
	got := promotedMsgs[0]
	if got.Visibility != api.MessageVisibilityTranscript {
		t.Fatalf("Visibility = %q, want transcript", got.Visibility)
	}
	if got.Kind != api.MessageKindDraft {
		t.Fatalf("Kind = %q, want %q (not completion_report)", got.Kind, api.MessageKindDraft)
	}
	if got.CompletionReport != nil || got.Grounding != nil {
		t.Fatalf("side reply must carry no completion metadata: CompletionReport=%+v Grounding=%+v", got.CompletionReport, got.Grounding)
	}
	if !st.eligibility.IsSideReply() {
		t.Fatalf("expected st.eligibility preserved as side_reply, got %+v", st.eligibility)
	}
}

func TestHandleAcceptedCloseoutReport_WriterStaleVersionAbortsPromotion(t *testing.T) {
	resumeCalled := 0
	var seenGuard store.PromotionVersionGuard
	promoteCalls := 0

	loop := &PromptLoop{
		Closeout: &turnCloseout{
			Deps: CloseoutDeps{
				EvaluateCloseoutBlock: func(context.Context, *api.Session, *oar.GuardContext) (*oar.Decision, error) {
					return nil, nil
				},
				CloseoutTrackingDeps: CloseoutTrackingDeps{
					CheckReportEligibility: func(context.Context, *api.Session, []api.Message, string, []string, bool) *promptresult.EligibilityDisposition {
						return &promptresult.EligibilityDisposition{
							Status:           promptresult.EligibilityStatusEligible,
							WorkerGeneration: 40,
							ProgressVersion:  9,
							RunID:            "run-1",
							IntentID:         "intent-1",
						}
					},
					ResumeCloseoutWork: func(context.Context, string) { resumeCalled++ },
				},
			},
			Projection: &turnProjection{
				Deps: ProjectionDeps{
					PromoteMessageIfCurrent: func(_ context.Context, _ string, _ string, _ api.Message, guard store.PromotionVersionGuard) error {
						promoteCalls++
						seenGuard = guard
						// Simulate a second writer committing a new worker ordinal or
						// required progress row inside the SQLite transaction boundary.
						return store.ErrStalePromotionVersion
					},
				},
				Nudges: &turnNudges{},
			},
			Nudges: &turnNudges{},
		},
	}
	loop.Closeout.Projection.Closeout = loop.Closeout
	loop.Closeout.Projection.Nudges.Projection = loop.Closeout.Projection

	st := &promptLoopTurnState{}
	draft := guidance.ParseCloseoutDraft("All verified.", citationmd.Options{})
	msg := api.Message{
		ID:          "a-writer-race",
		Role:        api.MessageRoleAssistant,
		Content:     draft.Synthesis,
		DraftStatus: api.DraftStatusLive,
	}
	history := []api.Message{msg}
	out, err := loop.Closeout.handleAcceptedCloseoutReport(
		t.Context(),
		&api.Session{ID: "coord-1", ProjectID: "proj-1"},
		"coord-1",
		"implement_investigate",
		st,
		history,
		msg,
		guidance.CloseoutRead{Draft: draft},
	)
	testutil.FailErr(t, "handleAcceptedCloseoutReport", err)
	if out.committed || !out.retry {
		t.Fatalf("stale SQLite writer version must abort publication and retry: out=%+v", out)
	}
	if promoteCalls != 1 || seenGuard.WorkerGeneration != 40 || seenGuard.ProgressVersion != 9 {
		t.Fatalf("PromoteMessageIfCurrent calls=%d guard=%+v, want 1 call with gen=40 progress=9", promoteCalls, seenGuard)
	}
	if resumeCalled != 1 {
		t.Fatalf("expected obsolete repair state retired once, got %d", resumeCalled)
	}
}
