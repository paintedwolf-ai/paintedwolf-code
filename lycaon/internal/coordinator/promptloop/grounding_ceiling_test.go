package promptloop

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/citationmd"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/jsonshape"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func citationBudget(attempt, limit, remaining int) closeoutRetryBudget {
	return closeoutRetryBudget{attempt: attempt, limit: limit, friction: &guidance.GroundingFriction{Remaining: remaining}}
}

func TestCloseoutRetryBudgetFrictionBoundsCitationRetries(t *testing.T) {
	const limit = 25
	const ceiling = 8
	firstExhausted := 0
	for attempt := 1; attempt <= limit+1; attempt++ {
		if citationBudget(attempt, limit, ceiling-attempt).exhausted() {
			firstExhausted = attempt
			break
		}
	}
	if firstExhausted != ceiling {
		t.Fatalf("first exhausted at attempt %d, want the friction ceiling %d", firstExhausted, ceiling)
	}
}

func TestCloseoutRetryBudgetLimitCapsRetries(t *testing.T) {
	const limit = 3
	for attempt := 1; attempt <= limit; attempt++ {
		if citationBudget(attempt, limit, 100).exhausted() {
			t.Fatalf("exhausted at attempt %d, want %d retries allowed", attempt, limit)
		}
	}
	if !citationBudget(limit+1, limit, 100).exhausted() {
		t.Fatalf("not exhausted at attempt %d, want the cap at %d", limit+1, limit)
	}
}

func TestCloseoutRetryBudgetStatesTheBudgetThatApplies(t *testing.T) {
	cases := []struct {
		name   string
		budget closeoutRetryBudget
		max    int
		done   bool
	}{
		{"friction tighter than the limit", citationBudget(2, 25, 2), 3, false},
		{"friction spent", citationBudget(3, 25, 0), 3, true},
		{"limit tighter than friction", citationBudget(2, 3, 50), 3, false},
		{"document limit without friction", closeoutRetryBudget{attempt: 2, limit: 3}, 3, false},
		{"document limit spent", closeoutRetryBudget{attempt: 4, limit: 3}, 4, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.budget.displayMax(); got != tc.max {
				t.Fatalf("displayMax = %d want %d", got, tc.max)
			}
			if got := tc.budget.exhausted(); got != tc.done {
				t.Fatalf("exhausted = %v want %v", got, tc.done)
			}
		})
	}
}

func TestCloseoutRetryBudgetDocumentRepairCarriesTheFence(t *testing.T) {
	budget := closeoutRetryBudget{attempt: 1, limit: 3, documentKick: true, document: `{"findings":[]}`}
	data := budget.hintData(map[string]any{"offender_count": 2}, []jsonshape.Issue{{Name: "headline_note"}})
	if data["retained_document"] != `{"findings":[]}` || data["offender_count"] != 2 {
		t.Fatalf("hint data = %v", data)
	}
	if offending, ok := data["offending_keys"].([]string); !ok || len(offending) != 1 || offending[0] != "headline_note" {
		t.Fatalf("offending_keys = %v", data["offending_keys"])
	}
	if allowed, ok := data["allowed_top_level_keys"].([]string); !ok || len(allowed) == 0 {
		t.Fatalf("allowed_top_level_keys = %v", data["allowed_top_level_keys"])
	}
	if plain := (closeoutRetryBudget{}).hintData(map[string]any{"k": "v"}); len(plain) != 1 {
		t.Fatalf("citation hint data gained fields: %v", plain)
	}
}

func TestCloseoutRetryBudget_WorkflowConfiguredLimit(t *testing.T) {
	loop := NewPromptLoop(PromptLoopDeps{})
	stDefault := &promptLoopTurnState{
		coordinatorFrame: inject.CoordinatorTurnFrame{
			Runtime: inject.WorkflowRuntimeSnapshot{
				ReportDocumentEnabled: true,
			},
		},
	}
	budget := loop.Closeout.closeoutRetryBudget(t.Context(), "sess-1", stDefault, policycode.ReportFenceUnreadable.String(), guidance.CloseoutDraft{})
	if budget.limit != 3 {
		t.Fatalf("expected default limit 3, got %d", budget.limit)
	}

	stConfigured := &promptLoopTurnState{
		coordinatorFrame: inject.CoordinatorTurnFrame{
			Runtime: inject.WorkflowRuntimeSnapshot{
				ReportDocumentEnabled: true,
				CloseoutRetries:       5,
			},
		},
	}
	budget5 := loop.Closeout.closeoutRetryBudget(t.Context(), "sess-1", stConfigured, policycode.ReportFenceUnreadable.String(), guidance.CloseoutDraft{})
	if budget5.limit != 5 {
		t.Fatalf("expected configured limit 5, got %d", budget5.limit)
	}
}

// markdownRead reads a fresh closeout, on a report phase when its fence is the
// document.
func markdownRead(markdown string, reportPhase bool) guidance.CloseoutRead {
	return guidance.ReadCloseoutReport(markdown, guidance.RetainedCloseout{}, reportPhase, citationmd.Options{})
}

// activeRetained is a repair cycle holding markdown as its retained draft.
func activeRetained(markdown string, attempt int, reportPhase bool, forcedBy ...string) guidance.RetainedCloseout {
	retained := guidance.RetainedCloseout{Active: true, Attempt: attempt, ForcedBy: forcedBy}
	retained.Retain(markdownRead(markdown, reportPhase).Draft)
	return retained
}

// AC-CLO-11, AC-CLO-18: exhaustion keeps the retained answer and its document,
// removes unresolved nodes from display, and stays honest about host assembly.
func TestCitationRepairExhaustionKeepsPinnedReport(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	hints := loadCoordinatorTestHintConfig(t)
	const pinned = "The original marker was amber [read#1] [read#999]."
	retained := activeRetained(pinned+"\n\n```json\n"+`{"headline":"Original report","summary":"Historical observation","limits":["Inspection only."]}`+"\n```", 1, true, policycode.InvestHandleNotObserved.String())
	ledger := evidence.AssembleLedger([]evidence.Record{{Handle: "read#1", Kind: "read", Shape: evidence.ShapeFileRegion, Path: "notes.txt", Body: []string{"Release marker: amber"}}})
	var committed api.Message
	var drafts []string
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Closeout: CloseoutDeps{
			HintConfig:           hints,
			RejectFmt:            guidance.NewStaticRejectFormatter(hints),
			CloseoutTrackingDeps: CloseoutTrackingDeps{MaxCloseoutCitationGroundingRetries: 1},
			EvidenceLedger:       closeoutLedgerReader{ledger: ledger},
			CloseoutStallState:   func(context.Context, string) guidance.RetainedCloseout { return retained },
			EvaluateCloseoutBlock: func(_ context.Context, _ *api.Session, gc *oar.GuardContext) (*oar.Decision, error) {
				return &oar.Decision{Code: policycode.InvestHandleNotObserved, Data: gc.RejectData[policycode.InvestHandleNotObserved.String()]}, nil
			},
			AssembleLedgerCloseout: func(_ context.Context, _, surface string, codes []string, draft guidance.CloseoutDraft, retries int) (guidance.CoordinatorCompletionReport, *api.CitationGrounding) {
				return guidance.AssembleRetainedCloseout(evidence.CitationRoots{}, surface, guidance.CloseoutEvidence{Ledger: ledger}, draft, nil, codes[0], retries)
			},
		},
		Projection: ProjectionDeps{
			AppendMessages: func(context.Context, string, ...api.Message) error { return nil },
			AppendDraftVersion: func(_ context.Context, _, _, body, _ string) (int, error) {
				drafts = append(drafts, body)
				return 1, nil
			},
			UpdateMessage: func(_ context.Context, _, _ string, msg api.Message) error {
				if msg.Grounding != nil {
					committed = msg
				}
				return nil
			},
		},
	})
	assistant := api.Message{ID: "slot-1", Role: api.MessageRoleAssistant, Content: "[cite: c2 => read#999]"}
	state := &promptLoopTurnState{coordinatorFrame: testReportFrame(),
		draftSlotID: "slot-1", draftSlotAppended: true, turnCloseoutState: turnCloseoutState{closeoutRetry: closeoutRetryState{attempt: 1}},
		history: []api.Message{{ID: "u1", Role: api.MessageRoleUser, Content: "Inspect the marker"}, assistant}, turnBatchState: turnBatchState{turnTools: []string{"read"}},
	}
	read := guidance.ReadCloseoutReport(assistant.Content, retained, true, citationmd.Options{})
	out, err := loop.Closeout.applyAcceptedCloseoutReport(t.Context(), &api.Session{ID: "s1", WorkspacePath: t.TempDir()}, "s1", "implement_investigate", state, assistant, read)
	testutil.FailErr(t, "finish exhausted citation repair", err)
	if !out.breakLoop || !state.proseFinishDelivered || committed.Content != "The original marker was amber [notes.txt](notes.txt)." {
		t.Fatalf("exhaustion did not preserve the report body: outcome=%+v content=%q", out, committed.Content)
	}
	// AC-CLO-11: the rejected raw draft stays inspectable after exhaustion.
	if len(drafts) == 0 || !strings.Contains(strings.Join(drafts, "\n"), "read#999") {
		t.Fatalf("raw rejected draft not retained: %q", drafts)
	}
	meta := committed.CompletionReport
	if meta == nil || meta.Headline != "Original report" || meta.Summary != "Historical observation" || len(meta.Limits) != 1 || meta.Limits[0] != "Inspection only." {
		t.Fatalf("exhaustion lost report metadata: %+v", meta)
	}
	g := committed.Grounding
	if g == nil || !g.HostAssembled || g.Traced || len(g.CitedEvidence) != 1 || g.CitedEvidence[0].Handle != "read#1" {
		t.Fatalf("exhaustion did not retain exactly the supported citation: %+v", g)
	}
}

func TestCloseoutRetryBudgetKeepsOrdinaryLimitWhenFrictionReadFails(t *testing.T) {
	loop := &turnCloseout{Deps: CloseoutDeps{CloseoutTrackingDeps: CloseoutTrackingDeps{
		RecordGroundingFriction: func(context.Context, string) (guidance.GroundingFriction, error) {
			return guidance.GroundingFriction{}, errors.New("store unavailable")
		},
	}}}
	st := &promptLoopTurnState{}
	budget := loop.closeoutRetryBudget(t.Context(), "sess-1", st, policycode.ReportFenceUnreadable.String(), guidance.CloseoutDraft{})
	if budget.friction != nil {
		t.Fatalf("budget.friction = %+v, want nil when friction read fails", budget.friction)
	}
	if budget.exhausted() {
		t.Fatalf("first attempt exhausted under unreadable friction: attempt=%d last=%d", budget.attempt, budget.lastAttempt())
	}
	if got, want := budget.lastAttempt(), loop.maxCitationGroundingRetries(); got != want {
		t.Fatalf("lastAttempt = %d, want ordinary limit %d", got, want)
	}
}
