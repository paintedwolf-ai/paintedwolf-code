package toolapi

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/scan/scantest"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestReceiptFollowupReadsFailureThroughTheOfferedSchema(t *testing.T) {
	catalog, err := toolschema.LoadBundled()
	testutil.FailErr(t, "read tool catalog", err)
	schemas := map[string]map[string]any{}
	for _, name := range append(toolcontract.ScanInspectionTools(), toolcontract.ToolCommand) {
		schemas[name] = catalog.Tools[name].Schema
	}
	request := toolreach.Freeze([]string{toolcontract.ToolScanSummary, toolcontract.ToolCommand}, toolsurface.Plan{}).WithSchemas(schemas).
		WithProgramTable(toolreach.NewProgramTable(nil, nil).
			WithRecordsDatabase(recordrelations.QuotedOperand(recordrelations.DefaultNamespace, recordrelations.RecordsName)).
			WithRecordRelations(func(string, string) bool { return true }).
			WithDatabaseCommands(func(context.Context, []string) bool { return true }))
	ctx := toolreach.WithRequest(t.Context(), request)
	dir, err := scan.CanonicalPath(t.TempDir())
	testutil.FailErr(t, "resolve root", err)
	store := scan.NewSQLStore(testdbfixture.Open(t, "receipt.db"))
	views := ResultViews{Reads: store.Reads, FullPasses: store.FullPasses}
	toolsReg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register scans", RegisterScanTools(toolsReg, scan.NewCoordinator(store, nil, nil), views, &scantest.MockRegistry{}, noFullScans{}, nil, nil, nil))
	tctx := tools.ToolContext{Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: dir, IsPrimary: true}}}}
	const id = "failed-scan"
	testutil.FailErr(t, "enqueue scan", store.Runs.Insert(ctx, api.CodeScan{
		ID: id, CanonicalPath: dir, ScannerID: "sast", Categories: []api.ScanCategory{api.ScanCategorySAST}, Status: api.CodeScanStatusPending,
	}, nil, ""))
	receipt := func() ScanPackToolResult {
		t.Helper()
		raw, err := views.scanPackReceipt(ctx, []string{id}, ReceiptOptions{})
		testutil.FailErr(t, "read receipt", err)
		var out ScanPackToolResult
		testutil.FailErr(t, "decode receipt", json.Unmarshal([]byte(raw), &out))
		return out
	}
	pending := receipt()
	wait, _ := pending.nextCalls(ctx, false, false)
	if _, ok := request.Sequence(ctx, wait); wait.Tool != toolcontract.ToolCommand || !ok || !strings.Contains(pending.Message, wait.Text()) {
		t.Fatalf("pending wait unavailable: %+v", wait)
	}
	claimed, err := store.Runs.ClaimNext(ctx)
	testutil.FailErr(t, "claim scan", err)
	won, err := store.Runs.FinalizeFailure(ctx, claimed, api.CodeScanStatusFailed, "SCAN_FAILED", "stopped")
	testutil.FailErr(t, "stop scan", err)
	if !won {
		t.Fatal("lost scan claim")
	}
	failed := receipt()
	wait, read := failed.nextCalls(ctx, false, false)
	if wait.Tool != "" || read.Tool == "" || !strings.Contains(failed.Message, read.Text()) {
		t.Fatalf("failed scan wait=%+v read=%+v", wait, read)
	}
	raw, err := toolsReg.Run(ctx, read.Tool, read.Args, tctx)
	testutil.FailErr(t, "run offered follow-up", err)
	var got api.CodeScan
	testutil.FailErr(t, "decode failed scan", json.Unmarshal([]byte(raw), &got))
	if got.ID != id || got.Status != api.CodeScanStatusFailed || got.Error != failed.PerScan[0].Error || got.Error == "" {
		t.Fatalf("failed scan details = %+v", got)
	}
	queryOnly := toolreach.Freeze([]string{toolcontract.ToolScanQuery}, toolsurface.Plan{}).WithSchemas(schemas)
	narrowed := toolreach.WithRequest(t.Context(), queryOnly)
	for _, out := range []ScanPackToolResult{pending, failed} {
		if wait, read := out.nextCalls(narrowed, false, false); wait.Tool != "" || read.Tool != "" {
			t.Fatalf("unavailable follow-up for %s: wait=%+v read=%+v", out.Status, wait, read)
		}
	}
}
