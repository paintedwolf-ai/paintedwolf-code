package native

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolsurface"
)

func allowAllRecallGate(context.Context, recall.Caller, string, string, map[string]any) error {
	return nil
}

func parityStubDomainHandlers() map[string]tools.ToolHandler {
	return map[string]tools.ToolHandler{
		"held_result": func(_ context.Context, args map[string]any, _ tools.ToolContext) (string, error) {
			if args["handle"] == "missing-handle" {
				return "", &toolrejection.ToolReject{Code: "HELD_CALL_NOT_FOUND", Retryable: false, Data: map[string]any{"handle": "missing-handle"}}
			}
			return `{"handle":"h-1","tool":"command","state":"settled","elapsed_ms":42,"outcome":"completed","result":{"ok":true}}`, nil
		},
		"source_history": func(_ context.Context, _ map[string]any, _ tools.ToolContext) (string, error) {
			return `{"mode":"effects","path":"server.go","effects":[{"ordinal":12,"op":"write"}],"next_before_ordinal":12}`, nil
		},
		"worker_history": func(_ context.Context, args map[string]any, _ tools.ToolContext) (string, error) {
			if _, hasBeforeRound := args["before_round"]; hasBeforeRound {
				return `{"worker":"scout","rounds":[{"ordinal":2}],"before_round":2}`, nil
			}
			return `{"worker":"scout","messages":[{"seq":9,"text":"hi"}],"before":9,"before_round":3}`, nil
		},
		"read_findings": func(_ context.Context, args map[string]any, _ tools.ToolContext) (string, error) {
			if _, hasID := args["finding_id"]; hasID {
				return `{"finding":{"id":7,"title":"Race","body":"details"}}`, nil
			}
			return `{"findings":[{"id":7,"title":"Race"}],"next_after":7,"has_more":true}`, nil
		},
		"read_review": func(_ context.Context, args map[string]any, tctx tools.ToolContext) (string, error) {
			if tctx.Identity.ParentSessionID != "" && args["assignment_id"] == "sibling-asg" {
				return "", &toolrejection.ToolReject{Code: "READ_REVIEW_INVALID", Retryable: false, Data: map[string]any{"reason": "assignment belongs to another worker"}}
			}
			return `{"assignments":[{"assignment_id":"asg-1"}],"next_cursor":"cur-2"}`, nil
		},
	}
}

func TestRecallRecordViewsSideBySideParityAndCanonicalNextRequests(t *testing.T) {
	dir := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(dir, "store.db"))
	sessionID := "coord-parity-1"
	testdbseed.InsertSessionWithRoot(t, sqlDB, sessionID, testdbseed.DefaultProjectID, dir)

	reg := tools.NewDefaultRegistry()
	handlers := parityStubDomainHandlers()

	svc := recall.NewService(sqlDB, dir)
	testutil.FailErr(t, "bind views", BindRecallDomainViews(svc, DomainViewBindings{
		HeldCall:       handlers["held_result"],
		SourceHistory:  handlers["source_history"],
		WorkerHistory:  handlers["worker_history"],
		SharedFindings: handlers["read_findings"],
		WorkflowReview: handlers["read_review"],
	}))
	svc.SetRecordAuthorizer(TurnReachRecordAuthorizer(svc.RecordRegistry()))
	svc.SetRecordOperationGate(allowAllRecallGate)
	testutil.FailErr(t, "register recall", RegisterRecallTool(reg, svc))

	// All 5 retired views are granted on this turn with root authority.
	offered := []string{"recall"}
	plan := toolsurface.Compile(offered, nil)
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sessionID, ProjectID: testdbseed.DefaultProjectID},
		Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
		Turn: tools.InvocationTurn{
			TurnOfferedToolNames: offered,
			TurnToolPlan:         plan,
			RecallViewGrants: map[string]bool{
				"held.call":       true,
				"source.history":  true,
				"worker.history":  true,
				"shared.findings": true,
				"workflow.review": true,
			},
			TurnRootCount:      1,
			TurnRootCountKnown: true,
		},
	}

	parityCases := []struct {
		legacyOp string
		view     string
		params   map[string]any
		wantNext map[string]any
	}{
		{
			legacyOp: "held_result",
			view:     "held.call",
			params:   map[string]any{"handle": "h-1"},
		},
		{
			legacyOp: "source_history",
			view:     "source.history",
			params:   map[string]any{"mode": "effects", "path": "server.go", "limit": 10},
			wantNext: map[string]any{"mode": "effects", "path": "server.go", "limit": float64(10), "before_ordinal": float64(12)},
		},
		{
			legacyOp: "worker_history",
			view:     "worker.history",
			params:   map[string]any{"worker": "scout", "limit": 5},
			wantNext: map[string]any{"worker": "scout", "before": float64(9), "limit": float64(5)},
		},
		{
			legacyOp: "worker_history",
			view:     "worker.history",
			params:   map[string]any{"worker": "scout", "before_round": 3},
			wantNext: map[string]any{"worker": "scout", "before_round": float64(2)},
		},
		{
			legacyOp: "read_findings",
			view:     "shared.findings",
			params:   map[string]any{"findings_after": 0},
			wantNext: map[string]any{"findings_after": float64(7)},
		},
		{
			legacyOp: "read_findings",
			view:     "shared.findings",
			params:   map[string]any{"finding_id": 7},
		},
		{
			legacyOp: "read_review",
			view:     "workflow.review",
			params:   map[string]any{"view": "assignments"},
			wantNext: map[string]any{"view": "assignments", "cursor": "cur-2"},
		},
	}

	for _, tc := range parityCases {
		t.Run(tc.view, func(t *testing.T) {
			legacyOut, err := handlers[tc.legacyOp](t.Context(), tc.params, tctx)
			testutil.FailErr(t, "direct "+tc.legacyOp, err)
			var legacyData any
			testutil.FailErr(t, "decode legacy", json.Unmarshal([]byte(legacyOut), &legacyData))

			recallOut, err := reg.Run(t.Context(), recall.ToolName, map[string]any{
				"record": map[string]any{"view": tc.view, "params": tc.params},
			}, tctx)
			testutil.FailErr(t, "recall "+tc.view, err)
			var res recall.Result
			testutil.FailErr(t, "decode recall", json.Unmarshal([]byte(recallOut), &res))

			if res.Record == nil || res.Record.View != tc.view || res.Record.Status != "ok" {
				t.Fatalf("unexpected record envelope: %+v", res.Record)
			}
			if !reflect.DeepEqual(res.Record.Data, legacyData) {
				t.Fatalf("payload mismatch:\nrecall=%#v\nlegacy=%#v", res.Record.Data, legacyData)
			}
			if tc.wantNext != nil {
				if res.Record.NextRequest == nil || res.Record.NextRequest.Record.View != tc.view {
					t.Fatalf("missing canonical next_request: %+v", res.Record.NextRequest)
				}
				if !reflect.DeepEqual(res.Record.NextRequest.Record.Params, tc.wantNext) {
					t.Fatalf("next_request params = %#v, want %#v", res.Record.NextRequest.Record.Params, tc.wantNext)
				}
			}
		})
	}

	// Verify original domain ToolReject error codes and facts are preserved verbatim.
	_, err := reg.Run(t.Context(), recall.ToolName, map[string]any{
		"record": map[string]any{"view": "held.call", "params": map[string]any{"handle": "missing-handle"}},
	}, tctx)
	var rej *toolrejection.ToolReject
	if !errors.As(err, &rej) || rej.Code != "HELD_CALL_NOT_FOUND" {
		t.Fatalf("expected original HELD_CALL_NOT_FOUND reject, got %v", err)
	}

	// Worker assignment denial parity: worker cannot read sibling assignment.
	workerCtx := tctx
	workerCtx.Identity.ParentSessionID = sessionID
	workerCtx.Identity.SessionID = "worker-child-1"
	_, err = reg.Run(t.Context(), recall.ToolName, map[string]any{
		"record": map[string]any{"view": "workflow.review", "params": map[string]any{"view": "subject", "assignment_id": "sibling-asg"}},
	}, workerCtx)
	if !errors.As(err, &rej) || rej.Code != "READ_REVIEW_INVALID" {
		t.Fatalf("expected original READ_REVIEW_INVALID reject, got %v", err)
	}
}

func TestWorkerHistoryIndependentBeforeAndBeforeRoundPagination(t *testing.T) {
	dir := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(dir, "store.db"))
	sessionID := "coord-worker-page-1"
	testdbseed.InsertSessionWithRoot(t, sqlDB, sessionID, testdbseed.DefaultProjectID, dir)

	// Simulate 4 messages (seqs 40,30,20,10) and 4 rounds (ordinals 4,3,2,1), page size 2.
	reg := tools.NewDefaultRegistry()
	svc := recall.NewService(sqlDB, dir)
	testutil.FailErr(t, "bind domain worker.history", BindRecallDomainViews(svc, DomainViewBindings{
		WorkerHistory: func(_ context.Context, args map[string]any, _ tools.ToolContext) (string, error) {
			before, hasBefore := strictIntArg(args["before"])
			beforeRound, hasBeforeRound := strictIntArg(args["before_round"])
			msgSeqs := []int{40, 30}
			nextBefore := 30
			if hasBefore && before <= 30 {
				msgSeqs = []int{20, 10}
				nextBefore = 0
			}
			roundOrds := []int{4, 3}
			nextBeforeRound := 3
			if hasBeforeRound && beforeRound <= 3 {
				roundOrds = []int{2, 1}
				nextBeforeRound = 0
			}
			payload := map[string]any{
				"worker":   args["worker"],
				"messages": msgSeqs,
				"rounds":   roundOrds,
			}
			if nextBefore > 0 {
				payload["before"] = nextBefore
			}
			if nextBeforeRound > 0 {
				payload["before_round"] = nextBeforeRound
			}
			b, err := json.Marshal(payload)
			return string(b), err
		},
	}))
	svc.SetRecordAuthorizer(TurnReachRecordAuthorizer(svc.RecordRegistry()))
	svc.SetRecordOperationGate(allowAllRecallGate)
	testutil.FailErr(t, "register recall", RegisterRecallTool(reg, svc))

	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sessionID, ProjectID: testdbseed.DefaultProjectID},
		Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
		Turn: tools.InvocationTurn{
			TurnOfferedToolNames: []string{"recall"},
			RecallViewGrants:     map[string]bool{"worker.history": true},
			TurnRootCount:        1,
			TurnRootCountKnown:   true,
		},
	}

	// First page returns BOTH independent continuations in NextRequests.
	raw, err := reg.Run(t.Context(), recall.ToolName, map[string]any{
		"record": map[string]any{"view": "worker.history", "params": map[string]any{"worker": "scout", "limit": 2}},
	}, tctx)
	testutil.FailErr(t, "first page", err)
	var first recall.Result
	testutil.FailErr(t, "decode first page", json.Unmarshal([]byte(raw), &first))
	if first.Record == nil || len(first.Record.NextRequests) != 2 {
		t.Fatalf("expected both messages and rounds continuations, got %+v", first.Record)
	}
	msgNext := first.Record.NextRequests["messages"]
	roundNext := first.Record.NextRequests["rounds"]
	if msgNext == nil || roundNext == nil {
		t.Fatalf("missing independent continuations: %+v", first.Record.NextRequests)
	}

	// Follow messages continuation independently and verify no repeats.
	msgBytes, err := json.Marshal(msgNext)
	testutil.FailErr(t, "marshal msgNext", err)
	var msgArgs map[string]any
	testutil.FailErr(t, "unmarshal msgNext", json.Unmarshal(msgBytes, &msgArgs))
	rawMsg2, err := reg.Run(t.Context(), recall.ToolName, msgArgs, tctx)
	testutil.FailErr(t, "messages page 2", err)
	if !strings.Contains(rawMsg2, "[20,10]") {
		t.Fatalf("messages page 2 missing older messages: %s", rawMsg2)
	}

	// Follow rounds continuation independently and verify worker + limit preserved and no repeats.
	if roundNext.Record.Params["worker"] != "scout" || fmt.Sprint(roundNext.Record.Params["limit"]) != "2" {
		t.Fatalf("rounds continuation lost worker/limit: %+v", roundNext.Record.Params)
	}
	roundBytes, err := json.Marshal(roundNext)
	testutil.FailErr(t, "marshal roundNext", err)
	var roundArgs map[string]any
	testutil.FailErr(t, "unmarshal roundNext", json.Unmarshal(roundBytes, &roundArgs))
	rawRound2, err := reg.Run(t.Context(), recall.ToolName, roundArgs, tctx)
	testutil.FailErr(t, "rounds page 2", err)
	if !strings.Contains(rawRound2, "[2,1]") {
		t.Fatalf("rounds page 2 missing older rounds: %s", rawRound2)
	}
}

func TestTurnReachRecordAuthorizerRequiresCallableAndHonorsDenies(t *testing.T) {
	dir := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(dir, "store.db"))
	sessionID := "coord-rootless-1"
	testdbseed.InsertSessionWithRoot(t, sqlDB, sessionID, testdbseed.DefaultProjectID, dir)

	reg := tools.NewDefaultRegistry()
	called := 0
	// Bind directly via BindRecallDomainViews without registering legacy standalone tools!
	reader := func(_ context.Context, _ map[string]any, _ tools.ToolContext) (string, error) {
		called++
		return `{"ok":true}`, nil
	}
	svc := recall.NewService(sqlDB, dir)
	testutil.FailErr(t, "bind domain views", BindRecallDomainViews(svc, DomainViewBindings{
		HeldCall:       reader,
		SourceHistory:  reader,
		WorkerHistory:  reader,
		SharedFindings: reader,
		WorkflowReview: reader,
	}))
	svc.SetRecordAuthorizer(TurnReachRecordAuthorizer(svc.RecordRegistry()))
	svc.SetRecordOperationGate(allowAllRecallGate)
	testutil.FailErr(t, "register recall", RegisterRecallTool(reg, svc))

	// Deferred-but-Loadable (request_tools offered) is NOT admitted as Callable.
	loadablePlan := toolsurface.Compile([]string{"recall", "request_tools"}, []string{"worker_history", "read_findings"})
	loadableCtx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sessionID, ProjectID: testdbseed.DefaultProjectID},
		Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
		Turn: tools.InvocationTurn{
			TurnOfferedToolNames: []string{"recall", "request_tools"},
			TurnToolPlan:         loadablePlan,
			TurnRootCount:        1,
			TurnRootCountKnown:   true,
		},
	}
	helpOut, err := reg.Run(t.Context(), recall.ToolName, map[string]any{"record": map[string]any{"view": "help"}}, loadableCtx)
	testutil.FailErr(t, "loadable help", err)
	if !strings.Contains(helpOut, `"views":[]`) {
		t.Fatalf("unloaded Loadable views leaked into help: %s", helpOut)
	}
	_, err = reg.Run(t.Context(), recall.ToolName, map[string]any{
		"record": map[string]any{"view": "worker.history", "params": map[string]any{"worker": "scout"}},
	}, loadableCtx)
	var rej *toolrejection.ToolReject
	if !errors.As(err, &rej) || rej.Code != recallScopeNotPermitted {
		t.Fatalf("unloaded Loadable view must deny with %s, got %v", recallScopeNotPermitted, err)
	}
	if called != 0 {
		t.Fatalf("unloaded Loadable call invoked %d handlers", called)
	}

	// Retired shared.findings is authorized only by actual RecallViewGrants
	// intersected with frozen callable recall reach (never by retired tool names).
	overrideCtx := toolreach.WithRequest(t.Context(), toolreach.Offered([]string{"recall"}))

	// Negative 1: without RecallViewGrants, shared.findings is denied (0 calls).
	_, err = reg.Run(overrideCtx, recall.ToolName, map[string]any{
		"record": map[string]any{"view": "shared.findings", "params": map[string]any{"findings_after": 0}},
	}, loadableCtx)
	if !errors.As(err, &rej) || rej.Code != recallScopeNotPermitted || called != 0 {
		t.Fatalf("ungranted shared.findings: expected %s with 0 calls, got err=%v called=%d", recallScopeNotPermitted, err, called)
	}

	// Negative 2: granted shared.findings but recall is deferred/unoffered (0 calls).
	grantedCtx := loadableCtx
	grantedCtx.Turn.RecallViewGrants = map[string]bool{"shared.findings": true}
	deferredRecallCtx := toolreach.WithRequest(t.Context(), toolreach.Freeze(nil, toolsurface.Compile(nil, []string{"recall"})))
	_, err = reg.Run(deferredRecallCtx, recall.ToolName, map[string]any{
		"record": map[string]any{"view": "shared.findings", "params": map[string]any{"findings_after": 0}},
	}, grantedCtx)
	if !errors.As(err, &rej) || rej.Code != recallScopeNotPermitted || called != 0 {
		t.Fatalf("deferred recall shared.findings: expected %s with 0 calls, got err=%v called=%d", recallScopeNotPermitted, err, called)
	}

	// Negative 2b: granted shared.findings with unknown root authority fails closed (0 calls).
	unknownRootCtx := grantedCtx
	unknownRootCtx.Turn.TurnRootCountKnown = false
	unknownRootCtx.Turn.TurnRootCount = 0
	_, err = reg.Run(overrideCtx, recall.ToolName, map[string]any{
		"record": map[string]any{"view": "shared.findings", "params": map[string]any{"findings_after": 0}},
	}, unknownRootCtx)
	if !errors.As(err, &rej) || rej.Code != recallScopeNotPermitted || called != 0 {
		t.Fatalf("unknown-root shared.findings: expected %s with 0 calls, got err=%v called=%d", recallScopeNotPermitted, err, called)
	}

	// Negative 2c: granted shared.findings with known zero roots fails closed (0 calls).
	zeroRootCtx := grantedCtx
	zeroRootCtx.Turn.TurnRootCountKnown = true
	zeroRootCtx.Turn.TurnRootCount = 0
	_, err = reg.Run(overrideCtx, recall.ToolName, map[string]any{
		"record": map[string]any{"view": "shared.findings", "params": map[string]any{"findings_after": 0}},
	}, zeroRootCtx)
	if !errors.As(err, &rej) || rej.Code != recallScopeNotPermitted || called != 0 {
		t.Fatalf("zero-root shared.findings: expected %s with 0 calls, got err=%v called=%d", recallScopeNotPermitted, err, called)
	}

	// Negative 3: explicitly denied shared.findings even with grant + callable recall (0 calls).
	deniedCtx := grantedCtx
	deniedCtx.Turn.RecallViewDenies = map[string]bool{"shared.findings": true}
	_, err = reg.Run(overrideCtx, recall.ToolName, map[string]any{
		"record": map[string]any{"view": "shared.findings", "params": map[string]any{"findings_after": 0}},
	}, deniedCtx)
	if !errors.As(err, &rej) || rej.Code != recallScopeNotPermitted || called != 0 {
		t.Fatalf("explicitly denied shared.findings: expected %s with 0 calls, got err=%v called=%d", recallScopeNotPermitted, err, called)
	}

	// Negative 4: ungranted sibling source.history remains denied (0 calls).
	_, err = reg.Run(overrideCtx, recall.ToolName, map[string]any{
		"record": map[string]any{"view": "source.history", "params": map[string]any{"mode": "overview"}},
	}, grantedCtx)
	if !errors.As(err, &rej) || rej.Code != recallScopeNotPermitted || called != 0 {
		t.Fatalf("ungranted source.history: expected %s with 0 calls, got err=%v called=%d", recallScopeNotPermitted, err, called)
	}

	// Positive: granted shared.findings + frozen callable recall dispatches once.
	out, err := reg.Run(overrideCtx, recall.ToolName, map[string]any{
		"record": map[string]any{"view": "shared.findings", "params": map[string]any{"findings_after": 0}},
	}, grantedCtx)
	testutil.FailErr(t, "authorized shared.findings", err)
	if !strings.Contains(out, `"shared.findings"`) || called != 1 {
		t.Fatalf("unexpected authorized output: %s (called=%d)", out, called)
	}
}

func TestRecallDomainViewsPreserveInt64CursorsAbove2Pow53(t *testing.T) {
	const bigBefore = "9007199254740993"
	const bigRound = "9007199254740995"
	dir := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(dir, "store.db"))
	sessionID := "coord-bigcursor-1"
	testdbseed.InsertSessionWithRoot(t, sqlDB, sessionID, testdbseed.DefaultProjectID, dir)

	var receivedBefore, receivedRound string
	svc := recall.NewService(sqlDB, dir)
	testutil.FailErr(t, "bind worker.history", BindRecallDomainViews(svc, DomainViewBindings{
		WorkerHistory: func(_ context.Context, args map[string]any, _ tools.ToolContext) (string, error) {
			if raw, ok := args["before"]; ok {
				receivedBefore = fmt.Sprint(raw)
			}
			if raw, ok := args["before_round"]; ok {
				receivedRound = fmt.Sprint(raw)
			}
			return `{"worker":"scout","messages":[{"seq":` + bigBefore + `}],"rounds":[{"round":` + bigRound + `}],"before":` + bigBefore + `,"before_round":` + bigRound + `}`, nil
		},
	}))
	svc.SetRecordAuthorizer(TurnReachRecordAuthorizer(svc.RecordRegistry()))
	svc.SetRecordOperationGate(allowAllRecallGate)

	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register recall", RegisterRecallTool(reg, svc))
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sessionID, ProjectID: testdbseed.DefaultProjectID},
		Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
		Turn: tools.InvocationTurn{
			TurnOfferedToolNames: []string{"recall"},
			RecallViewGrants:     map[string]bool{"worker.history": true},
			TurnRootCount:        1,
			TurnRootCountKnown:   true,
		},
	}

	// 1. Decode initial request through production streamed CollectToolCalls.
	initRaw := `{"record":{"view":"worker.history","params":{"worker":"scout","before":9007199254740993}}}`
	slot := &providerwire.StreamTool{ID: "call-init", Name: recall.ToolName}
	slot.Args.WriteString(initRaw[:68])
	slot.Args.WriteString(initRaw[68:])
	streamCalls := providerwire.CollectToolCalls(map[int]*providerwire.StreamTool{0: slot}, false, true)
	if len(streamCalls) != 1 || streamCalls[0].ArgsMalformed {
		t.Fatalf("streamed decode failed: %+v", streamCalls)
	}

	raw1, err := reg.Run(t.Context(), recall.ToolName, streamCalls[0].Args, tctx)
	testutil.FailErr(t, "page 1", err)
	if !strings.Contains(raw1, `"before":`+bigBefore) || !strings.Contains(raw1, `"before_round":`+bigRound) {
		t.Fatalf("page 1 rounded >2^53 cursors: %s", raw1)
	}

	// 2. Follow serialized NextRequests through production non-streamed
	// DecodeToolCallArguments and DecodeUniqueJSONObject without precision loss.
	dec := json.NewDecoder(strings.NewReader(raw1))
	dec.UseNumber()
	var res1 recall.Result
	testutil.FailErr(t, "decode page 1", dec.Decode(&res1))

	msgRaw, err := json.Marshal(res1.Record.NextRequests["messages"])
	testutil.FailErr(t, "marshal messages next", err)
	msgArgs, truncated, malformed, _ := providerwire.DecodeToolCallArguments(string(msgRaw), false, true)
	if truncated || malformed {
		t.Fatalf("non-streamed DecodeToolCallArguments failed on messages next: %s", msgRaw)
	}
	_, err = reg.Run(t.Context(), recall.ToolName, msgArgs, tctx)
	testutil.FailErr(t, "follow messages next", err)

	roundRaw, err := json.Marshal(res1.Record.NextRequests["rounds"])
	testutil.FailErr(t, "marshal rounds next", err)
	roundArgs, uMalformed := providerwire.DecodeUniqueJSONObject(roundRaw)
	if uMalformed {
		t.Fatalf("DecodeUniqueJSONObject failed on rounds next: %s", roundRaw)
	}
	_, err = reg.Run(t.Context(), recall.ToolName, roundArgs, tctx)
	testutil.FailErr(t, "follow rounds next", err)

	if receivedBefore != bigBefore || receivedRound != bigRound {
		t.Fatalf("followed cursors = (before:%s, before_round:%s), want (%s, %s)", receivedBefore, receivedRound, bigBefore, bigRound)
	}

	// 3. Unsupported decimal/exponent/overflow forms on the production providerwire
	// path are rejected without silently rounding or invoking the domain handler.
	for _, bad := range []string{"9007199254740993e0", "9007199254740993.0", "9007199254740992.4", "42.00000000000000001", "1e309"} {
		badRaw := `{"record":{"view":"worker.history","params":{"worker":"scout","before":` + bad + `}}}`
		badArgs, trunc, malf, _ := providerwire.DecodeToolCallArguments(badRaw, false, true)
		if !trunc && !malf {
			if _, err := reg.Run(t.Context(), recall.ToolName, badArgs, tctx); err == nil {
				t.Fatalf("expected bad numeric form %s to be rejected", bad)
			}
		}
	}
}

func TestDecodeDomainPayloadPreservesTrailingTextFallback(t *testing.T) {
	raw := `{"ok":true} trailing non-json suffix`
	got := decodeDomainPayload(raw)
	if str, ok := got.(string); !ok || str != raw {
		t.Fatalf("decodeDomainPayload dropped trailing text: got %T(%#v), want raw %q", got, got, raw)
	}
}

func newWorkerHistoryRecallCtx(sessionID, callID string) tools.ToolContext {
	return tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sessionID, ProjectID: testdbseed.DefaultProjectID, ToolCallID: callID},
		Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
		Turn: tools.InvocationTurn{
			TurnOfferedToolNames: []string{"recall"},
			RecallViewGrants:     map[string]bool{"worker.history": true},
			TurnRootCount:        1,
			TurnRootCountKnown:   true,
		},
	}
}

func TestRecallRawRecordPayloadBoundBeforeDispatch(t *testing.T) {
	dir := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(dir, "store.db"))
	sessionID := "coord-raw-bound-1"
	testdbseed.InsertSessionWithRoot(t, sqlDB, sessionID, testdbseed.DefaultProjectID, dir)

	dispatched := 0
	svc := recall.NewService(sqlDB, dir)
	testutil.FailErr(t, "bind worker.history", BindRecallDomainViews(svc, DomainViewBindings{
		WorkerHistory: func(_ context.Context, _ map[string]any, _ tools.ToolContext) (string, error) {
			dispatched++
			return `{"worker":"scout","messages":[],"rounds":[]}`, nil
		},
	}))
	svc.SetRecordAuthorizer(TurnReachRecordAuthorizer(svc.RecordRegistry()))
	svc.SetRecordOperationGate(allowAllRecallGate)

	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register recall", RegisterRecallTool(reg, svc))

	// 1. Exact 16 KiB record JSON value is ACCEPTED even though the enclosing
	// {"record":...} wrapper pushes the full argument payload above 16 KiB.
	const exactPrefix = `{"view":"worker.history","params":{"worker":"`
	const exactSuffix = `"}}`
	exactWorker := strings.Repeat("a", recall.MaxRecordPayloadBytes-len(exactPrefix)-len(exactSuffix))
	exactRecordVal := exactPrefix + exactWorker + exactSuffix
	if len(exactRecordVal) != recall.MaxRecordPayloadBytes {
		t.Fatalf("exactRecordVal len = %d, want %d", len(exactRecordVal), recall.MaxRecordPayloadBytes)
	}
	exactSlot := &providerwire.StreamTool{ID: "call-exact-16k", Name: recall.ToolName}
	exactSlot.Args.WriteString(`{"record":` + exactRecordVal + `}`)
	exactCalls := providerwire.CollectToolCalls(map[int]*providerwire.StreamTool{0: exactSlot}, false, true)
	if len(exactCalls) != 1 || exactCalls[0].ArgsMalformed {
		t.Fatalf("exact 16KiB decode unexpected: %+v", exactCalls)
	}
	exactSized, ok := exactCalls[0].Args["record"].(providerwire.RawSizedJSONObject)
	if !ok || exactSized.RawBytes != recall.MaxRecordPayloadBytes {
		t.Fatalf("exact 16KiB record wrapper = %T (%+v), want RawBytes=%d",
			exactCalls[0].Args["record"], exactCalls[0].Args["record"], recall.MaxRecordPayloadBytes)
	}
	if _, err := reg.Run(t.Context(), recall.ToolName, exactCalls[0].Args, newWorkerHistoryRecallCtx(sessionID, exactCalls[0].ID)); err != nil {
		t.Fatalf("exact 16 KiB record should be accepted, got %v", err)
	}
	if dispatched != 1 {
		t.Fatalf("exact 16 KiB record dispatched %d times, want 1", dispatched)
	}

	// 2. Small valid record with >16 KiB whitespace padding OUTSIDE the record
	// value is ACCEPTED because only the record value itself is bounded.
	outerPadRaw := `{"record":` + strings.Repeat(" ", recall.MaxRecordPayloadBytes+128) + `{"view":"worker.history","params":{"worker":"scout"}}` + strings.Repeat(" ", 64) + `}`
	outerSlot := &providerwire.StreamTool{ID: "call-outer-pad", Name: recall.ToolName}
	outerSlot.Args.WriteString(outerPadRaw)
	outerCalls := providerwire.CollectToolCalls(map[int]*providerwire.StreamTool{0: outerSlot}, false, true)
	if len(outerCalls) != 1 || outerCalls[0].ArgsMalformed {
		t.Fatalf("outer-padded decode unexpected: %+v", outerCalls)
	}
	outerSized, ok := outerCalls[0].Args["record"].(providerwire.RawSizedJSONObject)
	if !ok || outerSized.RawBytes > recall.MaxRecordPayloadBytes {
		t.Fatalf("outer-padded RawBytes = %d, want <= %d", outerSized.RawBytes, recall.MaxRecordPayloadBytes)
	}
	outerCtx := newWorkerHistoryRecallCtx(sessionID, outerCalls[0].ID)
	if _, err := reg.Run(t.Context(), recall.ToolName, outerCalls[0].Args, outerCtx); err != nil {
		t.Fatalf("outer-padded valid record should be accepted, got %v", err)
	}
	if dispatched != 2 {
		t.Fatalf("outer-padded valid record dispatched %d times, want 2", dispatched)
	}

	// 3. 16 KiB + 1 byte record value, internal whitespace >16 KiB, and JSON escapes
	// >16 KiB are ALL rejected before dispatch even when normalized form is <16 KiB.
	overOneByteVal := exactPrefix + exactWorker + "b" + exactSuffix
	whitespaceRaw := `{"record":{"view":"worker.history","params":{` + strings.Repeat(" ", recall.MaxRecordPayloadBytes+128) + `"worker":"scout"}}}`
	escapedRaw := `{"record":{"view":"worker.history","params":{"worker":"` + strings.Repeat(`\u0061`, 3000) + `"}}}`

	for _, tc := range []struct {
		name           string
		raw            string
		expectSmallNrm bool
	}{
		{"16k-plus-1", `{"record":` + overOneByteVal + `}`, false},
		{"whitespace-inside-record", whitespaceRaw, true},
		{"json-escaped-inside-record", escapedRaw, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			slot := &providerwire.StreamTool{ID: "call-raw-" + tc.name, Name: recall.ToolName}
			slot.Args.WriteString(tc.raw)
			calls := providerwire.CollectToolCalls(map[int]*providerwire.StreamTool{0: slot}, false, true)
			if len(calls) != 1 || calls[0].ArgsMalformed {
				t.Fatalf("streamed decode failed: %+v", calls)
			}
			if tc.expectSmallNrm {
				normBytes, err := json.Marshal(calls[0].Args["record"])
				testutil.FailErr(t, "marshal normalized", err)
				if len(normBytes) > recall.MaxRecordPayloadBytes {
					t.Fatalf("test fixture normalized size %d already exceeds cap", len(normBytes))
				}
			}
			sized, ok := calls[0].Args["record"].(providerwire.RawSizedJSONObject)
			if !ok || sized.RawBytes <= recall.MaxRecordPayloadBytes {
				t.Fatalf("RawBytes = %d, want > %d", sized.RawBytes, recall.MaxRecordPayloadBytes)
			}

			tctx := tools.ToolContext{
				Identity: tools.InvocationIdentity{SessionID: sessionID, ProjectID: testdbseed.DefaultProjectID, ToolCallID: calls[0].ID},
				Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
				Turn: tools.InvocationTurn{
					TurnOfferedToolNames: []string{"recall"},
					RecallViewGrants:     map[string]bool{"worker.history": true},
					TurnRootCount:        1,
					TurnRootCountKnown:   true,
				},
			}
			_, err := reg.Run(t.Context(), recall.ToolName, calls[0].Args, tctx)
			var rej *toolrejection.ToolReject
			if !errors.As(err, &rej) || rej.Code != "RECALL_RECORD_INVALID" {
				t.Fatalf("expected RECALL_RECORD_INVALID for %s, got %v", tc.name, err)
			}
		})
	}
	if dispatched != 2 {
		t.Fatalf("oversized raw record invoked handler; dispatched=%d want 2", dispatched)
	}

	// 4. Non-record recall query with >16 KiB raw whitespace is NOT blocked.
	queryRaw := `{"query":` + strings.Repeat(" ", recall.MaxRecordPayloadBytes+64) + `"needle"}`
	qSlot := &providerwire.StreamTool{ID: "call-raw-query", Name: recall.ToolName}
	qSlot.Args.WriteString(queryRaw)
	qCalls := providerwire.CollectToolCalls(map[int]*providerwire.StreamTool{0: qSlot}, false, true)
	if len(qCalls) != 1 || qCalls[0].ArgsMalformed {
		t.Fatalf("unexpected query decode: %+v", qCalls)
	}
	qCtx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sessionID, ProjectID: testdbseed.DefaultProjectID, ToolCallID: qCalls[0].ID},
		Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
		Turn:     tools.InvocationTurn{TurnOfferedToolNames: []string{"recall"}},
	}
	if _, err := reg.Run(t.Context(), recall.ToolName, qCalls[0].Args, qCtx); err != nil {
		t.Fatalf("non-record recall query blocked by record raw bound: %v", err)
	}

	// 5. Already-decoded caller (RawRecordBytes == 0) still enforces normalized 16 KiB cap.
	directCtx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sessionID, ProjectID: testdbseed.DefaultProjectID, ToolCallID: "call-direct"},
		Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
		Turn: tools.InvocationTurn{
			TurnOfferedToolNames: []string{"recall"},
			RecallViewGrants:     map[string]bool{"worker.history": true},
			TurnRootCount:        1,
			TurnRootCountKnown:   true,
		},
	}
	_, err := reg.Run(t.Context(), recall.ToolName, map[string]any{
		"record": map[string]any{"view": "worker.history", "params": map[string]any{"worker": strings.Repeat("a", recall.MaxRecordPayloadBytes)}},
	}, directCtx)
	var rej *toolrejection.ToolReject
	if !errors.As(err, &rej) || rej.Code != "RECALL_RECORD_INVALID" {
		t.Fatalf("expected RECALL_RECORD_INVALID for already-decoded oversized record, got %v", err)
	}
}

func TestTurnReachRecordAuthorizerStrictIntersection(t *testing.T) {
	if !isLiveOperation("scan_summary") {
		t.Fatal("premise failed: scan_summary must be live on pre-CT10 base")
	}
	if isLiveOperation("source_history") {
		t.Fatal("premise failed: source_history must be retired and absent from live toolcontract")
	}

	dir := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(dir, "store.db"))
	sessionID := "intersection-1"
	testdbseed.InsertSessionWithRoot(t, sqlDB, sessionID, testdbseed.DefaultProjectID, dir)

	reg := tools.NewDefaultRegistry()
	svc := recall.NewService(sqlDB, dir)
	sourceCalls, liveCalls := 0, 0
	testutil.FailErr(t, "bind source.history", BindRecallDomainViews(svc, DomainViewBindings{
		SourceHistory: func(context.Context, map[string]any, tools.ToolContext) (string, error) {
			sourceCalls++
			return `{"mode":"lines","rows":[]}`, nil
		},
	}))
	testutil.FailErr(t, "register scan.summary", svc.RecordRegistry().Register(recall.ViewSpec{
		Name:         "scan.summary",
		Operation:    "scan_summary",
		Description:  "Live pre-CT10 view for strict intersection control.",
		ParamsSchema: map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false},
		Handler: func(context.Context, recall.Caller, map[string]any) (*recall.RecordResult, error) {
			liveCalls++
			return &recall.RecordResult{View: "scan.summary", Status: "ok", Data: map[string]any{"ok": true}}, nil
		},
	}))

	workflowBlocked := false
	svc.SetRecordAuthorizer(TurnReachRecordAuthorizer(svc.RecordRegistry()))
	svc.SetRecordVisibility(func(_ context.Context, _ recall.Caller, view string) bool {
		return !(workflowBlocked && view == "source.history")
	})
	svc.SetRecordOperationGate(func(_ context.Context, _ recall.Caller, view, _ string, _ map[string]any) error {
		if workflowBlocked && view == "source.history" {
			return &recall.ErrRecordDenied{View: view, Reason: "blocked by workflow/resource gate"}
		}
		return nil
	})
	testutil.FailErr(t, "register recall", RegisterRecallTool(reg, svc))

	callView := func(turn tools.InvocationTurn, view string) (string, error) {
		tctx := tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: sessionID, ProjectID: testdbseed.DefaultProjectID},
			Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
			Turn:     turn,
		}
		return reg.Run(t.Context(), recall.ToolName, map[string]any{"record": map[string]any{"view": view}}, tctx)
	}
	assertDenied := func(t *testing.T, label string, turn tools.InvocationTurn, view string) {
		t.Helper()
		helpOut, err := callView(turn, "help")
		testutil.FailErr(t, label+" help", err)
		if strings.Contains(helpOut, `"`+view+`"`) {
			t.Fatalf("%s: help must omit %s, got %s", label, view, helpOut)
		}
		_, err = callView(turn, view)
		var rej *toolrejection.ToolReject
		if !errors.As(err, &rej) || rej.Code != "RECALL_SCOPE_NOT_PERMITTED" {
			t.Fatalf("%s: expected RECALL_SCOPE_NOT_PERMITTED for %s, got %v", label, view, err)
		}
	}

	// 1. Missing-authority negative: unknown reach fails closed even with ViewGrants.
	missingAuth := tools.InvocationTurn{
		RecallViewGrants:   map[string]bool{"scan.summary": true, "source.history": true},
		RecallRecordOnly:   true,
		TurnRootCount:      1,
		TurnRootCountKnown: true,
	}
	assertDenied(t, "missing_authority_live", missingAuth, "scan.summary")
	assertDenied(t, "missing_authority_retired", missingAuth, "source.history")

	// 2. Deferred/unloaded restriction + paired positive controls.
	liveDeferred := tools.InvocationTurn{
		TurnOfferedToolNames: []string{"recall"},
		TurnToolPlan:         toolsurface.Compile([]string{"recall"}, []string{"scan_summary"}),
		RecallViewGrants:     map[string]bool{"scan.summary": true},
		TurnRootCount:        1,
		TurnRootCountKnown:   true,
	}
	assertDenied(t, "live_deferred_unloaded", liveDeferred, "scan.summary")
	liveCallable := tools.InvocationTurn{
		TurnOfferedToolNames: []string{"recall", "scan_summary"},
		TurnToolPlan:         toolsurface.Compile([]string{"recall", "scan_summary"}, nil),
		RecallViewGrants:     map[string]bool{"scan.summary": true},
		TurnRootCount:        1,
		TurnRootCountKnown:   true,
	}
	if _, err := callView(liveCallable, "scan.summary"); err != nil {
		t.Fatalf("live_callable positive failed: %v", err)
	}

	// Post-retirement source.history control: requires callable recall + ViewGrant + roots.
	retiredDeferred := tools.InvocationTurn{
		TurnOfferedToolNames: []string{"request_tools"},
		TurnToolPlan:         toolsurface.Compile([]string{"request_tools"}, []string{"recall"}),
		RecallViewGrants:     map[string]bool{"source.history": true},
		RecallRecordOnly:     true,
		TurnRootCount:        1,
		TurnRootCountKnown:   true,
	}
	assertDenied(t, "retired_recall_deferred", retiredDeferred, "source.history")
	retiredCallable := tools.InvocationTurn{
		TurnOfferedToolNames: []string{"recall"},
		TurnToolPlan:         toolsurface.Compile([]string{"recall"}, nil),
		RecallViewGrants:     map[string]bool{"source.history": true},
		RecallRecordOnly:     true,
		TurnRootCount:        1,
		TurnRootCountKnown:   true,
	}
	if _, err := callView(retiredCallable, "source.history"); err != nil {
		t.Fatalf("retired_callable post-retirement source.history positive failed: %v", err)
	}

	// 3. Rootless restriction: both missing root authority (TurnRootCountKnown=false)
	// and known zero roots fail closed for retired source.history.
	rootlessLive := liveCallable
	rootlessLive.TurnRootCount = 0
	assertDenied(t, "rootless_live", rootlessLive, "scan.summary")

	missingRootRetired := retiredCallable
	missingRootRetired.TurnRootCountKnown = false
	missingRootRetired.TurnRootCount = 0
	assertDenied(t, "missing_root_authority_retired", missingRootRetired, "source.history")

	zeroRootRetired := retiredCallable
	zeroRootRetired.TurnRootCount = 0
	assertDenied(t, "zero_root_retired", zeroRootRetired, "source.history")

	// 4. Workflow/resource gate restriction before help and dispatch + paired positive.
	workflowBlocked = true
	assertDenied(t, "workflow_resource_denied", retiredCallable, "source.history")
	workflowBlocked = false
	if _, err := callView(retiredCallable, "source.history"); err != nil {
		t.Fatalf("workflow_resource positive failed: %v", err)
	}

	// 5. Preserved denied-view and whole-tool gates.
	deniedViewTurn := retiredCallable
	deniedViewTurn.RecallViewDenies = map[string]bool{"source.history": true}
	assertDenied(t, "explicit_view_deny", deniedViewTurn, "source.history")

	wholeDeniedTurn := retiredCallable
	wholeDeniedTurn.RecallExplicitlyDenied = true
	_, err := callView(wholeDeniedTurn, "source.history")
	var rej *toolrejection.ToolReject
	if !errors.As(err, &rej) || rej.Code != "RECALL_SCOPE_NOT_PERMITTED" {
		t.Fatalf("whole_tool_deny expected RECALL_SCOPE_NOT_PERMITTED, got %v", err)
	}
	if liveCalls != 1 || sourceCalls != 2 {
		t.Fatalf("unexpected handler counts: liveCalls=%d (want 1) sourceCalls=%d (want 2)", liveCalls, sourceCalls)
	}
}

func TestNativeRecallRecordOnlyRejectsNonRecordSelectors(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "recall_record_only_native.db")
	dir := t.TempDir()
	svc := recall.NewService(sqlDB, dir)
	testutil.FailErr(t, "bind domain views", BindRecallDomainViews(svc, DomainViewBindings{
		SourceHistory: func(context.Context, map[string]any, tools.ToolContext) (string, error) {
			return `{"mode":"overview","rows":[]}`, nil
		},
	}))
	svc.SetRecordAuthorizer(TurnReachRecordAuthorizer(svc.RecordRegistry()))
	svc.SetRecordOperationGate(func(context.Context, recall.Caller, string, string, map[string]any) error { return nil })
	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register recall", RegisterRecallTool(reg, svc))
	def, ok := reg.Definition(recall.ToolName)
	if !ok {
		t.Fatal("recall tool missing")
	}
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess-rec-only"},
		Turn: tools.InvocationTurn{
			TurnOfferedToolNames: []string{"recall"},
			TurnToolPlan:         toolsurface.Compile([]string{"recall"}, nil),
			RecallViewGrants:     map[string]bool{"source.history": true},
			RecallRecordOnly:     true,
			TurnRootCount:        1,
			TurnRootCountKnown:   true,
		},
	}
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"query", map[string]any{"query": "handle:read#1"}},
		{"history", map[string]any{"history": map[string]any{"through_ord": 1}}},
		{"window", map[string]any{"query": "handle:read#1", "window": map[string]any{"start_line": 1}}},
		{"widen", map[string]any{"query": "handle:read#1", "widen": "project"}},
	} {
		_, err := def.Handler(t.Context(), tc.args, tctx)
		var rej *toolrejection.ToolReject
		if !errors.As(err, &rej) || rej.Code != "RECALL_SCOPE_NOT_PERMITTED" {
			t.Fatalf("%s: expected RECALL_SCOPE_NOT_PERMITTED in record-only mode, got %v", tc.name, err)
		}
	}
	if _, err := def.Handler(t.Context(), map[string]any{"record": map[string]any{"view": "source.history"}}, tctx); err != nil {
		t.Fatalf("record-only positive source.history failed: %v", err)
	}
}
