package native

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/heldcall"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/native/heldtools"
	"github.com/lycaon/lycaon/internal/tools/native/terminal"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/pkg/api"
)

func allowAllRecallGate(context.Context, recall.Caller, string, string, map[string]any) error {
	return nil
}

func TestRecallRecordViewsSideBySideParityAndCanonicalNextRequests(t *testing.T) {
	dir := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(dir, "store.db"))
	sessionID := "coord-parity-1"
	testdbseed.InsertSessionWithRoot(t, sqlDB, sessionID, testdbseed.DefaultProjectID, dir)

	reg := tools.NewDefaultRegistry()

	// Register all 5 legacy standalone readers with deterministic domain payloads
	// and structured errors to verify exact side-by-side parity through recall.
	testutil.FailErr(t, "register held_result", reg.Register("held_result", func(_ context.Context, args map[string]any, _ tools.ToolContext) (string, error) {
		if args["handle"] == "missing-handle" {
			return "", &toolrejection.ToolReject{Code: "HELD_CALL_NOT_FOUND", Retryable: false, Data: map[string]any{"handle": "missing-handle"}}
		}
		return `{"handle":"h-1","tool":"command","state":"settled","elapsed_ms":42,"outcome":"completed","result":{"ok":true}}`, nil
	}))
	testutil.FailErr(t, "register source_history", reg.Register("source_history", func(_ context.Context, _ map[string]any, _ tools.ToolContext) (string, error) {
		return `{"mode":"effects","path":"server.go","effects":[{"ordinal":12,"op":"write"}],"next_before_ordinal":12}`, nil
	}))
	testutil.FailErr(t, "register worker_history", reg.Register("worker_history", func(_ context.Context, args map[string]any, _ tools.ToolContext) (string, error) {
		if _, hasBeforeRound := args["before_round"]; hasBeforeRound {
			return `{"worker":"scout","rounds":[{"ordinal":2}],"before_round":2}`, nil
		}
		return `{"worker":"scout","messages":[{"seq":9,"text":"hi"}],"before":9,"before_round":3}`, nil
	}))
	testutil.FailErr(t, "register read_findings", reg.Register("read_findings", func(_ context.Context, args map[string]any, _ tools.ToolContext) (string, error) {
		if _, hasID := args["finding_id"]; hasID {
			return `{"finding":{"id":7,"title":"Race","body":"details"}}`, nil
		}
		return `{"findings":[{"id":7,"title":"Race"}],"next_after":7,"has_more":true}`, nil
	}))
	testutil.FailErr(t, "register read_review", reg.Register("read_review", func(_ context.Context, args map[string]any, tctx tools.ToolContext) (string, error) {
		if tctx.Identity.ParentSessionID != "" && args["assignment_id"] == "sibling-asg" {
			return "", &toolrejection.ToolReject{Code: "READ_REVIEW_INVALID", Retryable: false, Data: map[string]any{"reason": "assignment belongs to another worker"}}
		}
		return `{"assignments":[{"assignment_id":"asg-1"}],"next_cursor":"cur-2"}`, nil
	}))

	svc := recall.NewService(sqlDB, dir)
	testutil.FailErr(t, "bind views", BindRecallRecordViews(svc, reg))
	svc.SetRecordAuthorizer(TurnReachRecordAuthorizer(svc.RecordRegistry()))
	svc.SetRecordOperationGate(allowAllRecallGate)
	testutil.FailErr(t, "register recall", RegisterRecallTool(reg, svc))

	// All 5 operations are Callable on this turn.
	offered := []string{"recall", "held_result", "source_history", "worker_history", "read_findings", "read_review"}
	plan := toolsurface.Compile(offered, nil)
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sessionID, ProjectID: testdbseed.DefaultProjectID},
		Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
		Turn: tools.InvocationTurn{
			TurnOfferedToolNames: offered,
			TurnToolPlan:         plan,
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
			legacyOut, err := reg.Run(t.Context(), tc.legacyOp, tc.params, tctx)
			testutil.FailErr(t, "legacy "+tc.legacyOp, err)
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
			TurnOfferedToolNames: []string{"recall", "worker_history"},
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

	// Context with frozen toolreach allowing only read_findings as Callable.
	overrideCtx := toolreach.WithRequest(t.Context(), toolreach.Offered([]string{"recall", "read_findings"}))
	_, err = reg.Run(overrideCtx, recall.ToolName, map[string]any{
		"record": map[string]any{"view": "source.history", "params": map[string]any{"mode": "overview"}},
	}, loadableCtx)
	if !errors.As(err, &rej) || rej.Code != recallScopeNotPermitted {
		t.Fatalf("explicitly denied source.history: expected %s, got %v", recallScopeNotPermitted, err)
	}
	out, err := reg.Run(overrideCtx, recall.ToolName, map[string]any{
		"record": map[string]any{"view": "shared.findings", "params": map[string]any{"findings_after": 0}},
	}, loadableCtx)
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
		Turn:     tools.InvocationTurn{TurnOfferedToolNames: []string{"recall", "worker_history"}},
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
	exactCtx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sessionID, ProjectID: testdbseed.DefaultProjectID, ToolCallID: exactCalls[0].ID},
		Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
		Turn:     tools.InvocationTurn{TurnOfferedToolNames: []string{"recall", "worker_history"}},
	}
	if _, err := reg.Run(t.Context(), recall.ToolName, exactCalls[0].Args, exactCtx); err != nil {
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
	outerCtx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sessionID, ProjectID: testdbseed.DefaultProjectID, ToolCallID: outerCalls[0].ID},
		Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
		Turn:     tools.InvocationTurn{TurnOfferedToolNames: []string{"recall", "worker_history"}},
	}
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
				Turn:     tools.InvocationTurn{TurnOfferedToolNames: []string{"recall", "worker_history"}},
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
		Turn:     tools.InvocationTurn{TurnOfferedToolNames: []string{"recall", "worker_history"}},
	}
	_, err := reg.Run(t.Context(), recall.ToolName, map[string]any{
		"record": map[string]any{"view": "worker.history", "params": map[string]any{"worker": strings.Repeat("a", recall.MaxRecordPayloadBytes)}},
	}, directCtx)
	var rej *toolrejection.ToolReject
	if !errors.As(err, &rej) || rej.Code != "RECALL_RECORD_INVALID" {
		t.Fatalf("expected RECALL_RECORD_INVALID for already-decoded oversized record, got %v", err)
	}
}

func TestJobAndTerminalOutputRecallParityAndPolicyMigrationA7(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(dir, "store.db"))
	sessionID := "a7-parity-sess"
	testdbseed.InsertSessionWithRoot(t, sqlDB, sessionID, testdbseed.DefaultProjectID, dir)

	jobReads := 0
	ptyCursor := int64(0)
	reg := tools.NewDefaultRegistry()

	testutil.FailErr(t, "register command_output", reg.Register("command_output", func(_ context.Context, args map[string]any, _ tools.ToolContext) (string, error) {
		jobReads++
		if args["handle"] == "missing-job" {
			return "", &toolrejection.ToolReject{Code: "BACKGROUND_HANDLE_NOT_FOUND", Data: map[string]any{"handle": "missing-job"}}
		}
		return `{"handle":"job-1","cursor":"0","next_cursor":"12","chunks":[{"cursor":0,"stream":"stdout","text":"hello\n"},{"cursor":6,"stream":"stderr","text":"warn!\n"}],"running":true}`, nil
	}))
	testutil.FailErr(t, "register terminal_read", reg.Register("terminal_read", func(_ context.Context, args map[string]any, _ tools.ToolContext) (string, error) {
		if args["id"] == "missing-pty" {
			return "", &toolrejection.ToolReject{Code: "TERMINAL_NOT_FOUND", Data: map[string]any{"id": "missing-pty"}}
		}
		start := ptyCursor
		ptyCursor += 5
		return fmt.Sprintf(`{"id":"pty-1","text":"abcde","bytes_returned":5,"truncated":false,"page_continuation":true,"evicted_bytes":0,"running":true,"start_cursor":%d,"next_cursor":%d,"available_through_cursor":10}`, start, ptyCursor), nil
	}))

	svc := recall.NewService(sqlDB, "")
	svc.SetRecordAuthorizer(TurnReachRecordAuthorizer(svc.RecordRegistry()))
	svc.SetRecordOperationGate(allowAllRecallGate)
	testutil.FailErr(t, "BindRecallRecordViews", BindRecallRecordViews(svc, reg))
	testutil.FailErr(t, "RegisterRecallTool", RegisterRecallTool(reg, svc))

	offered := []string{"recall", "command_output", "terminal_read"}
	plan := toolsurface.Compile(offered, nil)
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sessionID, ProjectID: testdbseed.DefaultProjectID},
		Turn: tools.InvocationTurn{
			TurnOfferedToolNames: offered,
			TurnToolPlan:         plan,
		},
	}
	callCtx := toolreach.WithRequest(ctx, tools.TurnReach(tctx))

	// 1. Help is side-effect-free (must NOT invoke readers or advance PTY cursor).
	helpRaw, err := reg.Run(callCtx, "recall", map[string]any{
		"record": map[string]any{"view": "help", "params": map[string]any{"view": "job.output"}},
	}, tctx)
	testutil.FailErr(t, "recall help job.output", err)
	if jobReads != 0 || ptyCursor != 0 {
		t.Fatalf("help must be side-effect-free: jobReads=%d ptyCursor=%d", jobReads, ptyCursor)
	}
	var helpWrap recall.Result
	testutil.FailErr(t, "decode help result", json.Unmarshal([]byte(helpRaw), &helpWrap))
	if helpWrap.Record == nil || helpWrap.Record.View != "help" {
		t.Fatalf("help record = %+v, want view=help", helpWrap.Record)
	}

	// 2. Side-by-side parity: job.output with numeric 0 and string "0" cursors.
	legacyJobRaw, err := reg.Run(callCtx, "command_output", map[string]any{"handle": "job-1", "cursor": 0}, tctx)
	testutil.FailErr(t, "legacy command_output", err)

	for _, cursorArg := range []any{0, "0"} {
		recRaw, err := reg.Run(callCtx, "recall", map[string]any{
			"record": map[string]any{"view": "job.output", "params": map[string]any{"handle": "job-1", "cursor": cursorArg}},
		}, tctx)
		testutil.FailErr(t, "recall job.output", err)
		var recWrap recall.Result
		testutil.FailErr(t, "decode job.output result", json.Unmarshal([]byte(recRaw), &recWrap))
		recRes := recWrap.Record
		if recRes == nil || recRes.View != "job.output" || recRes.Status != "ok" {
			t.Fatalf("unexpected job.output record result: %+v", recRes)
		}
		var legacyMap any
		testutil.FailErr(t, "decode legacy job", json.Unmarshal([]byte(legacyJobRaw), &legacyMap))
		if !reflect.DeepEqual(recRes.Data, legacyMap) {
			t.Fatalf("job.output parity mismatch (cursor=%v):\ngot:  %#v\nwant: %#v", cursorArg, recRes.Data, legacyMap)
		}
		if recRes.NextRequest == nil || recRes.NextRequest.Record.View != "job.output" || recRes.NextRequest.Record.Params["cursor"] != "12" {
			t.Fatalf("expected canonical next_request with cursor=12, got %+v", recRes.NextRequest)
		}
	}

	// Structured rejection parity for job.output.
	_, err = reg.Run(callCtx, "recall", map[string]any{
		"record": map[string]any{"view": "job.output", "params": map[string]any{"handle": "missing-job", "cursor": 0}},
	}, tctx)
	if rej := toolrejection.AsToolReject(err); rej == nil || rej.Code != "BACKGROUND_HANDLE_NOT_FOUND" {
		t.Fatalf("expected BACKGROUND_HANDLE_NOT_FOUND, got %v", err)
	}

	// 3. Side-by-side parity: terminal.output with integer params and implicit cursor advancement.
	ptyCursor = 0
	recTermRaw, err := reg.Run(callCtx, "recall", map[string]any{
		"record": map[string]any{
			"view":   "terminal.output",
			"params": map[string]any{"id": "pty-1", "idle_ms": 100, "timeout_ms": 1000, "max_bytes": 4096},
		},
	}, tctx)
	testutil.FailErr(t, "recall terminal.output", err)
	if ptyCursor != 5 {
		t.Fatalf("expected terminal.output to dispatch once and advance cursor to 5, got %d", ptyCursor)
	}
	var recTermWrap recall.Result
	testutil.FailErr(t, "decode terminal.output", json.Unmarshal([]byte(recTermRaw), &recTermWrap))
	recTermRes := recTermWrap.Record
	if recTermRes == nil || recTermRes.NextRequest == nil || recTermRes.NextRequest.Record.View != "terminal.output" || recTermRes.NextRequest.Record.Params["id"] != "pty-1" {
		t.Fatalf("expected canonical terminal.output next_request, got %+v", recTermRes)
	}

	// 4. Policy migration: explicit deny on command_output blocks job.output even when recall is allowed.
	regRec := svc.RecordRegistry()
	deniedDecision := recall.ResolveRecordSurface(regRec, recall.RecordPolicyInput{
		RecallAllowed:   true,
		OperationGrants: map[string]bool{"command_output": true, "terminal_read": true},
		OperationDenies: map[string]bool{"command_output": true},
	})
	if deniedDecision.AuthorizedViews["job.output"] {
		t.Fatal("explicit deny on command_output must block job.output")
	}
	if !deniedDecision.AuthorizedViews["terminal.output"] {
		t.Fatal("terminal.output should remain authorized when only command_output is denied")
	}

	// 5. Former reader-only profile (grants command_output without general recall) projects record-only recall.
	readerOnly := recall.ResolveRecordSurface(regRec, recall.RecordPolicyInput{
		RecallAllowed:   false,
		OperationGrants: map[string]bool{"command_output": true},
	})
	if !readerOnly.OfferRecall || !readerOnly.RecordOnly || readerOnly.EvidenceQueryAllowed || readerOnly.HistoryAllowed || readerOnly.WidenAllowed {
		t.Fatalf("expected record-only recall projection, got %+v", readerOnly)
	}
	if !readerOnly.AuthorizedViews["job.output"] || readerOnly.AuthorizedViews["terminal.output"] {
		t.Fatalf("expected only job.output authorized in reader-only projection, got %+v", readerOnly.AuthorizedViews)
	}
}

type parityLiveOutputSink struct {
	dirs map[string]string
}

func (s *parityLiveOutputSink) SessionOutputDir(sessionID string) (string, bool) {
	d, ok := s.dirs[sessionID]
	return d, ok
}

func (s *parityLiveOutputSink) RetainEndedFiles(context.Context, bgprocess.LiveEndedRetention) error {
	return nil
}

func (s *parityLiveOutputSink) MaxSessionBytes() int64 { return 1 << 20 }

func decodeRecallRecordEnvelope(t *testing.T, raw, wantView string) *recall.RecordResult {
	t.Helper()
	var wrap recall.Result
	testutil.FailErr(t, "unmarshal recall.Result", json.Unmarshal([]byte(raw), &wrap))
	if wrap.Record == nil {
		t.Fatalf("recall result missing record envelope: %s", raw)
	}
	if wrap.Record.View != wantView {
		t.Fatalf("record view = %q, want %q (raw=%s)", wrap.Record.View, wantView, raw)
	}
	if wantView != recall.RecordViewHelp && wrap.Record.Status != "ok" {
		t.Fatalf("record status = %q, want ok (raw=%s)", wrap.Record.Status, raw)
	}
	if wrap.Record.Data == nil {
		t.Fatalf("record data is nil for view %q (raw=%s)", wantView, raw)
	}
	return wrap.Record
}

func decodeTerminalReadRecord(t *testing.T, raw string) (terminal.TerminalReadResult, *recall.RecordResult) {
	t.Helper()
	rec := decodeRecallRecordEnvelope(t, raw, "terminal.output")
	payload, err := json.Marshal(rec.Data)
	testutil.FailErr(t, "marshal terminal.output data", err)
	var out terminal.TerminalReadResult
	testutil.FailErr(t, "unmarshal terminal.output payload", json.Unmarshal(payload, &out))
	return out, rec
}

func waitForLiveOutputContains(t *testing.T, outDir, subdir, handle, leaf, want string) ([]byte, bgprocess.LiveOutputStatus) {
	t.Helper()
	dataPath := filepath.Join(outDir, subdir, handle, leaf)
	statusPath := filepath.Join(outDir, subdir, handle, "status.json")
	deadline := time.Now().Add(3 * time.Second)
	for {
		data, dErr := os.ReadFile(dataPath)
		rawStatus, sErr := os.ReadFile(statusPath)
		if dErr == nil && sErr == nil && len(data) > 0 && strings.Contains(string(data), want) {
			var st bgprocess.LiveOutputStatus
			if uErr := json.Unmarshal(rawStatus, &st); uErr == nil && st.Generation > 0 && st.HasOutput {
				if meta, ok := st.Files[leaf]; ok && meta.Bytes == int64(len(data)) {
					return data, st
				}
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s/%s/%s to contain %q (last data=%q, dErr=%v, sErr=%v)", subdir, handle, leaf, want, string(data), dErr, sErr)
		}
		time.Sleep(15 * time.Millisecond)
	}
}

// TestRealJobAndTerminalOutputPreRemovalParityA7 exercises the actual production
// command_output and terminal_read handlers side by side with recall(job.output)
// and recall(terminal.output) on equivalent independent session fixtures before
// standalone reader removal.
func TestRealJobAndTerminalOutputPreRemovalParityA7(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(dir, "store.db"))
	legacySess := "a7-real-legacy"
	recallSess := "a7-real-recall"
	workerSess := "a7-real-worker"
	testdbseed.InsertSessionWithRoot(t, sqlDB, legacySess, testdbseed.DefaultProjectID, dir)
	testdbseed.InsertSession(t, sqlDB, recallSess, testdbseed.DefaultProjectID)
	testdbseed.InsertSession(t, sqlDB, workerSess, testdbseed.DefaultProjectID)

	outLegacy := t.TempDir()
	outRecall := t.TempDir()

	bg := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{})
	bg.Output.SetCaptureProjector(captureprojection.New(&secretmatch.Matcher{}, nil))
	bg.SetLiveOutputSink(&parityLiveOutputSink{dirs: map[string]string{
		legacySess: outLegacy,
		recallSess: outRecall,
	}})
	t.Cleanup(func() { _ = bg.Lifecycle.Close(context.Background()) })

	reg := tools.NewDefaultRegistry()
	cmdOutTool := &command.CommandOutputTool{Registry: bg}
	testutil.FailErr(t, "register command_output", reg.Register("command_output", cmdOutTool.Run))
	testutil.FailErr(t, "register terminal tools", RegisterTerminalSessionTools(reg, bg))

	svc := recall.NewService(sqlDB, "")
	svc.SetRecordAuthorizer(TurnReachRecordAuthorizer(svc.RecordRegistry()))
	svc.SetRecordOperationGate(allowAllRecallGate)
	testutil.FailErr(t, "BindRecallDomainViews", BindRecallDomainViews(svc, DomainViewBindings{
		JobOutput:      cmdOutTool.Run,
		TerminalOutput: terminal.ReadHandler(bg),
	}))
	testutil.FailErr(t, "RegisterRecallTool", RegisterRecallTool(reg, svc))

	offered := []string{"recall", "command_output", "terminal_read", terminal.OpenToolName, terminal.SendToolName, terminal.CloseToolName}
	plan := toolsurface.Compile(offered, nil)
	makeCtx := func(sid, parent string, offer []string, p toolsurface.Plan) (context.Context, tools.ToolContext) {
		tc := tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: sid, ParentSessionID: parent, ProjectID: testdbseed.DefaultProjectID},
			Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
			Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "main", Path: dir, IsPrimary: true}}},
			Turn:     tools.InvocationTurn{TurnOfferedToolNames: offer, TurnToolPlan: p},
		}
		return toolreach.WithRequest(ctx, tools.TurnReach(tc)), tc
	}

	deniedOffered := []string{"recall"}
	deniedPlan := toolsurface.Compile(deniedOffered, nil)

	legacyCtx, legacyTC := makeCtx(legacySess, "", offered, plan)
	recallCtx, recallTC := makeCtx(recallSess, "", offered, plan)
	deniedCtx, deniedTC := makeCtx(recallSess, "", deniedOffered, deniedPlan)
	workerCtx, workerTC := makeCtx(workerSess, recallSess, offered, plan)

	t.Run("job", func(t *testing.T) {
		runRealJobPreRemovalParity(t, ctx, bg, reg, outRecall, legacySess, recallSess, legacyCtx, legacyTC, recallCtx, recallTC, deniedCtx, deniedTC, workerCtx, workerTC)
	})
	t.Run("pty", func(t *testing.T) {
		runRealPTYPreRemovalParity(t, dir, reg, outRecall, legacyCtx, legacyTC, recallCtx, recallTC, deniedCtx, deniedTC, workerCtx, workerTC)
	})
}

func runRealJobPreRemovalParity(
	t *testing.T,
	ctx context.Context,
	bg *bgprocess.Registry,
	reg *tools.DefaultRegistry,
	outRecall, legacySess, recallSess string,
	legacyCtx context.Context, legacyTC tools.ToolContext,
	recallCtx context.Context, recallTC tools.ToolContext,
	deniedCtx context.Context, deniedTC tools.ToolContext,
	workerCtx context.Context, workerTC tools.ToolContext,
) {
	t.Helper()
	// Real background job parity: cursor, approval, passive reads, help, query, exit, isolation.
	startJob := func(sid string) (string, chan struct{}, chan struct{}, chan struct{}) {
		p1 := make(chan struct{})
		rel := make(chan struct{})
		done := make(chan struct{})
		h, err := bg.StartProgram(ctx, bgprocess.ProgramJobSpec{
			SessionID:   sid,
			ProjectID:   testdbseed.DefaultProjectID,
			CommandLine: "parity-job",
			OriginTool:  "command",
			ToolCallID:  "call-" + sid,
			Run: func(_ context.Context, stdout, stderr io.Writer) (bgprocess.ProgramJobResult, error) {
				defer close(done)
				_, _ = io.WriteString(stdout, "line-one\n")
				_, _ = io.WriteString(stderr, "warn-one\n")
				close(p1)
				<-rel
				_, _ = io.WriteString(stdout, "line-two\n")
				return bgprocess.ProgramJobResult{ExitCode: 0}, nil
			},
		})
		testutil.FailErr(t, "StartProgram "+sid, err)
		<-p1
		return h, p1, rel, done
	}

	hLegacy, _, relLegacy, doneLegacy := startJob(legacySess)
	hRecall, _, relRecall, doneRecall := startJob(recallSess)

	// Hold approval pause on both jobs and verify awaiting_approval parity.
	endWaitLegacy := bg.BeginPersonWait(legacySess, hLegacy)
	endWaitRecall := bg.BeginPersonWait(recallSess, hRecall)

	// Synchronize on live publication and REQUIRE successful nonempty reads of
	// output.txt + valid status.json with expected producer markers BEFORE
	// asserting cursor/refusal/exit independence.
	jobFileBytes, jobStatus := waitForLiveOutputContains(t, outRecall, "jobs", hRecall, "output.txt", "warn-one\n")
	if !strings.Contains(string(jobFileBytes), "line-one\n") || jobStatus.State != "live" || !jobStatus.AwaitingApproval {
		t.Fatalf("unexpected live job output/status before structured read: file=%q status=%+v", string(jobFileBytes), jobStatus)
	}
	_, err := reg.Run(recallCtx, "recall", map[string]any{"record": map[string]any{"view": "help", "params": map[string]any{"view": "job.output"}}}, recallTC)
	testutil.FailErr(t, "recall help job.output", err)
	_, err = reg.Run(recallCtx, "recall", map[string]any{"query": hRecall}, recallTC)
	testutil.FailErr(t, "generic recall query", err)

	rawLeg1, err := reg.Run(legacyCtx, "command_output", map[string]any{"handle": hLegacy, "cursor": 0}, legacyTC)
	testutil.FailErr(t, "legacy command_output phase 1", err)
	rawRec1, err := reg.Run(recallCtx, "recall", map[string]any{
		"record": map[string]any{"view": "job.output", "params": map[string]any{"handle": hRecall, "cursor": "0"}},
	}, recallTC)
	testutil.FailErr(t, "recall job.output phase 1", err)

	// Replay control: repeating the exact same (handle, cursor=0) request yields
	// identical chunks and next_cursor idempotently.
	rawRec1Replay, err := reg.Run(recallCtx, "recall", map[string]any{
		"record": map[string]any{"view": "job.output", "params": map[string]any{"handle": hRecall, "cursor": 0}},
	}, recallTC)
	testutil.FailErr(t, "recall job.output phase 1 replay", err)
	if rawRec1Replay != rawRec1 {
		t.Fatalf("job.output replay diverged:\nfirst:  %s\nreplay: %s", rawRec1, rawRec1Replay)
	}

	// Refusal control: turn without command_output reach is explicitly refused.
	_, denyErr := reg.Run(deniedCtx, "recall", map[string]any{
		"record": map[string]any{"view": "job.output", "params": map[string]any{"handle": hRecall, "cursor": 0}},
	}, deniedTC)
	if rej := toolrejection.AsToolReject(denyErr); rej == nil {
		t.Fatalf("expected structured refusal when command_output is not offered, got %v", denyErr)
	}

	var legObj1 map[string]any
	testutil.FailErr(t, "unmarshal leg1", json.Unmarshal([]byte(rawLeg1), &legObj1))
	recRes1 := decodeRecallRecordEnvelope(t, rawRec1, "job.output")
	recObj1, ok := recRes1.Data.(map[string]any)
	if !ok {
		t.Fatalf("job.output phase 1 data type = %T, want map[string]any", recRes1.Data)
	}

	if legObj1["awaiting_approval"] != true || recObj1["awaiting_approval"] != true {
		t.Fatalf("awaiting_approval mismatch: leg=%v rec=%v", legObj1["awaiting_approval"], recObj1["awaiting_approval"])
	}
	if legObj1["next_cursor"] != recObj1["next_cursor"] || !reflect.DeepEqual(legObj1["chunks"], recObj1["chunks"]) {
		t.Fatalf("phase 1 job output parity mismatch:\nleg=%#v\nrec=%#v", legObj1, recObj1)
	}
	if recRes1.NextRequest == nil || recRes1.NextRequest.Record.Params["cursor"] != recObj1["next_cursor"] {
		t.Fatalf("expected canonical next_request cursor=%v, got %+v", recObj1["next_cursor"], recRes1.NextRequest)
	}

	// Worker isolation & stale handle rejection parity.
	_, wErr := reg.Run(workerCtx, "recall", map[string]any{
		"record": map[string]any{"view": "job.output", "params": map[string]any{"handle": hRecall, "cursor": 0}},
	}, workerTC)
	if rej := toolrejection.AsToolReject(wErr); rej == nil || (rej.Code != "COMMAND_OUTPUT_NO_LIVE_JOB" && rej.Code != "BACKGROUND_HANDLE_NOT_FOUND") {
		t.Fatalf("worker must not read parent job handle, got %v", wErr)
	}

	endWaitLegacy()
	endWaitRecall()
	close(relLegacy)
	close(relRecall)
	<-doneLegacy
	<-doneRecall

	// Phase 2: read with exact next_cursor and verify exit delivery parity.
	rawLeg2, err := reg.Run(legacyCtx, "command_output", map[string]any{"handle": hLegacy, "cursor": legObj1["next_cursor"]}, legacyTC)
	testutil.FailErr(t, "legacy command_output phase 2", err)
	rawRec2, err := reg.Run(recallCtx, "recall", map[string]any{
		"record": map[string]any{"view": "job.output", "params": map[string]any{"handle": hRecall, "cursor": recObj1["next_cursor"]}},
	}, recallTC)
	testutil.FailErr(t, "recall job.output phase 2", err)

	var legObj2 map[string]any
	testutil.FailErr(t, "unmarshal leg2", json.Unmarshal([]byte(rawLeg2), &legObj2))
	recRes2 := decodeRecallRecordEnvelope(t, rawRec2, "job.output")
	recObj2, ok := recRes2.Data.(map[string]any)
	if !ok {
		t.Fatalf("job.output phase 2 data type = %T, want map[string]any", recRes2.Data)
	}
	if legObj2["running"] != false || recObj2["running"] != false || legObj2["exit_code"] != recObj2["exit_code"] || legObj2["exit_code"] != float64(0) {
		t.Fatalf("phase 2 exit parity mismatch:\nleg=%#v\nrec=%#v", legObj2, recObj2)
	}
}

func runRealPTYPreRemovalParity(
	t *testing.T,
	dir string,
	reg *tools.DefaultRegistry,
	outRecall string,
	legacyCtx context.Context, legacyTC tools.ToolContext,
	recallCtx context.Context, recallTC tools.ToolContext,
	deniedCtx context.Context, deniedTC tools.ToolContext,
	workerCtx context.Context, workerTC tools.ToolContext,
) {
	t.Helper()
	// --- Part 2: Real PTY parity (pagination, passive file/help/query non-consumption, timeout, exit, stale handle) ---
	if runtime.GOOS == "windows" {
		return
	}
	script := filepath.Join(dir, "pty_parity.sh")
	body := "#!/bin/sh\nhead -c 1500 /dev/zero | tr '\\0' 'P'\nprintf '\\nREADY\\n'\nIFS= read -r line\nprintf 'ECHO:%s\\n' \"$line\"\n"
	testutil.FailErr(t, "write pty parity script", os.WriteFile(script, []byte(body), 0o755))

	openPTY := func(c context.Context, tc tools.ToolContext) terminal.OpenResult {
		raw, err := reg.Run(c, terminal.OpenToolName, map[string]any{"command": script}, tc)
		testutil.FailErr(t, "terminal_open", err)
		var res terminal.OpenResult
		testutil.FailErr(t, "unmarshal terminal_open", json.Unmarshal([]byte(raw), &res))
		if res.OutputPath != "@output/terminals/"+res.ID+"/" {
			t.Fatalf("unexpected output_path = %q", res.OutputPath)
		}
		if res.NextRequest == nil || res.NextRequest.Record.View != "terminal.output" {
			t.Fatalf("expected canonical terminal.output next_request, got %+v", res.NextRequest)
		}
		return res
	}

	ptyLeg := openPTY(legacyCtx, legacyTC)
	defer func() { _, _ = reg.Run(legacyCtx, terminal.CloseToolName, map[string]any{"id": ptyLeg.ID}, legacyTC) }()
	ptyRec := openPTY(recallCtx, recallTC)
	defer func() { _, _ = reg.Run(recallCtx, terminal.CloseToolName, map[string]any{"id": ptyRec.ID}, recallTC) }()

	// Synchronize on live PTY publication and REQUIRE successful nonempty reads
	// of terminal.txt + valid status.json containing READY BEFORE asserting
	// implicit PTY cursor independence.
	ptyFileBytes, ptyStatus := waitForLiveOutputContains(t, outRecall, "terminals", ptyRec.ID, "terminal.txt", "READY")
	if len(ptyFileBytes) < 1500 || ptyStatus.State != "live" || !ptyStatus.Running {
		t.Fatalf("unexpected live PTY output/status before structured read: bytes=%d status=%+v", len(ptyFileBytes), ptyStatus)
	}
	_, err := reg.Run(recallCtx, "recall", map[string]any{"record": map[string]any{"view": "help", "params": map[string]any{"view": "terminal.output"}}}, recallTC)
	testutil.FailErr(t, "recall help terminal.output", err)
	_, err = reg.Run(recallCtx, "recall", map[string]any{"query": ptyRec.ID}, recallTC)
	testutil.FailErr(t, "generic recall query pty", err)
	// Refusal control: unauthorized terminal.output call is refused and must not consume PTY bytes.
	_, denyErr := reg.Run(deniedCtx, "recall", map[string]any{"record": map[string]any{"view": "terminal.output", "params": map[string]any{"id": ptyRec.ID}}}, deniedTC)
	if rej := toolrejection.AsToolReject(denyErr); rej == nil {
		t.Fatalf("expected structured refusal when terminal_read is not offered, got %v", denyErr)
	}

	// Paginated first read (max_bytes=1024) on both independent PTYs.
	rawTLeg1, err := reg.Run(legacyCtx, terminal.ReadToolName, map[string]any{"id": ptyLeg.ID, "idle_ms": 150, "timeout_ms": 2000, "max_bytes": 1024}, legacyTC)
	testutil.FailErr(t, "legacy terminal_read page 1", err)
	rawTRec1, err := reg.Run(recallCtx, "recall", map[string]any{
		"record": map[string]any{"view": "terminal.output", "params": map[string]any{"id": ptyRec.ID, "idle_ms": 150, "timeout_ms": 2000, "max_bytes": 1024}},
	}, recallTC)
	testutil.FailErr(t, "recall terminal.output page 1", err)

	var tLeg1 terminal.TerminalReadResult
	testutil.FailErr(t, "decode tLeg1", json.Unmarshal([]byte(rawTLeg1), &tLeg1))
	tRec1, _ := decodeTerminalReadRecord(t, rawTRec1)

	if tLeg1.StartCursor != 0 || tRec1.StartCursor != 0 {
		t.Fatalf("passive opens/help/query/refusal advanced PTY start_cursor: leg=%d rec=%d", tLeg1.StartCursor, tRec1.StartCursor)
	}
	if !tLeg1.PageContinuation || !tRec1.PageContinuation || tLeg1.BytesReturned != tRec1.BytesReturned {
		t.Fatalf("PTY pagination parity mismatch: leg=(cont=%v bytes=%d) rec=(cont=%v bytes=%d)",
			tLeg1.PageContinuation, tLeg1.BytesReturned, tRec1.PageContinuation, tRec1.BytesReturned)
	}

	// Drain remainder of READY banner on both and verify exactly-once cursor
	// continuation (page 2 starts at page 1's next_cursor, never re-reading page 1).
	rawTLeg2, err := reg.Run(legacyCtx, terminal.ReadToolName, map[string]any{"id": ptyLeg.ID, "idle_ms": 100, "timeout_ms": 2000}, legacyTC)
	testutil.FailErr(t, "legacy drain", err)
	rawTRec2, err := reg.Run(recallCtx, "recall", map[string]any{"record": map[string]any{"view": "terminal.output", "params": map[string]any{"id": ptyRec.ID, "idle_ms": 100, "timeout_ms": 2000}}}, recallTC)
	testutil.FailErr(t, "recall drain", err)
	var tLeg2 terminal.TerminalReadResult
	testutil.FailErr(t, "decode tLeg2", json.Unmarshal([]byte(rawTLeg2), &tLeg2))
	tRec2, _ := decodeTerminalReadRecord(t, rawTRec2)
	if tLeg2.StartCursor != tLeg1.NextCursor || tRec2.StartCursor != tRec1.NextCursor {
		t.Fatalf("PTY cursor did not advance exactly once: leg=(%d->%d) rec=(%d->%d)",
			tLeg1.NextCursor, tLeg2.StartCursor, tRec1.NextCursor, tRec2.StartCursor)
	}

	rawTTimeoutLeg, err := reg.Run(legacyCtx, terminal.ReadToolName, map[string]any{"id": ptyLeg.ID, "idle_ms": 40, "timeout_ms": 80}, legacyTC)
	testutil.FailErr(t, "legacy quiet timeout", err)
	rawTTimeoutRec, err := reg.Run(recallCtx, "recall", map[string]any{"record": map[string]any{"view": "terminal.output", "params": map[string]any{"id": ptyRec.ID, "idle_ms": 40, "timeout_ms": 80}}}, recallTC)
	testutil.FailErr(t, "recall quiet timeout", err)
	var ttLeg terminal.TerminalReadResult
	testutil.FailErr(t, "decode ttLeg", json.Unmarshal([]byte(rawTTimeoutLeg), &ttLeg))
	ttRec, _ := decodeTerminalReadRecord(t, rawTTimeoutRec)
	if !ttLeg.Running || !ttRec.Running || ttLeg.BytesReturned != 0 || ttRec.BytesReturned != 0 {
		t.Fatalf("PTY quiet timeout parity mismatch: leg=%+v rec=%+v", ttLeg, ttRec)
	}

	// Send input -> verify ECHO + explicit exit delivery parity.
	_, err = reg.Run(legacyCtx, terminal.SendToolName, map[string]any{"id": ptyLeg.ID, "input": "bye{Enter}"}, legacyTC)
	testutil.FailErr(t, "legacy send", err)
	_, err = reg.Run(recallCtx, terminal.SendToolName, map[string]any{"id": ptyRec.ID, "input": "bye{Enter}"}, recallTC)
	testutil.FailErr(t, "recall send", err)

	rawTExitLeg, err := reg.Run(legacyCtx, terminal.ReadToolName, map[string]any{"id": ptyLeg.ID, "idle_ms": 150, "timeout_ms": 2000}, legacyTC)
	testutil.FailErr(t, "legacy exit read", err)
	rawTExitRec, err := reg.Run(recallCtx, "recall", map[string]any{"record": map[string]any{"view": "terminal.output", "params": map[string]any{"id": ptyRec.ID, "idle_ms": 150, "timeout_ms": 2000}}}, recallTC)
	testutil.FailErr(t, "recall exit read", err)
	var tExitLeg terminal.TerminalReadResult
	testutil.FailErr(t, "decode tExitLeg", json.Unmarshal([]byte(rawTExitLeg), &tExitLeg))
	tExitRec, _ := decodeTerminalReadRecord(t, rawTExitRec)
	if tExitLeg.Running || tExitRec.Running || tExitLeg.ExitCode == nil || tExitRec.ExitCode == nil || *tExitLeg.ExitCode != 0 || *tExitRec.ExitCode != 0 {
		t.Fatalf("PTY exit status parity mismatch: leg=%+v rec=%+v", tExitLeg, tExitRec)
	}
	if !strings.Contains(tExitLeg.Text, "ECHO:bye") || !strings.Contains(tExitRec.Text, "ECHO:bye") {
		t.Fatalf("PTY exit output mismatch:\nleg=%q\nrec=%q", tExitLeg.Text, tExitRec.Text)
	}

	// Stale / worker-isolated PTY handle returns TERMINAL_NOT_FOUND on both.
	_, staleErr := reg.Run(workerCtx, "recall", map[string]any{"record": map[string]any{"view": "terminal.output", "params": map[string]any{"id": ptyRec.ID}}}, workerTC)
	if rej := toolrejection.AsToolReject(staleErr); rej == nil || rej.Code != "TERMINAL_NOT_FOUND" {
		t.Fatalf("expected TERMINAL_NOT_FOUND for worker-isolated PTY handle, got %v", staleErr)
	}
}

// TestRealOutputReadersAsyncSettlementReplayAndClaimsA7 verifies both:
// (1) in-memory heldcall.Registry retrieval across async settlement
// (held_result / recall(held.call)), and (2) durable production invocation
// receipt persistence and replay by invocation identity via
// invocation.SQLRecorder (SQLite invocation_receipts), proving one dispatch
// and one claim per invocation for real job refusal/exit claims and consuming
// PTY reads after passive @output/ file reads, help, and generic queries.
func TestRealOutputReadersAsyncSettlementReplayAndClaimsA7(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(dir, "async-parity.db"))
	legacySess := "a7-async-legacy"
	recallSess := "a7-async-recall"
	testdbseed.InsertSessionWithRoot(t, sqlDB, legacySess, testdbseed.DefaultProjectID, dir)
	testdbseed.InsertSession(t, sqlDB, recallSess, testdbseed.DefaultProjectID)
	recorder := invocation.NewSQLRecorder(sqlDB)
	freshRecorder := invocation.NewSQLRecorder(sqlDB)

	outLegacy := t.TempDir()
	outRecall := t.TempDir()

	var obsMu sync.Mutex
	exitObs := map[string]*bgprocess.ExitObservation{}
	completedCh := make(chan string, 8)
	bg := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{
		Completed: func(_ context.Context, comp bgprocess.Completion) {
			obsMu.Lock()
			exitObs[comp.Handle] = comp.ExitObservation
			obsMu.Unlock()
			completedCh <- comp.Handle
		},
	})
	bg.Output.SetCaptureProjector(captureprojection.New(&secretmatch.Matcher{}, nil))
	bg.SetLiveOutputSink(&parityLiveOutputSink{dirs: map[string]string{
		legacySess: outLegacy,
		recallSess: outRecall,
	}})
	t.Cleanup(func() { _ = bg.Lifecycle.Close(context.Background()) })

	settledCh := make(chan string, 8)
	held := heldcall.New(nil, func(_, handle string) { settledCh <- handle })
	t.Cleanup(func() { _ = held.Close(context.Background()) })

	var legacyJobDispatches, recallJobDispatches atomic.Int32
	var legacyPTYDispatches, recallPTYDispatches atomic.Int32
	cmdOutTool := &command.CommandOutputTool{Registry: bg}
	ptyReadFn := terminal.ReadHandler(bg)

	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register command_output", reg.Register("command_output", func(c context.Context, a map[string]any, tc tools.ToolContext) (string, error) {
		legacyJobDispatches.Add(1)
		return cmdOutTool.Run(c, a, tc)
	}))
	testutil.FailErr(t, "register terminal tools", RegisterTerminalSessionTools(reg, bg))
	// Wrap terminal_read to count legacy dispatches explicitly.
	testutil.FailErr(t, "override terminal_read", reg.Register(terminal.ReadToolName, func(c context.Context, a map[string]any, tc tools.ToolContext) (string, error) {
		legacyPTYDispatches.Add(1)
		return ptyReadFn(c, a, tc)
	}))
	heldTool := &heldtools.ResultTool{Registry: held}
	testutil.FailErr(t, "register held_result", reg.Register("held_result", heldTool.Run))

	svc := recall.NewService(sqlDB, "")
	svc.SetRecordAuthorizer(TurnReachRecordAuthorizer(svc.RecordRegistry()))
	svc.SetRecordOperationGate(allowAllRecallGate)
	testutil.FailErr(t, "BindRecallDomainViews", BindRecallDomainViews(svc, DomainViewBindings{
		HeldCall: heldTool.Run,
		JobOutput: func(c context.Context, a map[string]any, tc tools.ToolContext) (string, error) {
			recallJobDispatches.Add(1)
			return cmdOutTool.Run(c, a, tc)
		},
		TerminalOutput: func(c context.Context, a map[string]any, tc tools.ToolContext) (string, error) {
			recallPTYDispatches.Add(1)
			return ptyReadFn(c, a, tc)
		},
	}))
	testutil.FailErr(t, "RegisterRecallTool", RegisterRecallTool(reg, svc))

	offered := []string{"recall", "held_result", "command_output", "terminal_read", terminal.OpenToolName, terminal.SendToolName, terminal.CloseToolName}
	plan := toolsurface.Compile(offered, nil)
	makeCtx := func(sid string) (context.Context, tools.ToolContext) {
		tc := tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: sid, ProjectID: testdbseed.DefaultProjectID},
			Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
			Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "main", Path: dir, IsPrimary: true}}},
			Turn:     tools.InvocationTurn{TurnOfferedToolNames: offered, TurnToolPlan: plan},
		}
		return toolreach.WithRequest(ctx, tools.TurnReach(tc)), tc
	}
	legacyCtx, legacyTC := makeCtx(legacySess)
	recallCtx, recallTC := makeCtx(recallSess)

	t.Run("job_async_settlement_and_refusal_exit_claims", func(t *testing.T) {
		runRealJobAsyncSettlementAndClaimsA7(t, ctx, bg, reg, held, recorder, freshRecorder, settledCh, completedCh, &obsMu, exitObs,
			outLegacy, outRecall, legacySess, recallSess, legacyCtx, legacyTC, recallCtx, recallTC,
			&legacyJobDispatches, &recallJobDispatches)
	})
	t.Run("pty_async_settlement_and_one_consumption_replay", func(t *testing.T) {
		runRealPTYAsyncSettlementAndReplayA7(t, dir, reg, held, recorder, freshRecorder, settledCh, outLegacy, outRecall,
			legacySess, recallSess, legacyCtx, legacyTC, recallCtx, recallTC,
			&legacyPTYDispatches, &recallPTYDispatches)
	})
}

func awaitHeldHandles(t *testing.T, settledCh <-chan string, want ...string) []string {
	t.Helper()
	remaining := make(map[string]bool, len(want))
	for _, h := range want {
		remaining[h] = true
	}
	order := make([]string, 0, len(want))
	deadline := time.After(5 * time.Second)
	for len(remaining) > 0 {
		select {
		case got := <-settledCh:
			if remaining[got] {
				delete(remaining, got)
				order = append(order, got)
			}
		case <-deadline:
			t.Fatalf("timed out waiting for held handles %v (remaining=%v)", want, remaining)
		}
	}
	return order
}

func verifyDurableInvocationReceiptReplay(
	t *testing.T,
	ctx context.Context,
	recorder, freshRecorder *invocation.SQLRecorder,
	sessionID, assistantMsgID, toolCallID, toolName, ownerRef string,
	args map[string]any,
) {
	t.Helper()
	contract, ok := toolcontract.Lookup(toolName)
	if !ok {
		t.Fatalf("missing tool contract for %q", toolName)
	}
	receipt, err := recorder.Begin(ctx, invocation.Start{
		ProjectID:          testdbseed.DefaultProjectID,
		SessionID:          sessionID,
		AssistantMessageID: assistantMsgID,
		ToolCallID:         toolCallID,
		ToolName:           toolName,
		Args:               args,
		Contract:           contract,
	})
	testutil.FailErr(t, "begin durable receipt "+toolCallID, err)
	settled, err := recorder.Settle(ctx, receipt.ID, invocation.Settlement{
		Status:       api.InvocationStatusCompleted,
		Invoked:      true,
		EvidenceKind: string(contract.Evidence()),
		EvidenceRef:  "msg-" + toolCallID,
		OwnerRef:     ownerRef,
	})
	testutil.FailErr(t, "settle durable receipt "+toolCallID, err)
	if settled.Status != api.InvocationStatusCompleted || settled.Evidence.OwnerRef != ownerRef {
		t.Fatalf("unexpected settled receipt: %+v", settled)
	}
	// Single-settlement guarantee: a second settlement for the same receipt ID must fail.
	if _, dupErr := recorder.Settle(ctx, receipt.ID, invocation.Settlement{
		Status: api.InvocationStatusError, EvidenceKind: "error",
	}); dupErr == nil {
		t.Fatalf("duplicate settlement succeeded for receipt %q", receipt.ID)
	}
	// Replay lookup via a fresh SQLRecorder reading SQLite by invocation identity.
	unanswered, err := freshRecorder.ListSettledWithoutResultForSession(ctx, sessionID)
	testutil.FailErr(t, "list settled unanswered "+toolCallID, err)
	matched := false
	for _, item := range unanswered {
		if item.Receipt.ID == receipt.ID && item.Receipt.ToolCallID == toolCallID && item.AssistantMessageID == assistantMsgID && item.Receipt.Evidence.OwnerRef == ownerRef {
			matched = true
			break
		}
	}
	if !matched {
		t.Fatalf("fresh SQLRecorder did not replay settled receipt %q (call=%q, owner=%q): %+v", receipt.ID, toolCallID, ownerRef, unanswered)
	}
}

func replayHeldResultMap(t *testing.T, ctx context.Context, reg *tools.DefaultRegistry, tc tools.ToolContext, handle string, viaRecall bool) map[string]any {
	t.Helper()
	var obj map[string]any
	if viaRecall {
		raw, err := reg.Run(ctx, "recall", map[string]any{
			"record": map[string]any{"view": "held.call", "params": map[string]any{"handle": handle}},
		}, tc)
		testutil.FailErr(t, "recall held.call", err)
		rec := decodeRecallRecordEnvelope(t, raw, "held.call")
		m, ok := rec.Data.(map[string]any)
		if !ok {
			t.Fatalf("held.call data type = %T, want map[string]any", rec.Data)
		}
		obj = m
	} else {
		raw, err := reg.Run(ctx, "held_result", map[string]any{"handle": handle}, tc)
		testutil.FailErr(t, "held_result", err)
		testutil.FailErr(t, "decode held_result", json.Unmarshal([]byte(raw), &obj))
	}
	delete(obj, "elapsed_ms")
	return obj
}

func runRealJobAsyncSettlementAndClaimsA7(
	t *testing.T,
	ctx context.Context,
	bg *bgprocess.Registry,
	reg *tools.DefaultRegistry,
	held *heldcall.Registry,
	recorder, freshRecorder *invocation.SQLRecorder,
	settledCh, completedCh <-chan string,
	obsMu *sync.Mutex,
	exitObs map[string]*bgprocess.ExitObservation,
	outLegacy, outRecall, legacySess, recallSess string,
	legacyCtx context.Context, legacyTC tools.ToolContext,
	recallCtx context.Context, recallTC tools.ToolContext,
	legacyDispatches, recallDispatches *atomic.Int32,
) {
	t.Helper()
	startJobWithRefusal := func(sid string) string {
		h, err := bg.StartProgram(ctx, bgprocess.ProgramJobSpec{
			SessionID:   sid,
			ProjectID:   testdbseed.DefaultProjectID,
			CommandLine: "refusal-exit-job",
			OriginTool:  "command",
			ToolCallID:  "call-ref-" + sid,
			Run: func(_ context.Context, stdout, _ io.Writer) (bgprocess.ProgramJobResult, error) {
				_, _ = io.WriteString(stdout, "job-refusal-body\n")
				return bgprocess.ProgramJobResult{
					ExitCode: 0,
					Observation: &confine.Observation{
						Boundary: confine.Boundary{Applied: true},
						Refusals: confine.SandboxRefusals{
							Witness: confine.WitnessKernel,
							Refusals: []confine.SandboxRefusal{{
								Operation: "network-bind",
								Target:    "/tmp/blocked.sock",
								Count:     1,
								Recovery:  confine.RecoverHostExecution,
							}},
						},
					},
				}, nil
			},
		})
		testutil.FailErr(t, "StartProgram "+sid, err)
		return h
	}

	hLegacy := startJobWithRefusal(legacySess)
	hRecall := startJobWithRefusal(recallSess)

	// Wait for both completions to publish ExitObservation.
	seenComp := map[string]bool{}
	for len(seenComp) < 2 {
		select {
		case h := <-completedCh:
			if h == hLegacy || h == hRecall {
				seenComp[h] = true
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for job completions: got %v", seenComp)
		}
	}

	// Passive reads FIRST: require finalized ended output.txt + status.json, help, and generic query.
	for _, tc := range []struct{ dir, h string }{{outLegacy, hLegacy}, {outRecall, hRecall}} {
		data, st := waitForLiveOutputContains(t, tc.dir, "jobs", tc.h, "output.txt", "job-refusal-body\n")
		if len(data) == 0 || st.State != "ended" || st.ExitCode == nil || *st.ExitCode != 0 {
			t.Fatalf("expected finalized ended job view before structured read, got data=%q status=%+v", string(data), st)
		}
	}
	_, err := reg.Run(recallCtx, "recall", map[string]any{"record": map[string]any{"view": "help", "params": map[string]any{"view": "job.output"}}}, recallTC)
	testutil.FailErr(t, "passive help", err)
	_, err = reg.Run(recallCtx, "recall", map[string]any{"query": hRecall}, recallTC)
	testutil.FailErr(t, "passive query", err)

	// Passive reads must NOT claim pending refusal OR pending exit on either job.
	obsMu.Lock()
	legObs, recObs := exitObs[hLegacy], exitObs[hRecall]
	obsMu.Unlock()
	if bg.Output.UnshownRefusals(legacySess, hLegacy) != 1 || bg.Output.UnshownRefusals(recallSess, hRecall) != 1 {
		t.Fatalf("passive reads claimed pending refusal: leg=%d rec=%d",
			bg.Output.UnshownRefusals(legacySess, hLegacy), bg.Output.UnshownRefusals(recallSess, hRecall))
	}
	if legObs == nil || recObs == nil || legObs.Observed() || recObs.Observed() {
		t.Fatalf("passive reads claimed pending exit: leg=%v rec=%v", legObs.Observed(), recObs.Observed())
	}

	// Hold both reader invocations past budget with separate cleanup-safe gates
	// so we exercise deterministic reverse completion (recall settles before legacy).
	legGate, recGate := make(chan struct{}), make(chan struct{})
	closeLeg := sync.OnceFunc(func() { close(legGate) })
	closeRec := sync.OnceFunc(func() { close(recGate) })
	t.Cleanup(func() { closeLeg(); closeRec() })

	legHeld, err := held.Run(ctx, heldcall.Spec{
		ProjectID: testdbseed.DefaultProjectID, SessionID: legacySess, Tool: "command_output", ArgsDigest: "leg-job", Budget: 15 * time.Millisecond,
	}, func(_ context.Context) heldcall.Settled {
		<-legGate
		raw, runErr := reg.Run(legacyCtx, "command_output", map[string]any{"handle": hLegacy, "cursor": 0}, legacyTC)
		if runErr != nil {
			return heldcall.Settled{Tool: "command_output", Content: runErr.Error(), Outcome: api.ToolResultOutcomeError}
		}
		return heldcall.Settled{Tool: "command_output", Content: raw, Outcome: api.ToolResultOutcomeCompleted}
	})
	testutil.FailErr(t, "hold legacy command_output", err)
	recHeld, err := held.Run(ctx, heldcall.Spec{
		ProjectID: testdbseed.DefaultProjectID, SessionID: recallSess, Tool: "recall", ArgsDigest: "rec-job", Budget: 15 * time.Millisecond,
	}, func(_ context.Context) heldcall.Settled {
		<-recGate
		raw, runErr := reg.Run(recallCtx, "recall", map[string]any{
			"record": map[string]any{"view": "job.output", "params": map[string]any{"handle": hRecall, "cursor": "0"}},
		}, recallTC)
		if runErr != nil {
			return heldcall.Settled{Tool: "recall", Content: runErr.Error(), Outcome: api.ToolResultOutcomeError}
		}
		return heldcall.Settled{Tool: "recall", Content: raw, Outcome: api.ToolResultOutcomeCompleted}
	})
	testutil.FailErr(t, "hold recall job.output", err)
	if legHeld.Handle == "" || recHeld.Handle == "" {
		t.Fatalf("expected both calls to detach into held handles: leg=%+v rec=%+v", legHeld, recHeld)
	}

	// Deterministic reverse completion: recall settles first, then legacy.
	closeRec()
	firstOrder := awaitHeldHandles(t, settledCh, recHeld.Handle)
	closeLeg()
	secondOrder := awaitHeldHandles(t, settledCh, legHeld.Handle)
	if len(firstOrder) != 1 || firstOrder[0] != recHeld.Handle || len(secondOrder) != 1 || secondOrder[0] != legHeld.Handle {
		t.Fatalf("unexpected reverse settlement order: first=%v second=%v", firstOrder, secondOrder)
	}

	// In-memory heldcall.Registry retrieval via held_result & recall(held.call).
	legR1 := replayHeldResultMap(t, legacyCtx, reg, legacyTC, legHeld.Handle, false)
	legR2 := replayHeldResultMap(t, legacyCtx, reg, legacyTC, legHeld.Handle, true)
	recR1 := replayHeldResultMap(t, recallCtx, reg, recallTC, recHeld.Handle, true)
	recR2 := replayHeldResultMap(t, recallCtx, reg, recallTC, recHeld.Handle, false)

	if !reflect.DeepEqual(legR1, legR2) || !reflect.DeepEqual(recR1, recR2) {
		t.Fatalf("in-memory heldcall retrieval diverged:\nleg1=%#v\nleg2=%#v\nrec1=%#v\nrec2=%#v", legR1, legR2, recR1, recR2)
	}
	if legR1["state"] != "settled" || recR1["state"] != "settled" || legR1["outcome"] != "completed" || recR1["outcome"] != "completed" {
		t.Fatalf("unexpected settled states: leg=%#v rec=%#v", legR1, recR1)
	}
	legResultJSON, err := json.Marshal(legR1["result"])
	testutil.FailErr(t, "marshal leg job replay result", err)
	recResultJSON, err := json.Marshal(recR1["result"])
	testutil.FailErr(t, "marshal rec job replay result", err)
	if !strings.Contains(string(legResultJSON), "network-bind") || !strings.Contains(string(recResultJSON), "network-bind") {
		t.Fatalf("held job result missing refusal payload:\nleg=%s\nrec=%s", legResultJSON, recResultJSON)
	}
	// Durable SQLite invocation receipt persistence & replay by invocation identity.
	verifyDurableInvocationReceiptReplay(t, ctx, recorder, freshRecorder, legacySess, "asst-leg-job", "call-leg-job", "command_output", hLegacy, map[string]any{"handle": hLegacy, "cursor": 0})
	verifyDurableInvocationReceiptReplay(t, ctx, recorder, freshRecorder, recallSess, "asst-rec-job", "call-rec-job", "recall", hRecall, map[string]any{"record": map[string]any{"view": "job.output", "params": map[string]any{"handle": hRecall, "cursor": "0"}}})

	// Prove ONE dispatch and ONE claim per invocation across both in-memory & durable replay.
	if legacyDispatches.Load() != 1 || recallDispatches.Load() != 1 {
		t.Fatalf("expected exactly 1 dispatch per invocation: leg=%d rec=%d", legacyDispatches.Load(), recallDispatches.Load())
	}
	if bg.Output.UnshownRefusals(legacySess, hLegacy) != 0 || bg.Output.UnshownRefusals(recallSess, hRecall) != 0 {
		t.Fatalf("expected refusal claimed exactly once: leg=%d rec=%d",
			bg.Output.UnshownRefusals(legacySess, hLegacy), bg.Output.UnshownRefusals(recallSess, hRecall))
	}
	if !legObs.Observed() || !recObs.Observed() {
		t.Fatalf("expected exit claimed exactly once: leg=%v rec=%v", legObs.Observed(), recObs.Observed())
	}
}

func runRealPTYAsyncSettlementAndReplayA7(
	t *testing.T,
	dir string,
	reg *tools.DefaultRegistry,
	held *heldcall.Registry,
	recorder, freshRecorder *invocation.SQLRecorder,
	settledCh <-chan string,
	outLegacy, outRecall, legacySess, recallSess string,
	legacyCtx context.Context, legacyTC tools.ToolContext,
	recallCtx context.Context, recallTC tools.ToolContext,
	legacyDispatches, recallDispatches *atomic.Int32,
) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return
	}
	script := filepath.Join(dir, "pty_async_replay.sh")
	body := "#!/bin/sh\nprintf 'BOOT\\n'\nIFS= read -r _\nprintf 'ASYNC_PTY_READY\\n'\n"
	testutil.FailErr(t, "write async pty script", os.WriteFile(script, []byte(body), 0o755))

	openPTY := func(c context.Context, tc tools.ToolContext) terminal.OpenResult {
		raw, err := reg.Run(c, terminal.OpenToolName, map[string]any{"command": script}, tc)
		testutil.FailErr(t, "terminal_open", err)
		var res terminal.OpenResult
		testutil.FailErr(t, "unmarshal terminal_open", json.Unmarshal([]byte(raw), &res))
		return res
	}
	ptyLeg := openPTY(legacyCtx, legacyTC)
	defer func() { _, _ = reg.Run(legacyCtx, terminal.CloseToolName, map[string]any{"id": ptyLeg.ID}, legacyTC) }()
	ptyRec := openPTY(recallCtx, recallTC)
	defer func() { _, _ = reg.Run(recallCtx, terminal.CloseToolName, map[string]any{"id": ptyRec.ID}, recallTC) }()

	// Passive reads FIRST: require live terminal.txt + status.json with BOOT, help, and generic query.
	for _, tc := range []struct{ dir, id string }{{outLegacy, ptyLeg.ID}, {outRecall, ptyRec.ID}} {
		data, st := waitForLiveOutputContains(t, tc.dir, "terminals", tc.id, "terminal.txt", "BOOT")
		if len(data) == 0 || st.State != "live" || !st.Running {
			t.Fatalf("unexpected live PTY view before async read: data=%q status=%+v", string(data), st)
		}
	}
	_, err := reg.Run(recallCtx, "recall", map[string]any{"record": map[string]any{"view": "help", "params": map[string]any{"view": "terminal.output"}}}, recallTC)
	testutil.FailErr(t, "passive help pty", err)
	_, err = reg.Run(recallCtx, "recall", map[string]any{"query": ptyRec.ID}, recallTC)
	testutil.FailErr(t, "passive query pty", err)

	// Hold both PTY readers past budget (idle_ms=150 > 20ms budget) so they settle asynchronously.
	legHeld, err := held.Run(t.Context(), heldcall.Spec{
		ProjectID: testdbseed.DefaultProjectID, SessionID: legacySess, Tool: terminal.ReadToolName, ArgsDigest: "leg-pty", Budget: 20 * time.Millisecond,
	}, func(_ context.Context) heldcall.Settled {
		raw, runErr := reg.Run(legacyCtx, terminal.ReadToolName, map[string]any{"id": ptyLeg.ID, "idle_ms": 150, "timeout_ms": 3000}, legacyTC)
		if runErr != nil {
			return heldcall.Settled{Tool: terminal.ReadToolName, Content: runErr.Error(), Outcome: api.ToolResultOutcomeError}
		}
		return heldcall.Settled{Tool: terminal.ReadToolName, Content: raw, Outcome: api.ToolResultOutcomeCompleted}
	})
	testutil.FailErr(t, "hold legacy terminal_read", err)
	recHeld, err := held.Run(t.Context(), heldcall.Spec{
		ProjectID: testdbseed.DefaultProjectID, SessionID: recallSess, Tool: "recall", ArgsDigest: "rec-pty", Budget: 20 * time.Millisecond,
	}, func(_ context.Context) heldcall.Settled {
		raw, runErr := reg.Run(recallCtx, "recall", map[string]any{
			"record": map[string]any{"view": "terminal.output", "params": map[string]any{"id": ptyRec.ID, "idle_ms": 150, "timeout_ms": 3000}},
		}, recallTC)
		if runErr != nil {
			return heldcall.Settled{Tool: "recall", Content: runErr.Error(), Outcome: api.ToolResultOutcomeError}
		}
		return heldcall.Settled{Tool: "recall", Content: raw, Outcome: api.ToolResultOutcomeCompleted}
	})
	testutil.FailErr(t, "hold recall terminal.output", err)
	if legHeld.Handle == "" || recHeld.Handle == "" {
		t.Fatalf("expected both PTY reads to detach into held handles: leg=%+v rec=%+v", legHeld, recHeld)
	}

	// Trigger recall PTY first, then legacy PTY, and await both in either order under one deadline.
	_, err = reg.Run(recallCtx, terminal.SendToolName, map[string]any{"id": ptyRec.ID, "input": "go{Enter}"}, recallTC)
	testutil.FailErr(t, "recall pty send", err)
	_, err = reg.Run(legacyCtx, terminal.SendToolName, map[string]any{"id": ptyLeg.ID, "input": "go{Enter}"}, legacyTC)
	testutil.FailErr(t, "legacy pty send", err)

	awaitHeldHandles(t, settledCh, legHeld.Handle, recHeld.Handle)

	// In-memory heldcall.Registry retrieval via held_result & recall(held.call).
	legR1 := replayHeldResultMap(t, legacyCtx, reg, legacyTC, legHeld.Handle, false)
	legR2 := replayHeldResultMap(t, legacyCtx, reg, legacyTC, legHeld.Handle, true)
	recR1 := replayHeldResultMap(t, recallCtx, reg, recallTC, recHeld.Handle, true)
	recR2 := replayHeldResultMap(t, recallCtx, reg, recallTC, recHeld.Handle, false)
	if !reflect.DeepEqual(legR1, legR2) || !reflect.DeepEqual(recR1, recR2) {
		t.Fatalf("in-memory heldcall PTY retrieval diverged:\nleg1=%#v\nleg2=%#v\nrec1=%#v\nrec2=%#v", legR1, legR2, recR1, recR2)
	}
	// Durable SQLite invocation receipt persistence & replay by invocation identity.
	verifyDurableInvocationReceiptReplay(t, t.Context(), recorder, freshRecorder, legacySess, "asst-leg-pty", "call-leg-pty", terminal.ReadToolName, ptyLeg.ID, map[string]any{"id": ptyLeg.ID, "idle_ms": 150, "timeout_ms": 3000})
	verifyDurableInvocationReceiptReplay(t, t.Context(), recorder, freshRecorder, recallSess, "asst-rec-pty", "call-rec-pty", "recall", ptyRec.ID, map[string]any{"record": map[string]any{"view": "terminal.output", "params": map[string]any{"id": ptyRec.ID, "idle_ms": 150, "timeout_ms": 3000}}})
	if legacyDispatches.Load() != 1 || recallDispatches.Load() != 1 {
		t.Fatalf("expected exactly 1 PTY dispatch before follow-up read: leg=%d rec=%d", legacyDispatches.Load(), recallDispatches.Load())
	}

	// Decode settled TerminalReadResult from both and assert StartCursor==0 + ASYNC_PTY_READY + exit 0.
	legBytes, err := json.Marshal(legR1["result"])
	testutil.FailErr(t, "marshal leg pty result", err)
	var legRes terminal.TerminalReadResult
	testutil.FailErr(t, "unmarshal leg pty result", json.Unmarshal(legBytes, &legRes))
	recWrapBytes, err := json.Marshal(recR1["result"])
	testutil.FailErr(t, "marshal rec pty wrap", err)
	recRes, _ := decodeTerminalReadRecord(t, string(recWrapBytes))
	if legRes.StartCursor != 0 || recRes.StartCursor != 0 || legRes.NextCursor == 0 || recRes.NextCursor == 0 {
		t.Fatalf("unexpected settled PTY cursors: leg=(%d->%d) rec=(%d->%d)", legRes.StartCursor, legRes.NextCursor, recRes.StartCursor, recRes.NextCursor)
	}
	if !strings.Contains(legRes.Text, "ASYNC_PTY_READY") || !strings.Contains(recRes.Text, "ASYNC_PTY_READY") || legRes.Running || recRes.Running {
		t.Fatalf("unexpected settled PTY output/state: leg=%+v rec=%+v", legRes, recRes)
	}

	// Follow-up fresh read proves one-consumption: starts at settled NextCursor with 0 bytes returned.
	rawFollowLeg, err := reg.Run(legacyCtx, terminal.ReadToolName, map[string]any{"id": ptyLeg.ID, "idle_ms": 50, "timeout_ms": 500}, legacyTC)
	testutil.FailErr(t, "legacy follow-up read", err)
	rawFollowRec, err := reg.Run(recallCtx, "recall", map[string]any{"record": map[string]any{"view": "terminal.output", "params": map[string]any{"id": ptyRec.ID, "idle_ms": 50, "timeout_ms": 500}}}, recallTC)
	testutil.FailErr(t, "recall follow-up read", err)
	var followLeg terminal.TerminalReadResult
	testutil.FailErr(t, "decode followLeg", json.Unmarshal([]byte(rawFollowLeg), &followLeg))
	followRec, _ := decodeTerminalReadRecord(t, rawFollowRec)
	if followLeg.StartCursor != legRes.NextCursor || followRec.StartCursor != recRes.NextCursor || followLeg.BytesReturned != 0 || followRec.BytesReturned != 0 {
		t.Fatalf("PTY async replay double-consumed or failed to advance once: leg=(%d->%d, bytes=%d) rec=(%d->%d, bytes=%d)",
			legRes.NextCursor, followLeg.StartCursor, followLeg.BytesReturned, recRes.NextCursor, followRec.StartCursor, followRec.BytesReturned)
	}
}
