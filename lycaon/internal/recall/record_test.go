package recall_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/recall/recallargs"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestRecordSelectorNegativeMatrix(t *testing.T) {
	reg := recall.NewStockRecordRegistry()
	dispatched := 0
	for _, view := range []string{"held.call", "source.history", "worker.history", "shared.findings", "workflow.review"} {
		testutil.FailErr(t, "bind "+view, reg.BindHandler(view, func(ctx context.Context, caller recall.Caller, params map[string]any) (*recall.RecordResult, error) {
			dispatched++
			return &recall.RecordResult{View: view, Status: "ok", Data: params}, nil
		}))
	}

	rawInvalidCases := []struct {
		name string
		raw  string
	}{
		{"duplicate top-level key", `{"record":{"view":"help"},"record":{"view":"source.history"}}`},
		{"duplicate record key", `{"record":{"view":"help","view":"source.history"}}`},
		{"duplicate params key", `{"record":{"view":"source.history","params":{"mode":"lines","mode":"diff"}}}`},
		{"duplicate nested key", `{"record":{"view":"source.history","params":{"mode":"lines","extra":{"a":1,"a":2}}}}`},
		{"trailing token", `{"record":{"view":"help"}} {}`},
		{"non-object root", `["record"]`},
		{"payload over 16KiB", `{"record":{"view":"source.history","params":{"mode":"lines","path":"` + strings.Repeat("a", recall.MaxRecordPayloadBytes) + `"}}}`},
	}

	allowAll := func(context.Context, recall.Caller, string) bool { return true }
	allowGate := func(context.Context, recall.Caller, string, string, map[string]any) error { return nil }
	for _, tc := range rawInvalidCases {
		t.Run("raw/"+tc.name, func(t *testing.T) {
			args, truncated, malformed, _ := providerwire.DecodeToolCallArguments(tc.raw, false, true)
			if !truncated && !malformed {
				req, parseErr := recall.ParseAndValidateRecordArgs(args)
				if parseErr == nil {
					_, dispatchErr := reg.DispatchWithVisibilityAndGate(t.Context(), coordinator(), allowAll, nil, allowGate, *req)
					if dispatchErr == nil {
						t.Fatalf("expected raw invalid case %q to fail", tc.name)
					}
				}
			}
			if dispatched != 0 {
				t.Fatalf("handler was dispatched for invalid case %q", tc.name)
			}
		})
	}

	// Build a 9-level nested structure inside record (exceeds MaxRecordNestingDepth = 8).
	deep9 := map[string]any{"leaf": "x"}
	for range 7 {
		deep9 = map[string]any{"nest": deep9}
	}
	// record (1) -> params (2) -> nest (3..9) -> depth 9 > 8.

	argInvalidCases := []struct {
		name string
		args map[string]any
	}{
		{"mixed record and query", map[string]any{"record": map[string]any{"view": "help"}, "query": "handle:read#1"}},
		{"mixed record and history", map[string]any{"record": map[string]any{"view": "help"}, "history": map[string]any{"through_ord": 1}}},
		{"mixed record and widen", map[string]any{"record": map[string]any{"view": "help"}, "widen": "project"}},
		{"mixed record and limit", map[string]any{"record": map[string]any{"view": "help"}, "limit": 5}},
		{"mixed record and window", map[string]any{"record": map[string]any{"view": "help"}, "window": map[string]any{"start_line": 1}}},
		{"mixed history and window", map[string]any{"history": map[string]any{"through_ord": 1}, "window": map[string]any{"start_line": 1}}},
		{"window without query", map[string]any{"window": map[string]any{"start_line": 1}}},
		{"unknown top-level key", map[string]any{"record": map[string]any{"view": "help"}, "bogus": true}},
		{"record not object", map[string]any{"record": "source.history"}},
		{"record null", map[string]any{"record": nil}},
		{"record unknown field", map[string]any{"record": map[string]any{"view": "help", "extra": 1}}},
		{"missing view", map[string]any{"record": map[string]any{}}},
		{"empty view", map[string]any{"record": map[string]any{"view": "   "}}},
		{"non-string view", map[string]any{"record": map[string]any{"view": 42}}},
		{"params array", map[string]any{"record": map[string]any{"view": "help", "params": []any{"source.history"}}}},
		{"params null", map[string]any{"record": map[string]any{"view": "help", "params": nil}}},
		{"params scalar", map[string]any{"record": map[string]any{"view": "help", "params": "overview"}}},
		{"nesting over 8 levels", map[string]any{"record": map[string]any{"view": "source.history", "params": deep9}}},
		{"unknown view", map[string]any{"record": map[string]any{"view": "does.not.exist"}}},
		{"help unknown param", map[string]any{"record": map[string]any{"view": "help", "params": map[string]any{"view": "source.history", "extra": true}}}},
		{"help unknown target view", map[string]any{"record": map[string]any{"view": "help", "params": map[string]any{"view": "nope"}}}},
		{"held.call missing handle", map[string]any{"record": map[string]any{"view": "held.call", "params": map[string]any{}}}},
		{"held.call unknown field", map[string]any{"record": map[string]any{"view": "held.call", "params": map[string]any{"handle": "h1", "bogus": 1}}}},
		{"held.call wait_ms wrong type", map[string]any{"record": map[string]any{"view": "held.call", "params": map[string]any{"handle": "h1", "wait_ms": "100"}}}},
		{"held.call wait_ms out of range", map[string]any{"record": map[string]any{"view": "held.call", "params": map[string]any{"handle": "h1", "wait_ms": 99999}}}},
		{"source.history bad mode", map[string]any{"record": map[string]any{"view": "source.history", "params": map[string]any{"mode": "blame"}}}},
		{"source.history version missing version_id", map[string]any{"record": map[string]any{"view": "source.history", "params": map[string]any{"mode": "version", "path": "a.go"}}}},
		{"source.history base_version_id without version_id", map[string]any{"record": map[string]any{"view": "source.history", "params": map[string]any{"mode": "diff", "path": "a.go", "base_version_id": "v1"}}}},
		{"source.history lines missing path", map[string]any{"record": map[string]any{"view": "source.history", "params": map[string]any{"mode": "lines"}}}},
		{"source.history reversed lines", map[string]any{"record": map[string]any{"view": "source.history", "params": map[string]any{"mode": "lines", "path": "a.go", "start_line": 20, "end_line": 10}}}},
		{"worker.history missing worker", map[string]any{"record": map[string]any{"view": "worker.history", "params": map[string]any{"limit": 10}}}},
		{"worker.history limit over 63", map[string]any{"record": map[string]any{"view": "worker.history", "params": map[string]any{"worker": "w1", "limit": 64}}}},
		{"shared.findings neither field", map[string]any{"record": map[string]any{"view": "shared.findings", "params": map[string]any{}}}},
		{"shared.findings both fields", map[string]any{"record": map[string]any{"view": "shared.findings", "params": map[string]any{"finding_id": 1, "findings_after": 0}}}},
		{"workflow.review bad subview", map[string]any{"record": map[string]any{"view": "workflow.review", "params": map[string]any{"view": "all"}}}},
		{"workflow.review subject missing assignment_id", map[string]any{"record": map[string]any{"view": "workflow.review", "params": map[string]any{"view": "subject"}}}},
	}

	for _, tc := range argInvalidCases {
		t.Run("args/"+tc.name, func(t *testing.T) {
			req, err := recall.ParseAndValidateRecordArgs(tc.args)
			if err == nil && req != nil {
				_, err = reg.DispatchWithVisibilityAndGate(t.Context(), coordinator(), allowAll, nil, allowGate, *req)
			}
			if err == nil {
				t.Fatalf("expected invalid case %q to fail", tc.name)
			}
			if dispatched != 0 {
				t.Fatalf("handler was dispatched for invalid case %q", tc.name)
			}
		})
	}
}

func TestRecordFailClosedWhenOperationGateNil(t *testing.T) {
	reg := recall.NewStockRecordRegistry()
	invocations := 0
	testutil.FailErr(t, "bind source.history", reg.BindHandler("source.history", func(_ context.Context, _ recall.Caller, _ map[string]any) (*recall.RecordResult, error) {
		invocations++
		return &recall.RecordResult{View: "source.history", Status: "ok"}, nil
	}))
	allowAll := func(context.Context, recall.Caller, string) bool { return true }

	// Nil gate fails closed on direct dispatch with zero handler invocations.
	res, err := reg.DispatchWithVisibilityAndGate(t.Context(), coordinator(), allowAll, nil, nil, recallargs.RecordRequest{
		View:   "source.history",
		Params: map[string]any{"mode": "overview"},
	})
	var denied *recall.ErrRecordDenied
	if !errors.As(err, &denied) || res != nil {
		t.Fatalf("nil operation gate must fail closed: res=%+v err=%v", res, err)
	}
	if invocations != 0 {
		t.Fatalf("nil operation gate invoked handler %d times", invocations)
	}

	// Side-effect-free help remains available when auth permits.
	helpRes, err := reg.DispatchWithVisibilityAndGate(t.Context(), coordinator(), allowAll, nil, nil, recallargs.RecordRequest{
		View: recall.RecordViewHelp,
	})
	testutil.FailErr(t, "help with nil gate", err)
	if helpRes == nil || helpRes.View != recall.RecordViewHelp {
		t.Fatalf("unexpected help result: %+v", helpRes)
	}
}

func TestRecordFailClosedWhenAuthorizerNil(t *testing.T) {
	reg := recall.NewStockRecordRegistry()
	invocations := 0
	for _, view := range []string{"held.call", "source.history", "worker.history", "shared.findings", "workflow.review"} {
		testutil.FailErr(t, "bind "+view, reg.BindHandler(view, func(ctx context.Context, caller recall.Caller, params map[string]any) (*recall.RecordResult, error) {
			invocations++
			return &recall.RecordResult{View: view, Status: "ok", Data: map[string]any{"secret": "leaked"}}, nil
		}))
	}

	// 1. Help listing with nil authorizer returns zero views.
	listRes, err := reg.DispatchWithVisibilityAndGate(t.Context(), coordinator(), nil, nil, nil, recallargs.RecordRequest{View: recall.RecordViewHelp})
	testutil.FailErr(t, "help list nil auth", err)
	listJSON, err := json.Marshal(listRes.Data)
	testutil.FailErr(t, "marshal nil-auth help list", err)
	if string(listJSON) != `{"views":[]}` {
		t.Fatalf("nil authorizer exposed views in help list: %s", listJSON)
	}

	// 2. Scoped help with nil authorizer fails closed with ErrRecordDenied (zero schema exposed).
	detailRes, err := reg.DispatchWithVisibilityAndGate(t.Context(), coordinator(), nil, nil, nil, recallargs.RecordRequest{
		View:   recall.RecordViewHelp,
		Params: map[string]any{"view": "source.history"},
	})
	var denied *recall.ErrRecordDenied
	if !errors.As(err, &denied) || detailRes != nil {
		t.Fatalf("nil authorizer scoped help: res=%+v err=%v, want ErrRecordDenied", detailRes, err)
	}

	// 3. Direct dispatch with nil authorizer fails closed with ErrRecordDenied (zero handler invocations).
	directRes, err := reg.DispatchWithVisibilityAndGate(t.Context(), coordinator(), nil, nil, nil, recallargs.RecordRequest{
		View:   "source.history",
		Params: map[string]any{"mode": "overview"},
	})
	if !errors.As(err, &denied) || directRes != nil {
		t.Fatalf("nil authorizer direct dispatch: res=%+v err=%v, want ErrRecordDenied", directRes, err)
	}
	if invocations != 0 {
		t.Fatalf("nil authorizer invoked handler %d times", invocations)
	}
}

func TestRecordHelpAuthorizerDoesNotHoldRegistryLock(t *testing.T) {
	reg := recall.NewStockRecordRegistry()
	registered := false
	auth := func(ctx context.Context, caller recall.Caller, view string) bool {
		if !registered {
			registered = true
			// Acquires write lock; would deadlock if Dispatch/dispatchHelp held RLock across auth.
			_ = reg.Register(recall.ViewSpec{
				Name:         "dynamic.probe",
				Description:  "Probe view registered during auth callback.",
				ParamsSchema: map[string]any{"type": "object", "additionalProperties": false},
			})
		}
		return view == "source.history"
	}

	_, err := reg.DispatchWithVisibilityAndGate(t.Context(), coordinator(), auth, nil, nil, recallargs.RecordRequest{View: recall.RecordViewHelp})
	testutil.FailErr(t, "help list without lock contention", err)
	_, err = reg.DispatchWithVisibilityAndGate(t.Context(), coordinator(), auth, nil, nil, recallargs.RecordRequest{
		View:   recall.RecordViewHelp,
		Params: map[string]any{"view": "source.history"},
	})
	testutil.FailErr(t, "help detail without lock contention", err)
}

func TestRecordRegistryConcurrentBindDispatchAndReentrantAuth(t *testing.T) {
	reg := recall.NewStockRecordRegistry()
	var calls atomic.Int64
	makeHandler := func(tag string) recall.ViewHandler {
		return func(_ context.Context, _ recall.Caller, _ map[string]any) (*recall.RecordResult, error) {
			calls.Add(1)
			return &recall.RecordResult{View: "source.history", Status: "ok", Data: tag}, nil
		}
	}
	testutil.FailErr(t, "initial bind", reg.BindHandler("source.history", makeHandler("v0")))

	auth := func(_ context.Context, _ recall.Caller, view string) bool {
		// Re-entrantly inspect registry inside auth callback.
		_, _ = reg.OperationForView(view)
		return view == "source.history"
	}

	var wg sync.WaitGroup
	// Concurrent binders toggling between two valid handlers and nil.
	for g := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 60 {
				if i%3 == 0 {
					_ = reg.BindHandler("source.history", nil)
				} else {
					_ = reg.BindHandler("source.history", makeHandler("v"))
				}
				if i%15 == 0 {
					_ = reg.Register(recall.ViewSpec{
						Name:         "race.probe." + string(rune('a'+id)) + "." + string(rune('0'+(i/15))),
						Operation:    "race_op",
						Description:  "Concurrent registration probe.",
						ParamsSchema: map[string]any{"type": "object", "additionalProperties": false},
					})
				}
			}
		}(g)
	}

	allowGate := func(context.Context, recall.Caller, string, string, map[string]any) error { return nil }
	// Concurrent dispatchers exercising direct dispatch and help listing/detail.
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 60 {
				res, err := reg.DispatchWithVisibilityAndGate(t.Context(), coordinator(), auth, nil, allowGate, recallargs.RecordRequest{
					View:   "source.history",
					Params: map[string]any{"mode": "overview"},
				})
				if err != nil {
					var unavail *recall.ErrRecordUnavailable
					if !errors.As(err, &unavail) {
						t.Errorf("unexpected dispatch error under race: %v", err)
					}
				} else if res == nil || res.Status != "ok" {
					t.Errorf("unexpected dispatch result: %+v", res)
				}
				_, _ = reg.DispatchWithVisibilityAndGate(t.Context(), coordinator(), auth, nil, nil, recallargs.RecordRequest{View: recall.RecordViewHelp})
				_, _ = reg.DispatchWithVisibilityAndGate(t.Context(), coordinator(), auth, nil, nil, recallargs.RecordRequest{
					View:   recall.RecordViewHelp,
					Params: map[string]any{"view": "source.history"},
				})
			}
		}()
	}
	wg.Wait()
	if calls.Load() == 0 {
		t.Fatal("expected at least one successful concurrent dispatch")
	}
}

func TestRecordHelpAuthorizationAndSideEffectFree(t *testing.T) {
	reg := recall.NewStockRecordRegistry()
	sideEffects := 0
	for _, view := range []string{"held.call", "source.history", "worker.history", "shared.findings", "workflow.review"} {
		testutil.FailErr(t, "bind "+view, reg.BindHandler(view, func(ctx context.Context, caller recall.Caller, params map[string]any) (*recall.RecordResult, error) {
			sideEffects++
			return &recall.RecordResult{View: view, Status: "ok"}, nil
		}))
	}

	auth := func(ctx context.Context, caller recall.Caller, view string) bool {
		return view == "source.history" || view == "shared.findings"
	}

	// List authorized views via help.
	res, err := reg.DispatchWithVisibilityAndGate(t.Context(), coordinator(), auth, nil, nil, recallargs.RecordRequest{View: recall.RecordViewHelp})
	testutil.FailErr(t, "help list", err)
	if sideEffects != 0 {
		t.Fatalf("help list caused %d side effects", sideEffects)
	}
	encoded, err := json.Marshal(res.Data)
	testutil.FailErr(t, "marshal help list", err)
	if !strings.Contains(string(encoded), "source.history") || !strings.Contains(string(encoded), "shared.findings") {
		t.Fatalf("authorized views missing from help list: %s", encoded)
	}
	if strings.Contains(string(encoded), "held.call") || strings.Contains(string(encoded), "worker.history") || strings.Contains(string(encoded), "workflow.review") {
		t.Fatalf("unauthorized views leaked in help list: %s", encoded)
	}

	// Scoped help for authorized view returns schema, modes, and canonical call.
	detailRes, err := reg.DispatchWithVisibilityAndGate(t.Context(), coordinator(), auth, nil, nil, recallargs.RecordRequest{
		View:   recall.RecordViewHelp,
		Params: map[string]any{"view": "source.history"},
	})
	testutil.FailErr(t, "help detail", err)
	if sideEffects != 0 {
		t.Fatalf("scoped help caused %d side effects", sideEffects)
	}
	detail, ok := detailRes.Data.(recall.HelpViewDetail)
	if !ok || detail.View != "source.history" || len(detail.Modes) != 6 || detail.CanonicalCall == nil {
		t.Fatalf("unexpected help detail: %+v", detailRes.Data)
	}
	testutil.FailErr(t, "canonical call validates", reg.ValidateRequest(detail.CanonicalCall.Record))

	// Scoped help for unauthorized view denies without leaking schema.
	_, err = reg.DispatchWithVisibilityAndGate(t.Context(), coordinator(), auth, nil, nil, recallargs.RecordRequest{
		View:   recall.RecordViewHelp,
		Params: map[string]any{"view": "held.call"},
	})
	var denied *recall.ErrRecordDenied
	if !errors.As(err, &denied) || denied.View != "held.call" {
		t.Fatalf("expected ErrRecordDenied for unauthorized help view, got %v", err)
	}

	// Direct call to unauthorized view denies before handler.
	_, err = reg.DispatchWithVisibilityAndGate(t.Context(), coordinator(), auth, nil, nil, recallargs.RecordRequest{
		View:   "held.call",
		Params: map[string]any{"handle": "h1"},
	})
	if !errors.As(err, &denied) || denied.View != "held.call" {
		t.Fatalf("expected ErrRecordDenied for direct call, got %v", err)
	}
	if sideEffects != 0 {
		t.Fatalf("denied call invoked handler")
	}
}

func TestRecordRegistryExtensibilityAndCanonicalNextRequest(t *testing.T) {
	reg := recall.NewStockRecordRegistry()

	// Stock CT06 output view produces a valid canonical next_request and rejects unknown fields.
	stockNext, err := reg.CanonicalNextRequest("job.output", map[string]any{
		"handle": "job-1",
		"cursor": int64(128),
	})
	testutil.FailErr(t, "canonical stock job.output next request", err)
	if stockNext.Record.View != "job.output" {
		t.Fatalf("unexpected stock next request: %+v", stockNext)
	}
	stockRaw, err := json.Marshal(stockNext)
	testutil.FailErr(t, "marshal stock job.output next request", err)
	stockDecoded, stockTrunc, stockMalformed, _ := providerwire.DecodeToolCallArguments(string(stockRaw), false, true)
	if stockTrunc || stockMalformed {
		t.Fatalf("decode stock job.output next request: truncated=%v malformed=%v", stockTrunc, stockMalformed)
	}
	stockParsed, err := recall.ParseAndValidateRecordArgs(stockDecoded)
	testutil.FailErr(t, "parse stock job.output next request", err)
	testutil.FailErr(t, "validate stock job.output next request", reg.ValidateRequest(*stockParsed))
	if err := reg.ValidateRequest(recallargs.RecordRequest{
		View:   "job.output",
		Params: map[string]any{"handle": "job-1", "cursor": int64(0), "max_bytes": int64(4096)},
	}); err == nil {
		t.Fatal("expected unknown max_bytes field on job.output to be rejected")
	}

	// Keep terminal.output canonical parameter bounds separate from job.output.
	termNext, err := reg.CanonicalNextRequest("terminal.output", map[string]any{
		"id":         "term-1",
		"idle_ms":    int64(150),
		"timeout_ms": int64(5000),
	})
	testutil.FailErr(t, "canonical stock terminal.output next request", err)
	if termNext.Record.View != "terminal.output" {
		t.Fatalf("unexpected terminal.output next request: %+v", termNext)
	}
	if err := reg.ValidateRequest(recallargs.RecordRequest{
		View:   "terminal.output",
		Params: map[string]any{"id": "term-1", "cursor": int64(0)},
	}); err == nil {
		t.Fatal("expected unknown cursor field on terminal.output to be rejected")
	}

	// Stock CT10 scan.findings view produces a valid canonical next_request and rejects unknown fields.
	scanNext, err := reg.CanonicalNextRequest("scan.findings", map[string]any{
		"scan_ids": []any{"scan-1"},
		"view":     "findings",
		"limit":    int64(25),
	})
	testutil.FailErr(t, "canonical stock scan.findings next request", err)
	if scanNext.Record.View != "scan.findings" {
		t.Fatalf("unexpected stock scan.findings next request: %+v", scanNext)
	}
	if err := reg.ValidateRequest(recallargs.RecordRequest{
		View:   "scan.findings",
		Params: map[string]any{"scan_ids": []any{"scan-1"}, "unknown_field": true},
	}); err == nil {
		t.Fatal("expected unknown field on scan.findings to be rejected")
	}

	// Register a distinct synthetic extensible view through the same declarative contract.
	testutil.FailErr(t, "register custom.findings", reg.Register(recall.ViewSpec{
		Name:        "custom.findings",
		Description: "Filter and page custom findings with nested filters, arrays, numbers, and booleans.",
		ParamsSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"run_id":     map[string]any{"type": "string", "minLength": 1},
				"severities": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"open_only":  map[string]any{"type": "boolean"},
				"limit":      map[string]any{"type": "integer", "minimum": 1, "maximum": 100},
				"filter": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"paths":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
						"verified": map[string]any{"type": "boolean"},
						"min_rank": map[string]any{"type": "number"},
					},
					"additionalProperties": false,
				},
			},
			"required":             []any{"run_id"},
			"additionalProperties": false,
		},
		CanonicalExample: map[string]any{"run_id": "run-1", "open_only": true},
	}))

	// Valid compound filter passes and produces a valid canonical next_request.
	next, err := reg.CanonicalNextRequest("custom.findings", map[string]any{
		"run_id":     "scan-1",
		"severities": []any{"high", "critical"},
		"open_only":  true,
		"limit":      25,
		"filter": map[string]any{
			"paths":    []any{"internal/auth/**"},
			"verified": false,
			"min_rank": 7.5,
		},
	})
	testutil.FailErr(t, "canonical next request", err)
	if next.Record.View != "custom.findings" {
		t.Fatalf("unexpected next request: %+v", next)
	}

	// Exact depth 8 is accepted: record(1) -> params(2) -> filter(3) -> paths(4) <= 8.
	raw, err := json.Marshal(next)
	testutil.FailErr(t, "marshal canonical next request", err)
	decoded, truncated, malformed, _ := providerwire.DecodeToolCallArguments(string(raw), false, true)
	if truncated || malformed {
		t.Fatalf("decode canonical next request: truncated=%v malformed=%v", truncated, malformed)
	}
	parsed, err := recall.ParseAndValidateRecordArgs(decoded)
	testutil.FailErr(t, "parse canonical next request", err)
	testutil.FailErr(t, "validate canonical next request", reg.ValidateRequest(*parsed))

	// Wrong type (string "true" instead of JSON boolean) is rejected by closed host validator.
	if err := reg.ValidateRequest(recallargs.RecordRequest{
		View:   "custom.findings",
		Params: map[string]any{"run_id": "scan-1", "open_only": "true"},
	}); err == nil {
		t.Fatal("expected string boolean to be rejected by closed host validator")
	}

	// Unknown nested filter field is rejected.
	if err := reg.ValidateRequest(recallargs.RecordRequest{
		View: "custom.findings",
		Params: map[string]any{
			"run_id": "run-1",
			"filter": map[string]any{"unknown_nested": 1},
		},
	}); err == nil {
		t.Fatal("expected unknown nested filter field to be rejected")
	}
}

func TestRecordExactInt64PrecisionAbove2Pow53AndOutOfContractRejection(t *testing.T) {
	const bigCursor int64 = 9007199254740993 // 2^53 + 1; float64 rounds this to 9007199254740992.
	reg := recall.NewStockRecordRegistry()
	var seen []int64
	testutil.FailErr(t, "bind shared.findings", reg.BindHandler("shared.findings", func(_ context.Context, _ recall.Caller, params map[string]any) (*recall.RecordResult, error) {
		num, ok := params["findings_after"].(json.Number)
		if !ok {
			t.Fatalf("expected exact json.Number, got %T (%v)", params["findings_after"], params["findings_after"])
		}
		got, err := num.Int64()
		testutil.FailErr(t, "parse int64", err)
		seen = append(seen, got)
		next, err := reg.CanonicalNextRequest("shared.findings", map[string]any{"findings_after": got + 2})
		testutil.FailErr(t, "canonical next", err)
		return &recall.RecordResult{
			View:        "shared.findings",
			Status:      "ok",
			Data:        map[string]any{"next_after": got + 2},
			NextRequest: next,
		}, nil
	}))

	allowAll := func(context.Context, recall.Caller, string) bool { return true }
	allowGate := func(context.Context, recall.Caller, string, string, map[string]any) error { return nil }

	// 1. Raw JSON request > 2^53 preserves exact 9007199254740993 through production
	// providerwire decode, validation, handler invocation, and serialized NextRequest.
	raw := `{"record":{"view":"shared.findings","params":{"findings_after":9007199254740993}}}`
	decoded, truncated, malformed, _ := providerwire.DecodeToolCallArguments(raw, false, true)
	if truncated || malformed {
		t.Fatalf("decode raw >2^53 failed: truncated=%v malformed=%v", truncated, malformed)
	}
	req, err := recall.ParseAndValidateRecordArgs(decoded)
	testutil.FailErr(t, "parse >2^53", err)
	res1, err := reg.DispatchWithVisibilityAndGate(t.Context(), coordinator(), allowAll, nil, allowGate, *req)
	testutil.FailErr(t, "dispatch >2^53", err)

	nextRaw, err := json.Marshal(res1.NextRequest)
	testutil.FailErr(t, "marshal next >2^53", err)
	if !strings.Contains(string(nextRaw), "9007199254740995") {
		t.Fatalf("serialized continuation rounded >2^53 cursor: %s", nextRaw)
	}
	decodedNext, truncated, malformed, _ := providerwire.DecodeToolCallArguments(string(nextRaw), false, true)
	if truncated || malformed {
		t.Fatalf("decode next >2^53 failed: truncated=%v malformed=%v", truncated, malformed)
	}
	reqNext, err := recall.ParseAndValidateRecordArgs(decodedNext)
	testutil.FailErr(t, "parse next >2^53", err)
	_, err = reg.DispatchWithVisibilityAndGate(t.Context(), coordinator(), allowAll, nil, allowGate, *reqNext)
	testutil.FailErr(t, "dispatch next >2^53", err)

	if len(seen) != 2 || seen[0] != bigCursor || seen[1] != bigCursor+2 {
		t.Fatalf("cursors = %v, want [%d %d]", seen, bigCursor, bigCursor+2)
	}

	// 2. Out-of-contract numbers (overflow, exponent/decimal above 2^53, near-integer
	// fractions, negative, float overflow) are rejected before handler dispatch.
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"int64 overflow", `{"record":{"view":"shared.findings","params":{"findings_after":99999999999999999999999}}}`},
		{"float64 overflow", `{"record":{"view":"shared.findings","params":{"findings_after":1e309}}}`},
		{"exponent above 2^53", `{"record":{"view":"shared.findings","params":{"findings_after":9007199254740993e0}}}`},
		{"decimal above 2^53", `{"record":{"view":"shared.findings","params":{"findings_after":9007199254740993.0}}}`},
		{"near-integer above 2^53", `{"record":{"view":"shared.findings","params":{"findings_after":9007199254740992.4}}}`},
		{"near-integer below 2^53", `{"record":{"view":"shared.findings","params":{"findings_after":42.00000000000000001}}}`},
		{"near-zero fraction", `{"record":{"view":"shared.findings","params":{"findings_after":1e-400}}}`},
		{"fractional cursor", `{"record":{"view":"shared.findings","params":{"findings_after":1.5}}}`},
		{"negative cursor", `{"record":{"view":"shared.findings","params":{"findings_after":-1}}}`},
		{"zero finding_id", `{"record":{"view":"shared.findings","params":{"finding_id":0}}}`},
		{"worker before overflow", `{"record":{"view":"worker.history","params":{"worker":"scout","before":99999999999999999999999}}}`},
		{"worker before exponent", `{"record":{"view":"worker.history","params":{"worker":"scout","before":9007199254740993e0}}}`},
		{"worker before decimal", `{"record":{"view":"worker.history","params":{"worker":"scout","before":9007199254740993.0}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, trunc, malf, _ := providerwire.DecodeToolCallArguments(tc.raw, false, true)
			if !trunc && !malf {
				r, parseErr := recall.ParseAndValidateRecordArgs(d)
				if parseErr == nil {
					if _, dispErr := reg.DispatchWithVisibilityAndGate(t.Context(), coordinator(), allowAll, nil, allowGate, *r); dispErr == nil {
						t.Fatalf("expected %s to be rejected", tc.name)
					}
				}
			}
		})
	}
	if len(seen) != 2 {
		t.Fatalf("out-of-contract number invoked handler; seen=%v", seen)
	}
}
