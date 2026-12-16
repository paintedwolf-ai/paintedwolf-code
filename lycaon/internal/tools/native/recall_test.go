package native

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/recall/recallargs"
	"github.com/lycaon/lycaon/internal/search"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/internal/toolsurface"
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
	if !errors.As(err, &rej) || rej.Code != recallHistoryInvalid {
		t.Fatalf("expected %s, got %v", recallHistoryInvalid, err)
	}

	_, err = reg.Run(t.Context(), recall.ToolName, map[string]any{}, tctx)
	if !errors.As(err, &rej) || rej.Code != recallQueryInvalid {
		t.Fatalf("expected %s, got %v", recallQueryInvalid, err)
	}
}

func TestRecallRecoveryActionExplainsRecordRequestsAndPreservesExistingAction(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	recallCtx := toolreach.WithRequest(t.Context(), promptstest.StockToolReach(t, "recall"))
	for _, tc := range []struct {
		name   string
		result recall.Result
		want   string
	}{
		{"missing body", recall.Result{Resolution: recall.ResolutionNoMatchInScope, History: &recall.HistoryPage{Format: "text"}}, "message_id"},
		{"index", recall.Result{History: &recall.HistoryPage{Format: "index", Entries: []recall.HistoryEntry{{MessageID: "m"}}}}, "record_request"},
		{"hit", recall.Result{NextAction: "Narrow the query.", Hits: []recall.Hit{{Record: &recallargs.HistoryRequest{MessageID: "m"}}}}, "record_request"},
		{"body", recall.Result{Hits: []recall.Hit{{Body: []string{"already observed"}}}}, ""},
		{"body with record", recall.Result{Hits: []recall.Hit{{Record: &recallargs.HistoryRequest{MessageID: "m"}, Body: []string{"already observed"}}}}, "record_request"},
		{"page", recall.Result{NextRequest: &recall.HistoryContinuation{History: recallargs.HistoryRequest{MessageID: "m", Offset: 5}}}, "next_request"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := tc.result.NextAction
			addRecallRecoveryAction(recallCtx, &tc.result)
			if tc.want == "" {
				if tc.result.NextAction != "" {
					t.Fatal("complete observation acquired needless recovery guidance")
				}
				return
			}
			if !strings.Contains(tc.result.NextAction, tc.want) || before != "" && !strings.Contains(tc.result.NextAction, before) {
				t.Fatalf("lost reachable or existing action: %s", tc.result.NextAction)
			}
		})
	}

	unprojected := recall.Result{NextRequest: &recall.HistoryContinuation{History: recallargs.HistoryRequest{MessageID: "m", Offset: 5}}}
	addRecallRecoveryAction(t.Context(), &unprojected)
	if !strings.Contains(unprojected.NextAction, "Additional recorded content remains") || strings.Contains(unprojected.NextAction, "calling `recall`") {
		t.Fatalf("unprojected context must retain occurrence details and omit recall call: %q", unprojected.NextAction)
	}
}

func TestRecallRejectionFactsComeFromTypedFields(t *testing.T) {
	for field, flag := range map[string]string{"history": "recall_history_mode_invalid", "history.after_ord": "recall_history_bounds_invalid", "history.through_ord": "recall_history_bounds_invalid", "history.message_id": "recall_history_body_missing", "history.search": "recall_history_search_invalid"} {
		var reject *toolrejection.ToolReject
		if !errors.As(recallReject(&recall.ErrHistoryCoordinates{Field: field, Reason: "diagnostic"}), &reject) || reject.Data[flag] != true {
			t.Fatalf("missing typed fact for %s", field)
		}
	}
	for _, field := range []string{"after", "before", "other"} {
		var reject *toolrejection.ToolReject
		if !errors.As(recallReject(&search.ParseError{Field: field, Message: "diagnostic"}), &reject) || reject.Data["recall_query_time_invalid"] != (field != "other") {
			t.Fatalf("wrong time fact for %s", field)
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
		{"record help", map[string]any{"record": map[string]any{"view": "help"}}, true},
		{"record scoped help", map[string]any{"record": map[string]any{"view": "help", "params": map[string]any{"view": "source.history"}}}, true},
		{"record missing view", map[string]any{"record": map[string]any{}}, false},
		{"record unknown key", map[string]any{"record": map[string]any{"view": "help", "extra": true}}, false},
		{"record mixed query", map[string]any{"query": "handle:read#1", "record": map[string]any{"view": "help"}}, false},
		{"query with window", map[string]any{"query": "handle:read#1", "window": map[string]any{"start_line": 1, "end_line": 20, "terms": []any{"needle"}, "context": 2}}, true},
		{"window without query", map[string]any{"window": map[string]any{"start_line": 1}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tools.ValidateToolArgs(meta.ArgsSchema, tc.args); (err == nil) != tc.valid {
				t.Fatalf("schema validity=%v, want %v: %v", err == nil, tc.valid, err)
			}
		})
	}
}

func TestRecallToolRecordHelpAndWindowRejects(t *testing.T) {
	dir := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(dir, "store.db"))
	sessionID := "coord-recall-record-1"
	testdbseed.InsertSessionWithRoot(t, sqlDB, sessionID, testdbseed.DefaultProjectID, dir)

	svc := recall.NewService(sqlDB, dir)
	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register recall tool", RegisterRecallTool(reg, svc))
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sessionID, ProjectID: testdbseed.DefaultProjectID},
		Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
	}

	// Default (nil authorizer) fails closed: help lists zero views.
	out, err := reg.Run(t.Context(), recall.ToolName, map[string]any{
		"record": map[string]any{"view": "help"},
	}, tctx)
	testutil.FailErr(t, "run recall record help fail-closed", err)
	if !strings.Contains(out, `"views":[]`) {
		t.Fatalf("expected fail-closed empty views list, got: %s", out)
	}

	// With explicit authorizer, help lists only authorized views.
	svc.SetRecordAuthorizer(func(_ context.Context, _ recall.Caller, view string) bool {
		return view == "source.history" || view == "held.call"
	})
	out, err = reg.Run(t.Context(), recall.ToolName, map[string]any{
		"record": map[string]any{"view": "help"},
	}, tctx)
	testutil.FailErr(t, "run recall record help authorized", err)
	if !strings.Contains(out, `"source.history"`) || !strings.Contains(out, `"held.call"`) || strings.Contains(out, `"worker.history"`) {
		t.Fatalf("unexpected help output: %s", out)
	}

	_, err = reg.Run(t.Context(), recall.ToolName, map[string]any{
		"record": map[string]any{"view": "help"},
		"widen":  "project",
	}, tctx)
	var rej *toolrejection.ToolReject
	if !errors.As(err, &rej) || rej.Code != recallRecordInvalid {
		t.Fatalf("expected %s for mixed record+widen, got %v", recallRecordInvalid, err)
	}

	_, err = reg.Run(t.Context(), recall.ToolName, map[string]any{
		"query":  "handle:read#1",
		"window": map[string]any{"start_line": 1, "start_rune": 5},
	}, tctx)
	if !errors.As(err, &rej) || rej.Code != recallWindowInvalid {
		t.Fatalf("expected %s for nonzero start_rune without body_digest, got %v", recallWindowInvalid, err)
	}
}

func TestRecallViewReachMatchesRecordRootAuthority(t *testing.T) {
	reg := recall.NewStockRecordRegistry()
	auth := TurnReachRecordAuthorizer(reg)
	grants := make(map[string]bool)
	for view := range reg.RegisteredViewOperations() {
		grants[view] = true
	}
	for _, state := range []struct {
		name           string
		count          int
		known, allowed bool
	}{
		{"attached", 1, true, true}, {"rootless", 0, true, false}, {"unknown", 1, false, false},
	} {
		t.Run(state.name, func(t *testing.T) {
			tc := tools.ToolContext{Turn: tools.InvocationTurn{
				TurnOfferedToolNames: []string{"recall"},
				TurnToolPlan:         toolsurface.Compile([]string{"recall"}, nil),
				RecallViewGrants:     grants, TurnRootCountKnown: state.known, TurnRootCount: state.count,
			}}
			reach := tools.TurnReach(tc)
			ctx := WithRecallToolContext(toolreach.WithRequest(t.Context(), reach), tc)
			for view := range grants {
				suggested, allowed := reach.RecallViewAllowed(view), auth(ctx, recall.Caller{}, view)
				if allowed != state.allowed || suggested != allowed {
					t.Errorf("%s suggested=%v allowed=%v, want both %v", view, suggested, allowed, state.allowed)
				}
			}
		})
	}
}
