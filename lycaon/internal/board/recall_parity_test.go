package board

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/findings"
	"github.com/lycaon/lycaon/internal/findings/findingstest"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
)

func TestSharedFindingsRealDomainSideBySideParity(t *testing.T) {
	dir := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(dir, "findings.db"))
	testdbseed.InsertSessionWithRoot(t, sqlDB, "root", testdbseed.DefaultProjectID, dir)

	fStore := findingstest.New(t, "root", "other")
	for i := range 19 {
		_, err := fStore.Append(t.Context(), "root", "scout", fmt.Sprintf("finding-%02d", i), "server.go", fmt.Sprintf("body-%02d", i))
		testutil.FailErr(t, "append root finding", err)
	}
	_, err := fStore.Append(t.Context(), "other", "scout", "other-root", "other.go", "secret-other")
	testutil.FailErr(t, "append other finding", err)

	deps := ToolDeps{
		Findings:    func() findings.Store { return fStore },
		RootSession: func(context.Context, string) string { return "root" },
	}
	legacyHandler := ReadFindingsHandler(deps)

	svc := recall.NewService(sqlDB, dir)
	testutil.FailErr(t, "bind shared.findings", native.BindRecallDomainViews(svc, native.DomainViewBindings{
		SharedFindings: legacyHandler,
	}))
	svc.SetRecordAuthorizer(native.TurnReachRecordAuthorizer(svc.RecordRegistry()))
	svc.SetRecordOperationGate(func(context.Context, recall.Caller, string, string, map[string]any) error { return nil })

	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register recall", native.RegisterRecallTool(reg, svc))

	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "child", ProjectID: testdbseed.DefaultProjectID},
		Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
		Turn: tools.InvocationTurn{
			TurnOfferedToolNames: []string{"recall"},
			RecallViewGrants:     map[string]bool{"shared.findings": true},
			TurnRootCount:        1,
			TurnRootCountKnown:   true,
		},
	}

	// 1. Page all 19 ordered summaries via NextRequest with exact payload parity.
	args := map[string]any{"record": map[string]any{"view": "shared.findings", "params": map[string]any{"findings_after": 0}}}
	total := 0
	pages := 0
	for {
		pages++
		params := args["record"].(map[string]any)["params"].(map[string]any)
		legacyRaw, err := legacyHandler(t.Context(), params, tctx)
		testutil.FailErr(t, "legacy findings_after", err)
		var legacyData any
		testutil.FailErr(t, "decode legacy", json.Unmarshal([]byte(legacyRaw), &legacyData))

		recRaw, err := reg.Run(t.Context(), recall.ToolName, args, tctx)
		testutil.FailErr(t, "recall findings_after", err)
		var recRes recall.Result
		testutil.FailErr(t, "decode recall", json.Unmarshal([]byte(recRaw), &recRes))

		if !reflect.DeepEqual(recRes.Record.Data, legacyData) {
			t.Fatalf("page %d parity mismatch:\nrecall=%#v\nlegacy=%#v", pages, recRes.Record.Data, legacyData)
		}
		dataMap := recRes.Record.Data.(map[string]any)
		rows := dataMap["findings"].([]any)
		total += len(rows)
		if recRes.Record.NextRequest == nil {
			break
		}
		nextRaw, err := json.Marshal(recRes.Record.NextRequest)
		testutil.FailErr(t, "marshal next_request", err)
		testutil.FailErr(t, "unmarshal next_request", json.Unmarshal(nextRaw, &args))
	}
	if total != 19 || pages != 3 {
		t.Fatalf("paged %d findings across %d pages, want 19 across 3", total, pages)
	}

	// 2. Exact finding_id body parity.
	legacyBody, err := legacyHandler(t.Context(), map[string]any{"finding_id": float64(1)}, tctx)
	testutil.FailErr(t, "legacy finding_id", err)
	recBodyRaw, err := reg.Run(t.Context(), recall.ToolName, map[string]any{
		"record": map[string]any{"view": "shared.findings", "params": map[string]any{"finding_id": 1}},
	}, tctx)
	testutil.FailErr(t, "recall finding_id", err)
	var legacyObj any
	var recBody recall.Result
	testutil.FailErr(t, "decode legacy body", json.Unmarshal([]byte(legacyBody), &legacyObj))
	testutil.FailErr(t, "decode recall body", json.Unmarshal([]byte(recBodyRaw), &recBody))
	if !reflect.DeepEqual(recBody.Record.Data, legacyObj) {
		t.Fatalf("finding_id body mismatch:\nrecall=%#v\nlegacy=%#v", recBody.Record.Data, legacyObj)
	}

	// 3. Cross-session finding denial parity (finding 20 belongs to "other").
	_, legacyErr := legacyHandler(t.Context(), map[string]any{"finding_id": float64(20)}, tctx)
	_, recallErr := reg.Run(t.Context(), recall.ToolName, map[string]any{
		"record": map[string]any{"view": "shared.findings", "params": map[string]any{"finding_id": 20}},
	}, tctx)
	var lRej, rRej *toolrejection.ToolReject
	if !errors.As(legacyErr, &lRej) || !errors.As(recallErr, &rRej) || lRej.Code != rRej.Code {
		t.Fatalf("cross-session reject mismatch: legacy=%v recall=%v", legacyErr, recallErr)
	}

	// 4. Denied shared.findings stays denied via help and guessed finding_id.
	deniedCtx := tctx
	deniedCtx.Turn.TurnOfferedToolNames = []string{"recall"}
	deniedCtx.Turn.RecallViewGrants = nil
	helpOut, err := reg.Run(t.Context(), recall.ToolName, map[string]any{
		"record": map[string]any{"view": "help"},
	}, deniedCtx)
	testutil.FailErr(t, "denied help", err)
	if strings.Contains(helpOut, `"shared.findings"`) {
		t.Fatalf("denied shared.findings leaked into help: %s", helpOut)
	}
	_, err = reg.Run(t.Context(), recall.ToolName, map[string]any{
		"record": map[string]any{"view": "shared.findings", "params": map[string]any{"finding_id": 1}},
	}, deniedCtx)
	if !errors.As(err, &rRej) || rRej.Code != "RECALL_SCOPE_NOT_PERMITTED" {
		t.Fatalf("expected RECALL_SCOPE_NOT_PERMITTED, got %v", err)
	}
}
