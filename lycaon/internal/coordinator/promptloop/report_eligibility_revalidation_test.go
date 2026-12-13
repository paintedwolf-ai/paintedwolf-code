package promptloop

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/citationmd"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/jsonshape"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/promptresult"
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

	ev := evidence.NewLedger()
	loop := &PromptLoop{
		Closeout: &turnCloseout{
			Deps: CloseoutDeps{
				EvidenceLedger: staticCloseoutLedger{ledger: ev},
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
	ev := evidence.NewLedger()
	loop := &PromptLoop{
		Closeout: &turnCloseout{
			Deps: CloseoutDeps{
				EvidenceLedger: staticCloseoutLedger{ledger: ev},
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

	blocked := buildCloseoutBlocked(refusal, inject.CoordinatorTurnFrame{
		RunContext: inject.CoordinatorRunContext{CurrentPhase: "execute"},
	})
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

type staticCloseoutLedger struct {
	ledger evidence.Ledger
}

func (s staticCloseoutLedger) LoadLedger(context.Context, string) (evidence.Ledger, error) {
	return s.ledger, nil
}
