package recall_test

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/actioncard"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/transcript"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/search"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// A2: Restored historical citation grounding from saved delivered windows
// (including separated hits) and released native summarize anchors, exercised
// through SQL evidence reload, EvaluateCloseoutCitations, recall, compaction,
// provider projection, and Den action card rendering.
func TestHistoricalOrientationCitationsGroundRecallCompactAndRender(t *testing.T) {
	f := newFixture(t)
	st := store.NewSQL(f.db)
	st.SetDataDir(f.dataDir)
	roots := evidence.CitationRoots{ProjectDir: t.TempDir()}

	// 1. Released native summarize anchor payload with two separated hits
	// (lines 4 and 12 in audit.go) plus pack substance windows.
	nativePayload, err := json.Marshal(map[string]any{
		"task": "explain Alpha",
		"anchors": []map[string]any{
			{"handle": "summarize#1", "path": "audit.go", "line": 4, "excerpt": "func Alpha(n int) int {"},
			{"handle": "summarize#2", "path": "audit.go", "line": 12, "excerpt": "return Alpha(1)"},
		},
		"pack": map[string]any{
			"substance": []map[string]any{
				{"handle": "summarize#1", "path": "audit.go", "start_line": 4, "end_line": 5, "body": "4|func Alpha(n int) int {\n5|\treturn n + 1"},
				{"handle": "summarize#2", "path": "audit.go", "start_line": 11, "end_line": 13, "body": "11|func Gamma() int {\n12|\treturn Alpha(1)\n13|}"},
			},
		},
	})
	testutil.FailErr(t, "marshal native summarize", err)
	patchedNative := "[summarize#3]\n" + string(nativePayload)

	// The records the release stored for those anchors: the excerpt, then the
	// window around it, with the line each text was delivered at.
	anchorRecords := []evidence.Record{
		{
			Handle: "summarize#1", Kind: "summarize", Shape: evidence.ShapeFileRegion, SourceTool: "summarize",
			Path: "audit.go", LineRanges: []evidence.LineRange{{Start: 4, End: 5}},
			Body:     []string{"func Alpha(n int) int {", "func Alpha(n int) int {", "return n + 1"},
			Fidelity: evidence.FidelityStructured,
		},
		{
			Handle: "summarize#2", Kind: "summarize", Shape: evidence.ShapeFileRegion, SourceTool: "summarize",
			Path: "audit.go", LineRanges: []evidence.LineRange{{Start: 11, End: 13}},
			Body:     []string{"return Alpha(1)", "func Gamma() int {", "return Alpha(1)", "}"},
			Fidelity: evidence.FidelityStructured,
		},
	}

	// Persist released anchors, separated delivered windows, and a survey_repo record.
	storedLines := func(rec *evidence.Record, lines map[int]string) {
		evidence.ApplyRecordAux(rec, evidence.RecordAux{GrepLines: map[string]map[int]string{"audit.go": lines}})
	}
	storedLines(&anchorRecords[0], map[int]string{4: "func Alpha(n int) int {", 5: "return n + 1"})
	storedLines(&anchorRecords[1], map[int]string{11: "func Gamma() int {", 12: "return Alpha(1)", 13: "}"})
	for _, rec := range anchorRecords {
		testutil.FailErr(t, "store anchor "+rec.Handle, st.Evidence.UpsertEvidenceRecord(t.Context(), coordinatorSession, rec))
	}
	window1 := evidence.Record{
		Handle:     "read#1",
		Kind:       "read",
		Shape:      evidence.ShapeFileRegion,
		SourceTool: "summarize",
		Path:       "audit.go",
		LineRanges: []evidence.LineRange{{Start: 4, End: 5}},
		Body:       []string{"func Alpha(n int) int {", "return n + 1"},
		Fidelity:   evidence.FidelityStructured,
	}
	window2 := evidence.Record{
		Handle:     "read#2",
		Kind:       "read",
		Shape:      evidence.ShapeFileRegion,
		SourceTool: "summarize",
		Path:       "audit.go",
		LineRanges: []evidence.LineRange{{Start: 11, End: 13}},
		Body:       []string{"func Gamma() int {", "return Alpha(1)", "}"},
		Fidelity:   evidence.FidelityStructured,
	}
	surveyRec := evidence.Record{
		Handle:     "survey#1",
		Kind:       "survey",
		Shape:      evidence.ShapeFileRegion,
		SourceTool: "survey_repo",
		Survey:     true,
		Path:       "internal/auth",
		Body:       []string{"internal/auth layout"},
		Fidelity:   evidence.FidelityStructured,
	}
	for _, rec := range []evidence.Record{window1, window2, surveyRec} {
		testutil.FailErr(t, "store record "+rec.Handle, st.Evidence.UpsertEvidenceRecord(t.Context(), coordinatorSession, rec))
	}

	// Reload from SQL and verify actual closeout citation grounding for:
	// - both separated delivered windows (lines 4 and 12)
	// - released native summarize#1 / summarize#2 anchors
	ledger, err := st.Evidence.LoadLedger(t.Context(), coordinatorSession)
	testutil.FailErr(t, "load ledger", err)
	closeoutEv := guidance.CloseoutEvidence{Ledger: ledger}

	grounded := guidance.EvaluateCloseoutCitations(roots, "implement_investigate", guidance.CoordinatorCompletionReport{
		Synthesis: "Alpha adds one and Gamma calls Alpha.",
		CitedEvidence: []guidance.CoordinatorCitedEvidence{
			{Path: "audit.go", Line: 4, Excerpt: "func Alpha(n int) int {"},
			{Path: "audit.go", Line: 12, Excerpt: "return Alpha(1)"},
			{Evidence: "summarize#1", Line: 4, Excerpt: "func Alpha(n int) int {"},
			{Evidence: "summarize#2", Line: 12, Excerpt: "return Alpha(1)"},
		},
	}, closeoutEv)
	if grounded.Code != "" {
		t.Fatalf("restored historical citations failed grounding: code=%q offenders=%v", grounded.Code, grounded.Offenders)
	}

	// An unrecorded line must still fail grounding.
	ungrounded := guidance.EvaluateCloseoutCitations(roots, "implement_investigate", guidance.CoordinatorCompletionReport{
		Synthesis: "Invented line.",
		CitedEvidence: []guidance.CoordinatorCitedEvidence{
			{Path: "audit.go", Line: 99, Excerpt: "func Missing() {}"},
		},
	}, closeoutEv)
	if ungrounded.Code == "" {
		t.Fatal("unrecorded line unexpectedly grounded")
	}

	// 2. Seed persisted command-backed summarize and survey_repo messages into recall.
	summarizeMsg, surveyMsg := buildHistoricalOrientationMessages(patchedNative)
	f.seed(t, search.ProjectToolMessage(projectID, coordinatorSession, summarizeMsg, "summarize")...)
	f.seed(t, search.ProjectToolMessage(projectID, coordinatorSession, surveyMsg, "survey_repo")...)

	// Recall by historical handle and tool identity.
	recalledAnchor := f.answer(t, coordinator(), "handle:summarize#2", recall.WidenDefault)
	if recalledAnchor.Resolution != recall.ResolutionMatched || len(recalledAnchor.Hits) != 1 || recalledAnchor.Hits[0].Handle != "summarize#2" {
		t.Fatalf("recall handle:summarize#2 = %+v", recalledAnchor)
	}
	if !reflect.DeepEqual(recalledAnchor.Hits[0].Body, anchorRecords[1].Body) {
		t.Fatalf("recalled anchor body = %v, want %v", recalledAnchor.Hits[0].Body, anchorRecords[1].Body)
	}
	recalledSurvey := f.answer(t, coordinator(), "handle:survey#1", recall.WidenDefault)
	if recalledSurvey.Resolution != recall.ResolutionMatched || len(recalledSurvey.Hits) != 1 || recalledSurvey.Hits[0].Tool != "survey_repo" {
		t.Fatalf("recall handle:survey#1 = %+v", recalledSurvey)
	}

	// Compaction, provider projection, and Den action cards preserve receipts, handles, and subjects.
	for _, tc := range []struct {
		msg         api.Message
		wantSubject string
	}{
		{summarizeMsg, "summarize --path audit.go --focus 'explain Alpha'"},
		{surveyMsg, "repo-map --path internal/auth --bundle layout_overview"},
	} {
		ctxMsg := compaction.ContextMessageFromAPI(tc.msg)
		roundTripped := compaction.ContextMessageToAPI(ctxMsg)
		if roundTripped.ToolResult == nil || roundTripped.ToolResult.Invocation == nil || roundTripped.ToolResult.CommandProgram == nil {
			t.Fatalf("compaction dropped receipts for %s: %+v", tc.msg.ToolResult.Tool, roundTripped.ToolResult)
		}
		if roundTripped.ToolResult.Invocation.Tool != tc.msg.ToolResult.Tool {
			t.Fatalf("compaction altered tool identity: got %q want %q", roundTripped.ToolResult.Invocation.Tool, tc.msg.ToolResult.Tool)
		}
		projected := transcript.Project([]api.Message{tc.msg})
		if len(projected) == 0 || !strings.Contains(projected[len(projected)-1].Content, tc.msg.Content) {
			t.Fatalf("provider projection dropped content for %s", tc.msg.ToolResult.Tool)
		}
		card := actioncard.ForActivity(*tc.msg.ToolResult.CommandProgram, tc.msg.ToolResult.CommandProgram.Activities[0], *tc.msg.ToolResult, nil)
		if card.Ran.Text != tc.wantSubject {
			t.Fatalf("Den card Ran.Text = %q, want %q", card.Ran.Text, tc.wantSubject)
		}
	}
}

func buildHistoricalOrientationMessages(patchedNative string) (api.Message, api.Message) {
	status := 0
	summarizeMsg := api.Message{
		ID:              "hist-summarize-1",
		Role:            api.MessageRoleTool,
		Origin:          api.MessageOriginTool,
		Authority:       api.ContentAuthorityNone,
		TrustTier:       api.ContentTrustTierUntrusted,
		Content:         patchedNative,
		EvidenceHandles: []string{"summarize#3", "summarize#1", "summarize#2"},
		CreatedAt:       time.Now().UTC(),
		ToolResult: &api.ToolResult{
			Tool:       "summarize",
			ToolCallID: "call-hist-sum",
			ToolArgs:   map[string]any{"path": "audit.go", "task": "explain Alpha"},
			Content:    patchedNative,
			Outcome:    api.ToolResultOutcomeCompleted,
			Invocation: &api.InvocationReceipt{
				ID:         "inv-hist-sum",
				Tool:       "summarize",
				ToolCallID: "call-hist-sum",
				Invoked:    true,
			},
			CommandProgram: &api.CommandProgramReceipt{
				ID:              "prog-hist-sum",
				ParentReceiptID: "inv-hist-sum",
				State:           "completed",
				StatusCode:      &status,
				Activities: []api.CommandActivity{{
					ID:           "act-sum",
					State:        "completed",
					StatusCode:   &status,
					ExecutionIDs: []string{"exec-sum"},
				}},
			},
		},
	}
	surveyMsg := api.Message{
		ID:              "hist-survey-1",
		Role:            api.MessageRoleTool,
		Origin:          api.MessageOriginTool,
		Authority:       api.ContentAuthorityNone,
		TrustTier:       api.ContentTrustTierUntrusted,
		Content:         `[survey#1]` + "\n" + `{"bundle":"layout_overview","digest":"internal/auth layout"}`,
		EvidenceHandles: []string{"survey#1"},
		CreatedAt:       time.Now().UTC(),
		ToolResult: &api.ToolResult{
			Tool:       "survey_repo",
			ToolCallID: "call-hist-survey",
			ToolArgs:   map[string]any{"path": "internal/auth", "bundle": "layout_overview"},
			Content:    `[survey#1]` + "\n" + `{"bundle":"layout_overview","digest":"internal/auth layout"}`,
			Outcome:    api.ToolResultOutcomeCompleted,
			Invocation: &api.InvocationReceipt{
				ID:         "inv-hist-survey",
				Tool:       "survey_repo",
				ToolCallID: "call-hist-survey",
				Invoked:    true,
			},
			CommandProgram: &api.CommandProgramReceipt{
				ID:              "prog-hist-survey",
				ParentReceiptID: "inv-hist-survey",
				State:           "completed",
				StatusCode:      &status,
				Activities: []api.CommandActivity{{
					ID:           "act-survey",
					State:        "completed",
					StatusCode:   &status,
					ExecutionIDs: []string{"exec-survey"},
				}},
			},
		},
	}
	return summarizeMsg, surveyMsg
}
