package recall_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/recall/recallargs"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestStockScanViewsRegisteredAndValidated(t *testing.T) {
	reg := recall.NewStockRecordRegistry()
	wantOps := map[string]string{
		"scan.list":     "scan_list",
		"scan.summary":  "scan_summary",
		"scan.findings": "scan_query",
		"scan.compare":  "scan_compare",
	}
	for view, wantOp := range wantOps {
		op, ok := reg.OperationForView(view)
		if !ok || op != wantOp {
			t.Fatalf("OperationForView(%q) = (%q, %v), want (%q, true)", view, op, ok, wantOp)
		}
	}

	validCases := []recallargs.RecordRequest{
		{View: "scan.list"},
		{View: "scan.list", Params: map[string]any{"limit": json.Number("25")}},
		{View: "scan.summary", Params: map[string]any{"scan_ids": []any{"scan-1"}}},
		{View: "scan.summary", Params: map[string]any{"pass_id": "pass-1", "view": "full"}},
		{View: "scan.findings", Params: map[string]any{
			"scan_ids":         []any{"scan-1"},
			"view":             "findings",
			"level":            "high",
			"dedupe":           true,
			"limit":            json.Number("20"),
			"offset":           json.Number("0"),
			"introduced_since": "2026-01-01T00:00:00Z",
			"fixed_since":      "2026-01-02T00:00:00Z",
		}},
		{View: "scan.findings", Params: map[string]any{
			"scan_ids":           []any{"scan-1"},
			"view":               "accounting",
			"inventory_revision": "rev-1",
			"selector": map[string]any{
				"scanner": "sast",
				"paths":   []any{"pkg/**"},
			},
		}},
		{View: "scan.compare", Params: map[string]any{"new_scan_id": "scan-2"}},
		{View: "scan.compare", Params: map[string]any{"old_scan_id": "scan-1", "new_scan_id": "scan-2"}},
	}
	for _, tc := range validCases {
		if err := reg.ValidateRequest(tc); err != nil {
			t.Fatalf("ValidateRequest(%+v) failed: %v", tc, err)
		}
	}

	invalidCases := []struct {
		name string
		req  recallargs.RecordRequest
	}{
		{"scan.list unknown field", recallargs.RecordRequest{View: "scan.list", Params: map[string]any{"project_dir": "/tmp"}}},
		{"scan.list limit zero", recallargs.RecordRequest{View: "scan.list", Params: map[string]any{"limit": 0}}},
		{"scan.list limit too large", recallargs.RecordRequest{View: "scan.list", Params: map[string]any{"limit": 101}}},
		{"scan.summary missing both", recallargs.RecordRequest{View: "scan.summary", Params: map[string]any{}}},
		{"scan.summary mutually exclusive", recallargs.RecordRequest{View: "scan.summary", Params: map[string]any{"scan_ids": []any{"s1"}, "pass_id": "p1"}}},
		{"scan.summary bad view", recallargs.RecordRequest{View: "scan.summary", Params: map[string]any{"scan_ids": []any{"s1"}, "view": "brief"}}},
		{"scan.findings missing scan_ids", recallargs.RecordRequest{View: "scan.findings", Params: map[string]any{"view": "findings"}}},
		{"scan.findings bad level", recallargs.RecordRequest{View: "scan.findings", Params: map[string]any{"scan_ids": []any{"s1"}, "level": "urgent"}}},
		{"scan.findings bad introduced_since", recallargs.RecordRequest{View: "scan.findings", Params: map[string]any{"scan_ids": []any{"s1"}, "introduced_since": "yesterday"}}},
		{"scan.findings bad fixed_since", recallargs.RecordRequest{View: "scan.findings", Params: map[string]any{"scan_ids": []any{"s1"}, "fixed_since": "2026-99-99"}}},
		{"scan.findings unknown field", recallargs.RecordRequest{View: "scan.findings", Params: map[string]any{"scan_ids": []any{"s1"}, "extra": true}}},
		{"scan.findings bad selector", recallargs.RecordRequest{View: "scan.findings", Params: map[string]any{"scan_ids": []any{"s1"}, "selector": map[string]any{"scanner": "sast"}}}},
		{"scan.compare missing new_scan_id", recallargs.RecordRequest{View: "scan.compare", Params: map[string]any{"old_scan_id": "s1"}}},
		{"scan.compare unknown field", recallargs.RecordRequest{View: "scan.compare", Params: map[string]any{"new_scan_id": "s2", "baseline": "s1"}}},
	}
	for _, tc := range invalidCases {
		err := reg.ValidateRequest(tc.req)
		var inv *recall.ErrRecordInvalid
		if !errors.As(err, &inv) {
			t.Fatalf("%s: err = %v, want *ErrRecordInvalid", tc.name, err)
		}
	}
}

func TestScanViewPermissionsAndRecordOnlyProjection(t *testing.T) {
	reg := recall.NewStockRecordRegistry()

	// Explicit deny on scan_query must override generic recall grant.
	decision := recall.ResolveRecordSurface(reg, recall.RecordPolicyInput{
		RecallAllowed: true,
		OperationGrants: map[string]bool{
			"scan_list":    true,
			"scan_summary": true,
			"scan_query":   true,
			"scan_compare": true,
		},
		OperationDenies: map[string]bool{
			"scan_query": true,
		},
	})
	if !decision.AuthorizedViews["scan.list"] || !decision.AuthorizedViews["scan.summary"] || !decision.AuthorizedViews["scan.compare"] {
		t.Fatalf("expected scan.list, scan.summary, scan.compare authorized: %+v", decision.AuthorizedViews)
	}
	if decision.AuthorizedViews["scan.findings"] {
		t.Fatal("scan.findings must remain denied when scan_query is explicitly denied")
	}

	authFor := func(d recall.RecordSurfaceDecision) recall.RecordAuthorizer {
		return func(_ context.Context, _ recall.Caller, view string) bool {
			return d.AuthorizedViews[view]
		}
	}

	// Help discovery must omit denied scan.findings and deny direct detail lookup.
	helpRes, err := reg.DispatchWithVisibilityAndGate(
		context.Background(),
		recall.Caller{SessionID: "sess-1"},
		authFor(decision),
		authFor(decision),
		func(context.Context, recall.Caller, string, string, map[string]any) error { return nil },
		recallargs.RecordRequest{View: recall.RecordViewHelp, Params: map[string]any{"view": "scan.findings"}},
	)
	var denied *recall.ErrRecordDenied
	if !errors.As(err, &denied) || helpRes != nil {
		t.Fatalf("help(scan.findings) = (%+v, %v), want *ErrRecordDenied", helpRes, err)
	}

	// Profile granting only scan_summary without general recall gets record-only recall.
	recordOnly := recall.ResolveRecordSurface(reg, recall.RecordPolicyInput{
		RecallAllowed: false,
		OperationGrants: map[string]bool{
			"scan_summary": true,
		},
	})
	if !recordOnly.OfferRecall || !recordOnly.RecordOnly {
		t.Fatalf("expected record-only recall surface, got %+v", recordOnly)
	}
	if recordOnly.EvidenceQueryAllowed || recordOnly.HistoryAllowed || recordOnly.WidenAllowed {
		t.Fatalf("record-only surface must not enable query/history/widen: %+v", recordOnly)
	}
	if !recordOnly.AuthorizedViews["scan.summary"] || recordOnly.AuthorizedViews["scan.list"] {
		t.Fatalf("unexpected authorized views: %+v", recordOnly.AuthorizedViews)
	}

	// Help detail for authorized scan.summary succeeds side-effect-free and returns a valid canonical call.
	gateCalls := 0
	detailRes, err := reg.DispatchWithVisibilityAndGate(
		context.Background(),
		recall.Caller{SessionID: "sess-1"},
		authFor(recordOnly),
		authFor(recordOnly),
		func(context.Context, recall.Caller, string, string, map[string]any) error {
			gateCalls++
			return nil
		},
		recallargs.RecordRequest{View: recall.RecordViewHelp, Params: map[string]any{"view": "scan.summary"}},
	)
	testutil.FailErr(t, "help(scan.summary)", err)
	if gateCalls != 0 {
		t.Fatalf("help(scan.summary) invoked operation gate %d times, want 0 (side-effect-free)", gateCalls)
	}
	detail, ok := detailRes.Data.(recall.HelpViewDetail)
	if !ok || detail.CanonicalCall == nil || detail.CanonicalCall.Record.View != "scan.summary" {
		t.Fatalf("unexpected help detail: %+v", detailRes.Data)
	}
}
