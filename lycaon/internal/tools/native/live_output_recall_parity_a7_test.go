package native

import (
	"context"
	"encoding/json"
	"path/filepath"
	"reflect"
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

func TestJobAndTerminalOutputRecallParityAndPolicyMigrationA7(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(dir, "store.db"))
	sessionID := "a7-parity-sess"
	testdbseed.InsertSessionWithRoot(t, sqlDB, sessionID, testdbseed.DefaultProjectID, dir)

	// Independent stateful counters to verify help never consumes cursors or exits,
	// and recall dispatches once with exact parity to legacy standalone readers.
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
		return `{"id":"pty-1","text":"abcde","bytes_returned":5,"truncated":false,"page_continuation":true,"evicted_bytes":0,"running":true,"start_cursor":` + jsonInt(start) + `,"next_cursor":` + jsonInt(ptyCursor) + `,"available_through_cursor":10}`, nil
	}))

	svc := recall.NewService(sqlDB, nil)
	svc.SetRecordAuthorizer(TurnReachRecordAuthorizer(svc.RecordRegistry()))
	svc.SetRecordOperationGate(allowAllRecallGate)
	testutil.FailErr(t, "BindRecallRecordViews", BindRecallRecordViews(svc, reg))
	testutil.FailErr(t, "RegisterRecallTool", RegisterRecallTool(reg, svc))

	plan := toolsurface.Compile(toolsurface.Input{
		Offered: []string{"recall", "command_output", "terminal_read"},
	})
	tctx := tools.ToolContext{
		Identity: tools.Identity{SessionID: sessionID, ProjectID: testdbseed.DefaultProjectID},
		Turn: tools.Turn{
			TurnOfferedToolNames: []string{"recall", "command_output", "terminal_read"},
			TurnToolPlan:         plan,
		},
	}
	callCtx := toolreach.WithReach(ctx, tools.TurnReach(tctx))

	// 1. Help is side-effect-free (must NOT invoke readers or advance PTY cursor).
	helpRaw, err := reg.Run(callCtx, "recall", map[string]any{
		"record": map[string]any{"view": "help", "params": map[string]any{"view": "job.output"}},
	}, tctx)
	testutil.FailErr(t, "recall help job.output", err)
	if jobReads != 0 || ptyCursor != 0 {
		t.Fatalf("help must be side-effect-free: jobReads=%d ptyCursor=%d", jobReads, ptyCursor)
	}
	var helpRes recall.RecordResult
	testutil.FailErr(t, "decode help result", json.Unmarshal([]byte(helpRaw), &helpRes))
	if helpRes.View != "help" {
		t.Fatalf("help view = %q, want help", helpRes.View)
	}

	// 2. Side-by-side parity: job.output with numeric 0 and string "0" cursors.
	legacyJobRaw, err := reg.Run(callCtx, "command_output", map[string]any{"handle": "job-1", "cursor": 0}, tctx)
	testutil.FailErr(t, "legacy command_output", err)

	for _, cursorArg := range []any{0, "0"} {
		recRaw, err := reg.Run(callCtx, "recall", map[string]any{
			"record": map[string]any{"view": "job.output", "params": map[string]any{"handle": "job-1", "cursor": cursorArg}},
		}, tctx)
		testutil.FailErr(t, "recall job.output", err)
		var recRes recall.RecordResult
		testutil.FailErr(t, "decode job.output result", json.Unmarshal([]byte(recRaw), &recRes))
		if recRes.View != "job.output" || recRes.Status != "ok" {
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
	var recTermRes recall.RecordResult
	testutil.FailErr(t, "decode terminal.output", json.Unmarshal([]byte(recTermRaw), &recTermRes))
	if recTermRes.NextRequest == nil || recTermRes.NextRequest.Record.View != "terminal.output" || recTermRes.NextRequest.Record.Params["id"] != "pty-1" {
		t.Fatalf("expected canonical terminal.output next_request, got %+v", recTermRes.NextRequest)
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

func jsonInt(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}
