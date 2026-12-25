package native

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/search"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolschema"
)

func TestRecallHistoryAndCoordinateReject(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	dir := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(dir, "store.db"))
	sessionID := "coord-recall-1"
	testdbseed.InsertSessionWithRoot(t, sqlDB, sessionID, testdbseed.DefaultProjectID, dir)
	testdbseed.InsertSessionEntry(t, sqlDB, "m1", sessionID, 1)
	_, err := sqlDB.ExecContext(t.Context(), `INSERT INTO messages (entry_id,id,session_id,role,content,origin,authority,trust_tier,ord,seq,ts)
	VALUES ('m1','m1',?,'assistant','recovered canonical detail','model','none','untrusted',1,1,'2026-10-14T00:00:00Z')`, sessionID)
	testutil.FailErr(t, "seed canonical message", err)

	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register recall tool", RegisterRecallTool(reg, recall.NewService(sqlDB, dir)))
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sessionID, ProjectID: testdbseed.DefaultProjectID},
		Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
	}

	out, err := reg.Run(t.Context(), recall.ToolName, map[string]any{
		"history": map[string]any{
			"message_id": "m1",
			"format":     "record",
			"body_runes": 1024,
		},
	}, tctx)
	testutil.FailErr(t, "run recall history record", err)
	if facts := tctx.Effects.Out.CardFacts; len(facts) != 0 {
		t.Fatalf("a history page stated found results: %+v", facts)
	}
	if !strings.Contains(out, `"format":"record"`) || !strings.Contains(out, "recovered canonical detail") {
		t.Fatalf("unexpected recall history output: %s", out)
	}

	out, err = reg.Run(t.Context(), recall.ToolName, map[string]any{
		"history": map[string]any{"through_ord": 1, "message_id": "m1", "body_runes": 8},
	}, tctx)
	testutil.FailErr(t, "run bounded recall body", err)
	var page recall.Result
	testutil.FailErr(t, "decode bounded recall body", json.Unmarshal([]byte(out), &page))
	if page.NextRequest == nil || page.NextRequest.History.Offset != 8 || page.NextAction == "" {
		t.Fatal("truncated recall omitted its reachable continuation action")
	}
	encoded, err := json.Marshal(page.NextRequest)
	testutil.FailErr(t, "encode returned recall arguments", err)
	var nextArgs map[string]any
	testutil.FailErr(t, "decode returned recall arguments", json.Unmarshal(encoded, &nextArgs))
	out, err = reg.Run(t.Context(), recall.ToolName, nextArgs, tctx)
	testutil.FailErr(t, "continue recall with returned arguments", err)
	testutil.FailErr(t, "decode continued recall", json.Unmarshal([]byte(out), &page))
	if len(page.History.Entries) != 1 || page.History.Entries[0].Offset != 8 {
		t.Fatal("returned request did not resume the recorded body")
	}

	_, err = reg.Run(t.Context(), recall.ToolName, map[string]any{
		"history": map[string]any{"through_ord": 0},
	}, tctx)
	var rej *toolrejection.ToolReject
	if !errors.As(err, &rej) || rej.Code != policycode.RecallHistoryInvalid {
		t.Fatalf("expected %s, got %v", policycode.RecallHistoryInvalid, err)
	}

	_, err = reg.Run(t.Context(), recall.ToolName, map[string]any{}, tctx)
	if !errors.As(err, &rej) || rej.Code != policycode.RecallQueryInvalid {
		t.Fatalf("expected %s, got %v", policycode.RecallQueryInvalid, err)
	}

	_, err = reg.Run(t.Context(), recall.ToolName, map[string]any{"query": "needle", "widen": "galaxy"}, tctx)
	if !errors.As(err, &rej) || rej.Code != policycode.RecallScopeNotPermitted {
		t.Fatalf("expected %s, got %v", policycode.RecallScopeNotPermitted, err)
	}
}

func TestRecallRecoveryActionExplainsRecordRequests(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	recallCtx := toolreach.WithRequest(t.Context(), promptstest.StockToolReach(t, "recall"))
	for _, tc := range []struct {
		name   string
		result recall.Result
		want   string
	}{
		{"missing body", recall.Result{Resolution: recall.ResolutionNoMatchInScope, History: &recall.HistoryPage{Format: "text"}}, "message_id"},
		{"index", recall.Result{History: &recall.HistoryPage{Format: "index", Entries: []recall.HistoryEntry{{MessageID: "m"}}}}, "record_request"},
		{"hit", recall.Result{Resolution: recall.ResolutionMatched, Truncated: true, Hits: []recall.Hit{{Record: &recall.HistoryRequest{MessageID: "m"}}}}, "record_request"},
		{"body", recall.Result{Hits: []recall.Hit{{Body: []string{"already observed"}}}}, ""},
		{"body with record", recall.Result{Hits: []recall.Hit{{Record: &recall.HistoryRequest{MessageID: "m"}, Body: []string{"already observed"}}}}, "record_request"},
		{"page", recall.Result{NextRequest: &recall.HistoryContinuation{History: recall.HistoryRequest{MessageID: "m", Offset: 5}}}, "next_request"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			addRecallNextAction(recallCtx, &tc.result)
			if tc.want == "" {
				if tc.result.NextAction != "" {
					t.Fatal("complete observation acquired needless recovery guidance")
				}
				return
			}
			if !strings.Contains(tc.result.NextAction, tc.want) {
				t.Fatalf("lost reachable action: %s", tc.result.NextAction)
			}
		})
	}

	unprojected := recall.Result{NextRequest: &recall.HistoryContinuation{History: recall.HistoryRequest{MessageID: "m", Offset: 5}}}
	addRecallNextAction(t.Context(), &unprojected)
	if !strings.Contains(unprojected.NextAction, "Additional recorded content remains") || strings.Contains(unprojected.NextAction, "calling `recall`") {
		t.Fatalf("unprojected context must retain occurrence details and omit recall call: %q", unprojected.NextAction)
	}
}

// Whatever a search leaves open is said beside everything else it leaves open,
// and a whole answer asks for nothing.
func TestRecallNextActionSaysEverythingLeftOpen(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	hits := []recall.Hit{{Handle: "read#1"}}
	action := func(ctx context.Context, result recall.Result) string {
		addRecallNextAction(ctx, &result)
		return result.NextAction
	}
	cut := action(t.Context(), recall.Result{Resolution: recall.ResolutionMatched, Hits: hits, Truncated: true})
	removed := action(t.Context(), recall.Result{Resolution: recall.ResolutionMatched, Hits: hits, Removed: 2})
	bodies := action(t.Context(), recall.Result{Resolution: recall.ResolutionExecutorDegraded, Hits: hits})
	failed := action(t.Context(), recall.Result{Resolution: recall.ResolutionExecutorDegraded})
	seen := map[string]bool{"": true}
	for _, said := range []string{cut, removed, bodies, failed} {
		if seen[said] {
			t.Fatalf("two open states read alike, or one says nothing: %q", said)
		}
		seen[said] = true
	}
	for _, tc := range []struct {
		result recall.Result
		want   []string
	}{
		{recall.Result{Resolution: recall.ResolutionMatched, Hits: hits}, nil},
		{recall.Result{Resolution: recall.ResolutionMatched, Hits: hits, Truncated: true, Removed: 2}, []string{cut, removed}},
		{recall.Result{Resolution: recall.ResolutionExecutorDegraded, Hits: hits, Truncated: true}, []string{bodies, cut}},
		{recall.Result{Resolution: recall.ResolutionExecutorDegraded, Hits: hits, Truncated: true, Removed: 2}, []string{bodies, cut, removed}},
	} {
		if got := action(t.Context(), tc.result); got != strings.Join(tc.want, " ") {
			t.Errorf("%+v says %q, want %q", tc.result.OpenFacts(), got, tc.want)
		}
	}
	alone := recall.Result{Resolution: recall.ResolutionMatched, Hits: hits, Truncated: true}
	across := alone
	across.AcrossWorkers = true
	if action(t.Context(), alone) == action(t.Context(), across) {
		t.Error("a search with and one without results of workers are narrowed alike")
	}
	dispatcher := toolreach.WithRequest(t.Context(), promptstest.StockToolReach(t, "recall", "task"))
	for _, result := range []recall.Result{
		{Resolution: recall.ResolutionExecutorDegraded}, {Resolution: recall.ResolutionScopeEmpty}, {Resolution: recall.ResolutionNoMatchInScope},
	} {
		if action(dispatcher, result) == action(t.Context(), result) {
			t.Errorf("%s names the same next step to a reader who can start a worker and to one who cannot", result.Resolution)
		}
	}
}

func TestRecallRejectionFactsComeFromTypedFields(t *testing.T) {
	for defect, flag := range map[recall.HistoryDefect]string{recall.HistoryDefectMode: "recall_history_mode_invalid", recall.HistoryDefectBounds: "recall_history_bounds_invalid", recall.HistoryDefectBody: "recall_history_body_missing", recall.HistoryDefectSearch: "recall_history_search_invalid"} {
		var reject *toolrejection.ToolReject
		if !errors.As(recallReject(&recall.ErrHistoryCoordinates{Defect: defect, Reason: "diagnostic"}), &reject) || reject.Data[flag] != true {
			t.Fatalf("missing typed fact for %s", defect)
		}
	}
	for _, timeBound := range []bool{true, false} {
		var reject *toolrejection.ToolReject
		if !errors.As(recallReject(&search.ParseError{Field: "field", Message: "diagnostic", TimeBound: timeBound}), &reject) || reject.Data["recall_query_time_invalid"] != timeBound {
			t.Fatalf("wrong time fact for time bound %t", timeBound)
		}
	}
}

func TestRecallSchemaKeepsBothRecoveryModes(t *testing.T) {
	config, err := toolschema.LoadSchemaDir(filepath.Join("..", "..", "..", "config", "packs", "painted-wolf", "platform", "tools", "schemas"))
	testutil.FailErr(t, "load actual recall schema", err)
	meta, ok := config.ToolMeta("recall")
	if !ok {
		t.Fatal("recall schema missing")
	}
	for _, tc := range []struct {
		name  string
		args  map[string]any
		valid bool
	}{
		{"handle", map[string]any{"query": "handle:read#1"}, true},
		{"known body", map[string]any{"history": map[string]any{"message_id": "original"}}, true},
		{"full record", map[string]any{"history": map[string]any{"message_id": "original", "format": "record", "through_ord": 3}}, true},
		{"index", map[string]any{"history": map[string]any{"through_ord": 3, "search": "observations.txt"}}, true},
		{"empty", map[string]any{"history": map[string]any{}}, false},
		{"mixed", map[string]any{"query": "tool:read", "history": map[string]any{"message_id": "original"}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tools.ValidateToolArgs(meta.ArgsSchema, tc.args); (err == nil) != tc.valid {
				t.Fatalf("schema validity=%v, want %v: %v", err == nil, tc.valid, err)
			}
		})
	}
}
