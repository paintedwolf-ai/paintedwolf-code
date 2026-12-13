package native

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolsurface"
)

func TestRecallRecordViewsSideBySideParityAndCanonicalNextRequests(t *testing.T) {
	dir := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(dir, "store.db"))
	sessionID := "coord-parity-1"
	testdbseed.InsertSessionWithRoot(t, sqlDB, sessionID, testdbseed.DefaultProjectID, dir)

	reg := tools.NewDefaultRegistry()

	// Register all 5 legacy standalone readers with deterministic domain payloads
	// and structured errors to verify exact side-by-side parity through recall.
	testutil.FailErr(t, "register held_result", reg.Register("held_result", func(_ context.Context, args map[string]any, tctx tools.ToolContext) (string, error) {
		if args["handle"] == "missing-handle" {
			return "", &toolrejection.ToolReject{Code: "HELD_CALL_NOT_FOUND", Retryable: false, Data: map[string]any{"handle": "missing-handle"}}
		}
		return `{"handle":"h-1","tool":"command","state":"settled","elapsed_ms":42,"outcome":"completed","result":{"ok":true}}`, nil
	}))
	testutil.FailErr(t, "register source_history", reg.Register("source_history", func(_ context.Context, args map[string]any, _ tools.ToolContext) (string, error) {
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
	testutil.FailErr(t, "register recall", RegisterRecallTool(reg, svc))

	// Turn offering all 5 operations (mix of Callable and Loadable via request_tools).
	plan := toolsurface.NewPlan([]string{"recall", "held_result", "source_history", "request_tools"}, []string{"worker_history", "read_findings", "read_review"})
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sessionID, ProjectID: testdbseed.DefaultProjectID},
		Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
		Turn: tools.InvocationTurn{
			TurnOfferedToolNames: []string{"recall", "held_result", "source_history", "request_tools"},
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

func TestTurnReachRecordAuthorizerHonorsRootlessAndExplicitDenies(t *testing.T) {
	dir := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(dir, "store.db"))
	sessionID := "coord-rootless-1"
	testdbseed.InsertSessionWithRoot(t, sqlDB, sessionID, testdbseed.DefaultProjectID, dir)

	reg := tools.NewDefaultRegistry()
	called := 0
	for _, op := range []string{"held_result", "source_history", "worker_history", "read_findings", "read_review"} {
		testutil.FailErr(t, "register "+op, reg.Register(op, func(_ context.Context, _ map[string]any, _ tools.ToolContext) (string, error) {
			called++
			return `{"ok":true}`, nil
		}))
	}

	svc := recall.NewService(sqlDB, dir)
	testutil.FailErr(t, "bind views", BindRecallRecordViews(svc, reg))
	svc.SetRecordAuthorizer(TurnReachRecordAuthorizer(svc.RecordRegistry()))
	testutil.FailErr(t, "register recall", RegisterRecallTool(reg, svc))

	// Rootless surface per CT02 observed reach: recall is offered, request_tools is
	// NOT offered, worker_history/read_findings are deferred without loader -> Absent.
	rootlessPlan := toolsurface.NewPlan([]string{"recall"}, []string{"worker_history", "read_findings"})
	rootlessCtx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sessionID, ProjectID: testdbseed.DefaultProjectID},
		Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
		Turn: tools.InvocationTurn{
			TurnOfferedToolNames: []string{"recall"},
			TurnToolPlan:         rootlessPlan,
		},
	}

	// Help listing on rootless must expose zero views.
	helpOut, err := reg.Run(t.Context(), recall.ToolName, map[string]any{"record": map[string]any{"view": "help"}}, rootlessCtx)
	testutil.FailErr(t, "rootless help", err)
	if !strings.Contains(helpOut, `"views":[]`) {
		t.Fatalf("rootless help leaked views: %s", helpOut)
	}

	// Direct call to deferred-without-loader worker.history or denied source.history fails closed.
	for _, tc := range []struct {
		view   string
		params map[string]any
	}{
		{"worker.history", map[string]any{"worker": "scout"}},
		{"shared.findings", map[string]any{"findings_after": 0}},
		{"source.history", map[string]any{"mode": "overview"}},
		{"held.call", map[string]any{"handle": "guessed-handle"}},
	} {
		_, err = reg.Run(t.Context(), recall.ToolName, map[string]any{
			"record": map[string]any{"view": tc.view, "params": tc.params},
		}, rootlessCtx)
		var rej *toolrejection.ToolReject
		if !errors.As(err, &rej) || rej.Code != recallScopeNotPermitted {
			t.Fatalf("rootless %s: expected %s, got %v", tc.view, recallScopeNotPermitted, err)
		}
		_, err = reg.Run(t.Context(), recall.ToolName, map[string]any{
			"record": map[string]any{"view": "help", "params": map[string]any{"view": tc.view}},
		}, rootlessCtx)
		if !errors.As(err, &rej) || rej.Code != recallScopeNotPermitted {
			t.Fatalf("rootless help %s: expected %s, got %v", tc.view, recallScopeNotPermitted, err)
		}
	}
	if called != 0 {
		t.Fatalf("denied rootless calls invoked %d handlers", called)
	}

	// Context with frozen toolreach denying source_history while allowing read_findings.
	overrideCtx := toolreach.WithRequest(t.Context(), toolreach.Offered([]string{"recall", "read_findings"}))
	_, err = reg.Run(overrideCtx, recall.ToolName, map[string]any{
		"record": map[string]any{"view": "source.history", "params": map[string]any{"mode": "overview"}},
	}, rootlessCtx)
	var rej *toolrejection.ToolReject
	if !errors.As(err, &rej) || rej.Code != recallScopeNotPermitted {
		t.Fatalf("explicitly denied source.history: expected %s, got %v", recallScopeNotPermitted, err)
	}
	out, err := reg.Run(overrideCtx, recall.ToolName, map[string]any{
		"record": map[string]any{"view": "shared.findings", "params": map[string]any{"findings_after": 0}},
	}, rootlessCtx)
	testutil.FailErr(t, "authorized shared.findings", err)
	if !strings.Contains(out, `"shared.findings"`) || called != 1 {
		t.Fatalf("unexpected authorized output: %s (called=%d)", out, called)
	}
}
