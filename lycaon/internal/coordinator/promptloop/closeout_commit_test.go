package promptloop

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/citationmd"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/jsonshape"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type closeoutLedgerReader struct{ ledger evidence.Ledger }

func (r closeoutLedgerReader) LoadLedger(_ context.Context, _ string) (evidence.Ledger, error) {
	return r.ledger, nil
}

func (closeoutLedgerReader) WorkerLegs(context.Context, string, time.Time) ([]guidance.EvidenceLeg, error) {
	return nil, nil
}

func (closeoutLedgerReader) WatchMatches(context.Context, string, time.Time) ([]string, error) {
	return nil, nil
}

func TestCloseoutCitationsRequiredHostAssemblesImmediately(t *testing.T) {
	for _, tc := range []struct{ surface, code string }{
		{"implement_investigate", policycode.InvestCitationsRequired.String()},
		{"implement_synthesis", policycode.SynthCitationsRequired.String()},
	} {
		t.Run(tc.surface, func(t *testing.T) {
			var committed api.Message
			var kickAppends int
			st := &promptLoopTurnState{coordinatorFrame: testReportFrame(), draftSlotID: "slot-1", draftSlotAppended: true, turnBatchState: turnBatchState{turnTools: []string{"read"}}}
			loop := NewPromptLoopForTest(PromptLoopDeps{
				Closeout: CloseoutDeps{
					HintConfig: loadCoordinatorTestHintConfig(t),
					EvidenceLedger: closeoutLedgerReader{ledger: evidence.Ledger{
						Handles: map[string]evidence.Record{
							"read#1": {
								Handle: "read#1",
								Kind:   "read",
								Path:   "src/a.go",
								Body:   []string{"package main"},
							},
						},
						ByPath:       map[string][]string{"src/a.go": {"read#1"}},
						PathFidelity: map[string]string{"src/a.go": "structured"},
					}},
					AssembleLedgerCloseout: func(_ context.Context, _, _ string, forcedBy []string, drafted guidance.CloseoutDraft, retryCount int) (guidance.CoordinatorCompletionReport, *api.CitationGrounding) {
						if len(forcedBy) != 1 || forcedBy[0] != tc.code {
							t.Fatalf("forcedBy = %v want [%s]", forcedBy, tc.code)
						}
						parsed := drafted.Report()
						if parsed.Synthesis != "no citations here" || parsed.Headline != "Overview" || len(parsed.Limits) != 1 {
							t.Fatalf("drafted = %+v", parsed)
						}
						if retryCount != 0 {
							t.Fatalf("retryCount = %d want 0 (no model bounce)", retryCount)
						}
						return parsed,
							&api.CitationGrounding{
								HostAssembled: true,
								Traced:        false,
								HintCode:      tc.code,
								CitedEvidence: []api.CitationGroundingCitedEvidence{{Handle: "read#1", Path: "src/a.go", Verdict: api.CitationVerdictMatched}},
							}
					},
				},
				Projection: ProjectionDeps{
					UpdateMessage: func(_ context.Context, _, _ string, msg api.Message) error {
						committed = msg
						return nil
					},
					AppendMessages: func(_ context.Context, _ string, msgs ...api.Message) error {
						for _, m := range msgs {
							if m.Role == api.MessageRoleUser {
								kickAppends++
							}
						}
						return nil
					},
				},
			})

			history := []api.Message{
				{ID: "u1", Role: api.MessageRoleUser, Content: "research"},
				{ID: "t1", Role: api.MessageRoleTool, EvidenceHandles: []string{"read#1"}},
				{ID: "slot-1", Role: api.MessageRoleAssistant, Content: "no citations here", Visibility: api.MessageVisibilityInternal},
			}
			read := markdownRead("no citations here\n\n```json\n{\"headline\":\"Overview\",\"limits\":[\"Inspection only.\"]}\n```", true)
			out, err := loop.Closeout.handleAcceptedCloseoutReport(
				context.Background(), &api.Session{ID: "s1", WorkspacePath: t.TempDir()},
				"s1", tc.surface, st, history,
				api.Message{ID: "slot-1", Role: api.MessageRoleAssistant, Content: "no citations here"},
				read,
			)
			testutil.FailErr(t, "handleAcceptedCloseoutReport", err)
			if !out.committed {
				t.Fatal("expected committed=true via host observed-autobind")
			}
			if out.retry || out.exhausted {
				t.Fatalf("expected neither retry nor exhausted, got retry=%v exhausted=%v", out.retry, out.exhausted)
			}
			if kickAppends != 0 {
				t.Fatalf("citation-grounding kick appends = %d want 0", kickAppends)
			}
			if committed.Grounding == nil || !committed.Grounding.HostAssembled {
				t.Fatalf("committed grounding = %+v want host_assembled", committed.Grounding)
			}
			if committed.Grounding.Traced {
				t.Fatal("observed-autobind must stay traced=false")
			}
			if committed.Visibility != api.MessageVisibilityTranscript {
				t.Fatalf("visibility = %q want transcript", committed.Visibility)
			}
			if committed.Kind != api.MessageKindCompletionReport {
				t.Fatalf("kind = %q want completion_report", committed.Kind)
			}
			// Document metadata survives citation repair in an enabled report phase.
			if committed.CompletionReport == nil ||
				committed.CompletionReport.Scope != api.CompletionReportScopeRun {
				t.Fatalf("completion report meta = %+v want run scope", committed.CompletionReport)
			}
			if committed.CompletionReport.Headline != "Overview" || len(committed.CompletionReport.Limits) != 1 {
				t.Fatalf("host attachment lost report metadata: %+v", committed.CompletionReport)
			}
			if st.draftSlotID != "" {
				t.Fatalf("draft slot = %q want closed after assemble", st.draftSlotID)
			}
		})
	}
}

// A retry that rewrites the retained answer is refused on the citation budget, and
// what stays retained is the first answer.
func TestCloseoutCitationRetryKeepsPinnedSynthesis(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	const pinned = "Honest report: tea install failed."
	retained := activeRetained(pinned, 1, false, policycode.InvestHandleNotObserved.String())
	var noted guidance.CloseoutDraft
	var decisionCode policycode.Code
	hints := loadCoordinatorTestHintConfig(t)
	st := &promptLoopTurnState{coordinatorFrame: testReportFrame(), draftSlotID: "slot-1", draftSlotAppended: true, turnBatchState: turnBatchState{turnTools: []string{"read"}}, turnCloseoutState: turnCloseoutState{closeoutRetry: closeoutRetryState{attempt: 1}}}
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Closeout: CloseoutDeps{
			HintConfig: hints,
			RejectFmt:  guidance.NewStaticRejectFormatter(hints),
			EvidenceLedger: closeoutLedgerReader{ledger: evidence.Ledger{
				Handles: map[string]evidence.Record{
					"read#1": {Handle: "read#1", Kind: "read", Path: "src/a.go", Body: []string{"package main"}},
				},
				ByPath:       map[string][]string{"src/a.go": {"read#1"}},
				PathFidelity: map[string]string{"src/a.go": "structured"},
			}},
			CloseoutStallState: func(_ context.Context, _ string) guidance.RetainedCloseout { return retained },
			EvaluateCloseoutBlock: func(_ context.Context, _ *api.Session, gc *oar.GuardContext) (*oar.Decision, error) {
				if gc.Rejection.RejectObservation != "citation_repair_invalid" {
					t.Fatalf("observation = %q", gc.Rejection.RejectObservation)
				}
				decisionCode = policycode.CitationRepairInvalid
				return &oar.Decision{Code: decisionCode, Data: gc.RejectData[decisionCode.String()]}, nil
			}, CloseoutTrackingDeps: CloseoutTrackingDeps{NoteCloseoutGroundingReject: func(_ context.Context, _, _, _ string, draft guidance.CloseoutDraft, _ []jsonshape.Issue) (int, string) {
				noted = draft
				return 2, ""
			}},
		},
		Projection: ProjectionDeps{
			AppendMessages:     func(context.Context, string, ...api.Message) error { return nil },
			AppendDraftVersion: func(context.Context, string, string, string, string) (int, error) { return 1, nil },
			UpdateMessage:      func(_ context.Context, _, _ string, _ api.Message) error { return nil },
		},
	})
	const rewrite = "Invented REST CLI success story"
	history := []api.Message{
		{ID: "u1", Role: api.MessageRoleUser, Content: "research"},
		{ID: "slot-1", Role: api.MessageRoleAssistant, Content: rewrite, Visibility: api.MessageVisibilityInternal},
	}
	out, err := loop.Closeout.handleAcceptedCloseoutReport(
		context.Background(), &api.Session{ID: "s1", WorkspacePath: t.TempDir()},
		"s1", "implement_investigate", st, history,
		api.Message{ID: "slot-1", Role: api.MessageRoleAssistant, Content: rewrite},
		guidance.ReadCloseoutReport(rewrite, retained, false, citationmd.Options{}, nil),
	)
	testutil.FailErr(t, "handleAcceptedCloseoutReport", err)
	if out.committed || !out.retry || decisionCode.IsZero() {
		t.Fatalf("outcome = %+v", out)
	}
	if noted.Synthesis != pinned || out.drafted.Synthesis != pinned {
		t.Fatalf("retained = %q / %q want pinned %q", noted.Synthesis, out.drafted.Synthesis, pinned)
	}
	if st.closeoutRetry.attempt != 2 || st.closeoutRetry.documentAttempt != 0 {
		t.Fatalf("a refused repair spends the citation budget: %+v", st.closeoutRetry)
	}
}

func TestCloseoutMalformedRepairDirectiveRefusesWithoutImmediateStuck(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	const pinned = "The timeout moved [read#9:42] to the caller."
	const malformed = "[cite: c1 => read#1:1 extra words]"
	retained := activeRetained(pinned, 1, false, policycode.InvestHandleNotObserved.String())
	priorKey := guidance.GroundingOffenderKey(policycode.InvestHandleNotObserved.String(), guidance.OffenderHintData([]string{"read#9:42"}))
	hints := loadCoordinatorTestHintConfig(t)
	var observations []string
	st := &promptLoopTurnState{
		coordinatorFrame:  testReportFrame(),
		draftSlotID:       "slot-1",
		draftSlotAppended: true,
		turnBatchState:    turnBatchState{turnTools: []string{"read"}},
		turnCloseoutState: turnCloseoutState{closeoutRetry: closeoutRetryState{attempt: 1, prevKey: priorKey}},
	}
	attempts := 1
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Closeout: CloseoutDeps{
			HintConfig: hints,
			RejectFmt:  guidance.NewStaticRejectFormatter(hints),
			EvidenceLedger: closeoutLedgerReader{ledger: evidence.Ledger{
				Handles: map[string]evidence.Record{
					"read#1": {Handle: "read#1", Kind: "read", Path: "src/a.go", Body: []string{"package main"}},
				},
				ByPath:       map[string][]string{"src/a.go": {"read#1"}},
				PathFidelity: map[string]string{"src/a.go": "structured"},
			}},
			CloseoutStallState: func(_ context.Context, _ string) guidance.RetainedCloseout { return retained },
			EvaluateCloseoutBlock: func(_ context.Context, _ *api.Session, gc *oar.GuardContext) (*oar.Decision, error) {
				observations = append(observations, gc.Rejection.RejectObservation)
				if gc.Rejection.RejectObservation != "citation_repair_invalid" {
					t.Fatalf("observation = %q, want citation_repair_invalid", gc.Rejection.RejectObservation)
				}
				return &oar.Decision{Code: policycode.CitationRepairInvalid, Data: gc.RejectData[policycode.CitationRepairInvalid.String()]}, nil
			},
			CloseoutTrackingDeps: CloseoutTrackingDeps{NoteCloseoutGroundingReject: func(_ context.Context, _, _, _ string, draft guidance.CloseoutDraft, _ []jsonshape.Issue) (int, string) {
				if draft.Synthesis != pinned {
					t.Fatalf("retained draft changed to %q, want %q", draft.Synthesis, pinned)
				}
				attempts++
				return attempts, ""
			}},
		},
		Projection: ProjectionDeps{
			AppendMessages:     func(context.Context, string, ...api.Message) error { return nil },
			AppendDraftVersion: func(context.Context, string, string, string, string) (int, error) { return 1, nil },
			UpdateMessage:      func(_ context.Context, _, _ string, _ api.Message) error { return nil },
		},
	})
	history := []api.Message{
		{ID: "u1", Role: api.MessageRoleUser, Content: "research"},
		{ID: "slot-1", Role: api.MessageRoleAssistant, Content: malformed, Visibility: api.MessageVisibilityInternal},
	}

	// First malformed repair gets typed CITATION_REPAIR_INVALID feedback and retries.
	first, err := loop.Closeout.handleAcceptedCloseoutReport(
		context.Background(), &api.Session{ID: "s1", WorkspacePath: t.TempDir()},
		"s1", "implement_investigate", st, history,
		api.Message{ID: "slot-1", Role: api.MessageRoleAssistant, Content: malformed},
		guidance.ReadCloseoutReport(malformed, retained, false, citationmd.Options{}, nil),
	)
	testutil.FailErr(t, "first malformed repair", err)
	if first.committed || !first.retry || first.exhausted {
		t.Fatalf("first outcome = %+v, want retry=true exhausted=false", first)
	}
	if len(first.history) == 0 {
		t.Fatal("expected refusal nudge appended to history")
	}
	nudge := first.history[len(first.history)-1].Content
	if !strings.Contains(nudge, malformed) || !strings.Contains(nudge, string(guidance.RepairMalformed)) {
		t.Fatalf("expected typed refusal nudge naming %q and %q, got %q", malformed, guidance.RepairMalformed, nudge)
	}

	// Repeating the exact same malformed repair after receiving that feedback trips stuck detection.
	second, err := loop.Closeout.handleAcceptedCloseoutReport(
		context.Background(), &api.Session{ID: "s1", WorkspacePath: t.TempDir()},
		"s1", "implement_investigate", st, history,
		api.Message{ID: "slot-1", Role: api.MessageRoleAssistant, Content: malformed},
		guidance.ReadCloseoutReport(malformed, retained, false, citationmd.Options{}, nil),
	)
	testutil.FailErr(t, "repeated malformed repair", err)
	if second.committed || second.retry || !second.exhausted {
		t.Fatalf("second outcome = %+v, want retry=false exhausted=true", second)
	}
	if len(observations) != 2 {
		t.Fatalf("observations = %v", observations)
	}
}

func TestCloseoutCitationRepairPreservesReportOnCommit(t *testing.T) {
	for _, removeAll := range []bool{false, true} {
		name := "repaired"
		if removeAll {
			name = "references removed"
		}
		t.Run(name, func(t *testing.T) {
			retained := activeRetained("The merge failed [missing#1].\n\n```json\n"+`{"headline":"Conflicts remain","summary":"Repair is needed.","limits":["No commit created."]}`+"\n```", 1, true, policycode.InvestHandleNotObserved.String())
			ledger := evidence.AssembleLedger([]evidence.Record{{Handle: "command#1", Kind: "command", Shape: evidence.ShapeCommand, Body: []string{"merge conflict"}}})
			var committed api.Message
			var assembled bool
			loop := NewPromptLoopForTest(PromptLoopDeps{
				Closeout: CloseoutDeps{
					HintConfig:     loadCoordinatorTestHintConfig(t),
					EvidenceLedger: closeoutLedgerReader{ledger: ledger},
					CloseoutStallState: func(context.Context, string) guidance.RetainedCloseout {
						return retained
					},
					AssembleLedgerCloseout: func(_ context.Context, _, surface string, codes []string, draft guidance.CloseoutDraft, retries int) (guidance.CoordinatorCompletionReport, *api.CitationGrounding) {
						assembled = true
						return guidance.AssembleRetainedCloseout(evidence.CitationRoots{}, surface, guidance.CloseoutEvidence{Ledger: ledger}, draft, nil, codes[0], retries)
					},
					EvaluateCloseoutBlock: func(context.Context, *api.Session, *oar.GuardContext) (*oar.Decision, error) { return nil, nil },
				},
				Projection: ProjectionDeps{
					UpdateMessage: func(_ context.Context, _, _ string, msg api.Message) error {
						committed = msg
						return nil
					},
				},
			})
			cleared, answered := 0, 0
			loop.Closeout.Deps.ClearCloseoutStall = func(context.Context, string) { cleared++ }
			loop.Closeout.Deps.AnswerCommitted = func(string) { answered++ }
			raw := "[cite: c1 => command#1]"
			if removeAll {
				raw = "The merge failed."
			}
			st := &promptLoopTurnState{coordinatorFrame: testReportFrame(), draftSlotID: "slot-1", draftSlotAppended: true, turnBatchState: turnBatchState{turnTools: []string{"command"}}, turnCloseoutState: turnCloseoutState{closeoutRetry: closeoutRetryState{attempt: 1}}}
			out, err := loop.Closeout.handleAcceptedCloseoutReport(t.Context(), &api.Session{ID: "s1", WorkspacePath: t.TempDir()}, "s1", "implement_investigate", st,
				[]api.Message{{ID: "u1", Role: api.MessageRoleUser, Content: "merge"}, {ID: "t1", Role: api.MessageRoleTool, EvidenceHandles: []string{"command#1"}}, {ID: "slot-1", Role: api.MessageRoleAssistant}},
				api.Message{ID: "slot-1", Role: api.MessageRoleAssistant}, guidance.ReadCloseoutReport(raw, retained, true, citationmd.Options{}, nil))
			testutil.FailErr(t, "commit citation repair", err)
			if !out.committed || assembled != removeAll {
				t.Fatalf("commit=%v assembled=%v", out.committed, assembled)
			}
			if answered != 1 {
				t.Fatalf("the committed answer was noted %d times, want 1", answered)
			}
			if cleared != 1 || st.closeoutRetry.attempt != 0 || st.closeoutRetry.prevKey != "" || len(st.closeoutRetry.codes) != 0 {
				t.Fatalf("accepted report retained retry state: clears=%d state=%+v", cleared, st.closeoutRetry)
			}
			if committed.Content != "The merge failed." || committed.CompletionReport == nil || committed.CompletionReport.Headline != "Conflicts remain" || committed.CompletionReport.Summary != "Repair is needed." || len(committed.CompletionReport.Limits) != 1 {
				t.Fatalf("report changed during citation repair: %+v", committed)
			}
			if committed.Grounding == nil || committed.Grounding.Traced == removeAll {
				t.Fatalf("repair grounding=%+v", committed.Grounding)
			}
		})
	}
}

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
					CheckReportEligibility: func(context.Context, *api.Session, []api.Message, string, []string) *promptresult.EligibilityDisposition {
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
					CheckReportEligibility: func(context.Context, *api.Session, []api.Message, string, []string) *promptresult.EligibilityDisposition {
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
					CheckReportEligibility: func(context.Context, *api.Session, []api.Message, string, []string) *promptresult.EligibilityDisposition {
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
							Status:               promptresult.EligibilityStatusBlocked,
							BlockReason:          "pending_deliveries",
							RemedyCode:           "COORDINATOR_HOST_TURN_REQUIRES_WAIT",
							WorkerGeneration:     21,
							ProgressVersion:      6,
							RunID:                "run-1",
							IntentID:             "intent-1",
							HasPendingDeliveries: true,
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
	refusal := guidance.NewRefusal(policycode.ProgressOpenBeforeCloseout, "open steps").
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
					CheckReportEligibility: func(context.Context, *api.Session, []api.Message, string, []string) *promptresult.EligibilityDisposition {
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
			AssertCompletion: func(context.Context, *api.Session, promptresult.CompletionBarrierMode) error {
				assertCompletionCalled++
				return nil
			},
			CloseoutTrackingDeps: CloseoutTrackingDeps{
				CheckReportEligibility: func(context.Context, *api.Session, []api.Message, string, []string) *promptresult.EligibilityDisposition {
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
					CheckReportEligibility: func(context.Context, *api.Session, []api.Message, string, []string) *promptresult.EligibilityDisposition {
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

func newBlockedReportLoop(
	check func() *promptresult.EligibilityDisposition,
	assertCompletion func(context.Context, *api.Session, promptresult.CompletionBarrierMode) error,
	promoteCalls *int,
	resumeCalled *int,
) *PromptLoop {
	return NewPromptLoopForTest(PromptLoopDeps{
		Closeout: CloseoutDeps{
			AssertCompletion: assertCompletion,
			CloseoutTrackingDeps: CloseoutTrackingDeps{
				CheckReportEligibility: func(context.Context, *api.Session, []api.Message, string, []string) *promptresult.EligibilityDisposition {
					return check()
				},
				ResumeCloseoutWork: func(context.Context, string) { *resumeCalled++ },
			},
		},
		Projection: ProjectionDeps{
			PromoteMessageIfCurrent: func(_ context.Context, _ string, _ string, _ api.Message, _ store.PromotionVersionGuard) error {
				*promoteCalls++
				return nil
			},
		},
		Tools: ToolsDeps{
			PolicyCode: stockPolicyCode,
		},
	})
}

func blockedReportDisposition() *promptresult.EligibilityDisposition {
	return &promptresult.EligibilityDisposition{
		Status:               promptresult.EligibilityStatusBlockedReport,
		BlockReason:          "open_progress",
		RemedyCode:           "PROGRESS_OPEN_BEFORE_CLOSEOUT",
		WorkerGeneration:     5,
		ProgressVersion:      2,
		PendingProgressCount: 1,
		PendingRows:          []string{"p2"},
		SubstantiveKey:       "blocked_report:p2",
	}
}

func TestHandleAcceptedCloseoutReport_BlockedReportValidationAndPromotionDrift(t *testing.T) {
	t.Run("blocked disposition rejects closeout even with literal verify text", func(t *testing.T) {
		promoteCalls, resumeCalled := 0, 0
		blocked := func() *promptresult.EligibilityDisposition {
			d := blockedReportDisposition()
			d.Status = promptresult.EligibilityStatusBlocked
			return d
		}
		loop := newBlockedReportLoop(blocked, nil, &promoteCalls, &resumeCalled)
		var archivedCode string
		drafts := &inPlaceStore{}
		loop.Projection.Deps.AppendDraftVersion = func(_ context.Context, _, _, _, code string) (int, error) {
			archivedCode = code
			return 1, nil
		}
		loop.Projection.Deps.UpdateMessage = drafts.Update
		draft := guidance.ParseCloseoutDraft("Gate failed with exit 255.", citationmd.Options{})
		msg := api.Message{ID: "a-1", Role: api.MessageRoleAssistant, Content: draft.Synthesis, DraftStatus: api.DraftStatusLive}
		drafts.Append(msg)
		out, err := loop.Closeout.handleAcceptedCloseoutReport(
			t.Context(), &api.Session{ID: "coord-1", ProjectID: "proj-1"}, "coord-1", "implement_investigate",
			&promptLoopTurnState{}, []api.Message{msg}, msg, guidance.CloseoutRead{Draft: draft},
		)
		testutil.FailErr(t, "handleAcceptedCloseoutReport", err)
		if out.committed || !out.retry || promoteCalls != 0 || resumeCalled != 1 {
			t.Fatalf("blocked disposition must not commit: out=%+v promoteCalls=%d", out, promoteCalls)
		}
		if archivedCode != policycode.ProgressOpenBeforeCloseout.String() {
			t.Fatalf("archived remedy code = %q, want %q", archivedCode, policycode.ProgressOpenBeforeCloseout)
		}
	})

	t.Run("valid blocked draft invokes barrier in blocked-report mode and commits", func(t *testing.T) {
		promoteCalls, resumeCalled, barrierCalls := 0, 0, 0
		var sawMode promptresult.CompletionBarrierMode
		loop := newBlockedReportLoop(blockedReportDisposition, func(_ context.Context, _ *api.Session, mode promptresult.CompletionBarrierMode) error {
			barrierCalls++
			sawMode = mode
			return nil
		}, &promoteCalls, &resumeCalled)
		draft := guidance.ParseCloseoutDraft("Gate failed with exit 255.", citationmd.Options{})
		msg := api.Message{ID: "a-2", Role: api.MessageRoleAssistant, Content: draft.Synthesis, DraftStatus: api.DraftStatusLive}
		out, err := loop.Closeout.handleAcceptedCloseoutReport(
			t.Context(), &api.Session{ID: "coord-1", ProjectID: "proj-1"}, "coord-1", "implement_investigate",
			&promptLoopTurnState{}, []api.Message{msg}, msg, guidance.CloseoutRead{Draft: draft},
		)
		testutil.FailErr(t, "handleAcceptedCloseoutReport", err)
		if !out.committed || promoteCalls != 1 || barrierCalls != 1 || sawMode != promptresult.CompletionBarrierBlockedReport {
			t.Fatalf("valid blocked draft must pass through barrier in blocked-report mode: out=%+v promoteCalls=%d barrierCalls=%d mode=%v", out, promoteCalls, barrierCalls, sawMode)
		}
	})

	t.Run("independent gate in barrier beats valid blocked draft", func(t *testing.T) {
		promoteCalls, resumeCalled, barrierCalls := 0, 0, 0
		gateRefusal := guidance.NewRefusal(policycode.WorkflowGatesOpenBeforeCloseout, "open gate").WithCause(guidance.ErrCloseoutStopped)
		loop := newBlockedReportLoop(blockedReportDisposition, func(_ context.Context, _ *api.Session, mode promptresult.CompletionBarrierMode) error {
			barrierCalls++
			if mode != promptresult.CompletionBarrierBlockedReport {
				t.Fatalf("barrier mode = %v, want CompletionBarrierBlockedReport", mode)
			}
			return gateRefusal
		}, &promoteCalls, &resumeCalled)
		var archivedCode string
		drafts := &inPlaceStore{}
		loop.Projection.Deps.AppendDraftVersion = func(_ context.Context, _, _, _, code string) (int, error) {
			archivedCode = code
			return 1, nil
		}
		loop.Projection.Deps.UpdateMessage = drafts.Update
		draft := guidance.ParseCloseoutDraft("Gate failed with exit 255.", citationmd.Options{})
		msg := api.Message{ID: "a-gate", Role: api.MessageRoleAssistant, Content: draft.Synthesis, DraftStatus: api.DraftStatusLive}
		drafts.Append(msg)
		out, err := loop.Closeout.handleAcceptedCloseoutReport(
			t.Context(), &api.Session{ID: "coord-1", ProjectID: "proj-1"}, "coord-1", "implement_investigate",
			&promptLoopTurnState{}, []api.Message{msg}, msg, guidance.CloseoutRead{Draft: draft},
		)
		retracted := drafts.Find(msg.ID)
		if archivedCode != gateRefusal.Code().String() || retracted.Visibility != api.MessageVisibilityInternal || retracted.DraftStatus != api.DraftStatusRejected {
			t.Fatalf("retracted draft = %+v, archive code = %q", retracted, archivedCode)
		}
		reject, ok := guidance.RefusalFromError(err)
		if !ok || reject.Code() != policycode.WorkflowGatesOpenBeforeCloseout || out.committed || promoteCalls != 0 || barrierCalls != 1 {
			t.Fatalf("independent barrier gate must block valid blocked report: err=%v out=%+v promoteCalls=%d barrierCalls=%d", err, out, promoteCalls, barrierCalls)
		}
	})

	t.Run("stale drift at promotion aborts", func(t *testing.T) {
		gateChecked := false
		promoteCalls, resumeCalled := 0, 0
		loop := newBlockedReportLoop(func() *promptresult.EligibilityDisposition {
			if !gateChecked {
				return blockedReportDisposition()
			}
			return &promptresult.EligibilityDisposition{
				Status:               promptresult.EligibilityStatusBlocked,
				BlockReason:          "open_progress",
				RemedyCode:           "PROGRESS_OPEN_BEFORE_CLOSEOUT",
				WorkerGeneration:     5,
				ProgressVersion:      2,
				PendingProgressCount: 1,
				PendingRows:          []string{"p2"},
				SubstantiveKey:       "blocked:p2",
			}
		}, func(context.Context, *api.Session, promptresult.CompletionBarrierMode) error {
			gateChecked = true
			return nil
		}, &promoteCalls, &resumeCalled)
		var archivedCode string
		drafts := &inPlaceStore{}
		loop.Projection.Deps.AppendDraftVersion = func(_ context.Context, _, _, _, code string) (int, error) {
			archivedCode = code
			return 1, nil
		}
		loop.Projection.Deps.UpdateMessage = drafts.Update
		draft := guidance.ParseCloseoutDraft("Gate failed with exit 255.", citationmd.Options{})
		msg := api.Message{ID: "a-3", Role: api.MessageRoleAssistant, Content: draft.Synthesis, DraftStatus: api.DraftStatusLive}
		drafts.Append(msg)
		out, err := loop.Closeout.handleAcceptedCloseoutReport(
			t.Context(), &api.Session{ID: "coord-1", ProjectID: "proj-1"}, "coord-1", "implement_investigate",
			&promptLoopTurnState{}, []api.Message{msg}, msg, guidance.CloseoutRead{Draft: draft},
		)
		testutil.FailErr(t, "handleAcceptedCloseoutReport", err)
		if out.committed || !out.retry || promoteCalls != 0 || resumeCalled != 1 {
			t.Fatalf("blocked_report drift to blocked at promotion must abort: out=%+v promoteCalls=%d barrier=%v", out, promoteCalls, gateChecked)
		}
		if archivedCode != policycode.ProgressOpenBeforeCloseout.String() {
			t.Fatalf("stale drift archived remedy code = %q, want %q", archivedCode, policycode.ProgressOpenBeforeCloseout)
		}
	})
}
