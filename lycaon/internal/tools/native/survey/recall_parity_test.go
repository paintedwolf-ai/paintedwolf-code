package survey

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSourceHistoryRealDomainAllSixModesParity(t *testing.T) {
	h := newHistoryHarness(t, sourceledger.Timing{})
	h.record(effectSeed{path: "app.go", content: "package app\n\nfunc v1() {}\n", session: "s0", op: api.SourceChangeOpCreate})
	v1 := h.head("app.go").VersionID
	h.beginSession(historySession)
	h.record(effectSeed{path: "app.go", content: "package app\n\nfunc v2() {}\n", op: api.SourceChangeOpWrite})
	v2 := h.head("app.go").VersionID
	h.record(effectSeed{path: "app.go", content: "package app\n\nfunc v3() {}\n", op: api.SourceChangeOpWrite})
	h.record(effectSeed{path: "notes.txt", content: "line one\nline two\n", op: api.SourceChangeOpCreate})

	svc := recall.NewService(h.db, h.dir)
	testutil.FailErr(t, "bind source.history", native.BindRecallDomainViews(svc, native.DomainViewBindings{
		SourceHistory: h.tool.Run,
	}))
	svc.SetRecordAuthorizer(native.TurnReachRecordAuthorizer(svc.RecordRegistry()))
	svc.SetRecordOperationGate(func(context.Context, recall.Caller, string, string, map[string]any) error { return nil })

	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register recall", native.RegisterRecallTool(reg, svc))

	tctx := h.tctx
	tctx.Turn.TurnOfferedToolNames = []string{"recall"}
	tctx.Turn.RecallViewGrants = map[string]bool{"source.history": true}
	tctx.Turn.TurnRootCount = 1
	tctx.Turn.TurnRootCountKnown = true

	modes := []struct {
		name   string
		params map[string]any
	}{
		{"overview", map[string]any{"mode": "overview"}},
		{"mine", map[string]any{"mode": "mine"}},
		{"effects paged", map[string]any{"mode": "effects", "path": "app.go", "limit": 2}},
		{"lines", map[string]any{"mode": "lines", "path": "app.go", "start_line": 1, "end_line": 3}},
		{"version", map[string]any{"mode": "version", "path": "app.go", "version_id": v1, "offset": 1, "limit": 5}},
		{"diff explicit", map[string]any{"mode": "diff", "path": "app.go", "version_id": v2, "base_version_id": v1}},
		{"diff baseline", map[string]any{"mode": "diff", "path": "app.go"}},
	}

	var effectsNext *recall.RecordContinuation
	for _, tc := range modes {
		t.Run(tc.name, func(t *testing.T) {
			legacyRaw, err := h.tool.Run(t.Context(), tc.params, tctx)
			testutil.FailErr(t, "legacy "+tc.name, err)
			var legacyData any
			testutil.FailErr(t, "decode legacy", json.Unmarshal([]byte(legacyRaw), &legacyData))

			recRaw, err := reg.Run(t.Context(), recall.ToolName, map[string]any{
				"record": map[string]any{"view": "source.history", "params": tc.params},
			}, tctx)
			testutil.FailErr(t, "recall "+tc.name, err)
			var recRes recall.Result
			testutil.FailErr(t, "decode recall", json.Unmarshal([]byte(recRaw), &recRes))

			if !reflect.DeepEqual(recRes.Record.Data, legacyData) {
				t.Fatalf("%s parity mismatch:\nrecall=%#v\nlegacy=%#v", tc.name, recRes.Record.Data, legacyData)
			}
			if tc.name == "effects paged" {
				if recRes.Record.NextRequest == nil {
					t.Fatalf("expected canonical next_request for paged effects: %+v", recRes.Record)
				}
				effectsNext = recRes.Record.NextRequest
			}
		})
	}

	// Follow effects NextRequest and verify parity with legacy before_ordinal.
	nextBytes, err := json.Marshal(effectsNext)
	testutil.FailErr(t, "marshal effects next", err)
	var nextArgs map[string]any
	testutil.FailErr(t, "unmarshal effects next", json.Unmarshal(nextBytes, &nextArgs))
	nextParams := nextArgs["record"].(map[string]any)["params"].(map[string]any)
	legacyPage2, err := h.tool.Run(t.Context(), nextParams, tctx)
	testutil.FailErr(t, "legacy effects p2", err)
	recPage2Raw, err := reg.Run(t.Context(), recall.ToolName, nextArgs, tctx)
	testutil.FailErr(t, "recall effects p2", err)
	var legacyP2Data any
	var recP2 recall.Result
	testutil.FailErr(t, "decode legacy p2", json.Unmarshal([]byte(legacyPage2), &legacyP2Data))
	testutil.FailErr(t, "decode recall p2", json.Unmarshal([]byte(recPage2Raw), &recP2))
	if !reflect.DeepEqual(recP2.Record.Data, legacyP2Data) {
		t.Fatalf("effects page 2 mismatch:\nrecall=%#v\nlegacy=%#v", recP2.Record.Data, legacyP2Data)
	}

	// Denied source.history stays denied via help, direct call, and continuation.
	deniedCtx := tctx
	deniedCtx.Turn.TurnOfferedToolNames = []string{"recall"}
	deniedCtx.Turn.RecallViewGrants = nil
	helpOut, err := reg.Run(t.Context(), recall.ToolName, map[string]any{"record": map[string]any{"view": "help"}}, deniedCtx)
	testutil.FailErr(t, "denied help", err)
	if strings.Contains(helpOut, `"source.history"`) {
		t.Fatalf("denied source.history leaked into help: %s", helpOut)
	}
	_, err = reg.Run(t.Context(), recall.ToolName, nextArgs, deniedCtx)
	var rej *toolrejection.ToolReject
	if !errors.As(err, &rej) || rej.Code != "RECALL_SCOPE_NOT_PERMITTED" {
		t.Fatalf("expected RECALL_SCOPE_NOT_PERMITTED for denied continuation, got %v", err)
	}
}
