package toolapi_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/recall"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scancadence "github.com/lycaon/lycaon/internal/scan/cadence"
	scancfg "github.com/lycaon/lycaon/internal/scan/configuration"
	"github.com/lycaon/lycaon/internal/scan/findings/findingstest"
	"github.com/lycaon/lycaon/internal/scan/scantest"
	scantoolapi "github.com/lycaon/lycaon/internal/scan/toolapi"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/toolsurface"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type stubAccounting struct {
	called   int
	lastArgs map[string]any
	resp     string
	err      error
}

func (s *stubAccounting) QueryWorkflowInventory(_ context.Context, _ string, args map[string]any) (string, error) {
	s.called++
	s.lastArgs = args
	return s.resp, s.err
}

func setupScanRecallParityHarness(t *testing.T, accounting scantoolapi.InventoryAccounting) (*tools.DefaultRegistry, scantoolapi.RecordViewHandlers, *recall.Service, *scanbase.SQLStore, string, string) {
	t.Helper()
	sqlDB := testdbfixture.Open(t, "scan-recall-parity.db")
	store := scanbase.NewSQLStore(sqlDB)
	coord := newTestCoordinator(t, store, nil)
	projectA := t.TempDir()
	projectB := t.TempDir()

	reg := tools.NewDefaultRegistry()
	views := scantoolapi.ResultViews{Reads: store.Reads, FullPasses: store.FullPasses}
	testutil.FailErr(t, "RegisterScanTools", scantoolapi.RegisterScanTools(
		reg, coord, views,
		&scantest.MockRegistry{Scanner: &scantest.MockScanner{}},
		scancadence.New(store, coord, &scantest.MockRegistry{Scanner: &scantest.MockScanner{}}, nil, scancfg.DefaultGatesConfig(), nil),
		nil, nil, accounting,
	))

	// Standalone scan_list/scan_summary/scan_query/scan_compare must NOT be registered; only scan_pack remains.
	for _, retired := range []string{"scan_list", "scan_summary", "scan_query", "scan_compare"} {
		if _, err := reg.Run(context.Background(), retired, nil, scanToolContext("sess-check", projectA)); err == nil {
			t.Fatalf("retired standalone tool %q should not be registered in tool registry", retired)
		}
	}

	recallSvc := recall.NewService(sqlDB, t.TempDir())
	handlers := scantoolapi.NewRecordViewHandlers(coord, views, nil, nil, accounting)
	testutil.FailErr(t, "BindRecallDomainViews", native.BindRecallDomainViews(recallSvc, native.DomainViewBindings{
		ScanList:     handlers.List,
		ScanSummary:  handlers.Summary,
		ScanFindings: handlers.Findings,
		ScanCompare:  handlers.Compare,
	}))
	recallSvc.SetRecordAuthorizer(native.TurnReachRecordAuthorizer(recallSvc.RecordRegistry()))
	recallSvc.SetRecordOperationGate(func(context.Context, recall.Caller, string, string, map[string]any) error {
		return nil
	})
	testutil.FailErr(t, "RegisterRecallTool", native.RegisterRecallTool(reg, recallSvc))
	return reg, handlers, recallSvc, store, projectA, projectB
}

func recallToolContext(sessionID, projectDir string, views []string, offered ...string) tools.ToolContext {
	tctx := scanToolContext(sessionID, projectDir)
	tctx.Turn.TurnOfferedToolNames = offered
	tctx.Turn.TurnRecallViews = views
	if len(views) > 0 {
		grants := make(map[string]bool, len(views))
		for _, v := range views {
			grants[v] = true
		}
		tctx.Turn.RecallViewGrants = grants
	}
	tctx.Turn.TurnRootCountKnown = true
	tctx.Turn.TurnRootCount = 1
	tctx.Turn.TurnToolPlan = toolsurface.Compile(offered, offered)
	return tctx
}

func decodeJSONMap(t *testing.T, label, raw string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		testutil.FailErr(t, "decode "+label, err)
	}
	return m
}

func extractRecallRecordData(t *testing.T, raw string) (map[string]any, *recall.RecordContinuation) {
	t.Helper()
	var env struct {
		Record *struct {
			View        string                     `json:"view"`
			Status      string                     `json:"status"`
			Data        map[string]any             `json:"data"`
			NextRequest *recall.RecordContinuation `json:"next_request,omitempty"`
		} `json:"record"`
	}
	if err := json.Unmarshal([]byte(raw), &env); err != nil {
		testutil.FailErr(t, "decode recall envelope", err)
	}
	if env.Record == nil {
		t.Fatalf("expected recall record envelope, got %s", raw)
	}
	return env.Record.Data, env.Record.NextRequest
}

func TestA11ScanViewsParityTwoProjectsBaselinesAndPacks(t *testing.T) {
	acct := &stubAccounting{
		resp: `{"scan_ids":["sast-new"],"inventory_revision":"rev-1","total_groups":1,"mixed_location_groups":1,"selected_groups":0,"groups":[{"id":"g1","status":"unaccounted","selected":false,"locationless":false,"candidate":false,"mixed_locations":true}]}`,
	}
	reg, handlers, _, store, projectA, projectB := setupScanRecallParityHarness(t, acct)
	ctx := context.Background()

	// Seed two scans in Project A (baseline + latest with resolved, persisted, and new findings)
	// plus a second scanner scan for multi-engine pack & one scan in Project B for isolation.
	persisted := findingstest.Finding("rule-persist", wire.FindingLevelMedium, "", "pkg/a.go", 10)
	resolved := findingstest.Finding("rule-resolved", wire.FindingLevelHigh, "", "pkg/old.go", 20)
	added := findingstest.Finding("rule-new", wire.FindingLevelCritical, "", "pkg/new.go", 30)

	oldA := seedCompareScan(t, store, compareSeedOpts{
		projectDir: projectA,
		findings:   []wire.SecurityFinding{persisted, resolved},
	})
	newA := seedCompareScan(t, store, compareSeedOpts{
		projectDir: projectA,
		findings:   []wire.SecurityFinding{persisted, added},
	})
	otherB := seedCompareScan(t, store, compareSeedOpts{
		projectDir: projectB,
		findings:   []wire.SecurityFinding{findingstest.Finding("rule-b", wire.FindingLevelLow, "", "b.go", 1)},
	})

	// Seed a second scanner in Project A with coverage warnings for multi-engine pack + coverage view.
	canonA, err := scanbase.CanonicalPath(projectA)
	testutil.FailErr(t, "canonA", err)
	newARec, err := store.Reads.Get(ctx, newA)
	testutil.FailErr(t, "get newA", err)
	scaScanID := "scan-sca-pack-1"
	scaFinding := findingstest.Finding("CVE-2026-0001", wire.FindingLevelHigh, "", "go.mod", 1)
	testutil.FailErr(t, "insert sca scan", store.Runs.Insert(ctx, wire.CodeScan{
		ID:               scaScanID,
		CanonicalPath:    canonA,
		SourceSnapshotID: newARec.SourceSnapshotID,
		ScannerID:        "lycaon-sca",
		Categories:       []wire.ScanCategory{wire.ScanCategorySCA},
		Status:           wire.CodeScanStatusComplete,
		FindingsCount:    1,
		FindingsByLevel:  map[string]int{"high": 1},
		Findings:         []wire.SecurityFinding{scaFinding},
		Warnings: []wire.ScanWarning{
			{Kind: "file_partial_semantics", File: "pkg/broken.go", StartLine: 12, Construct: "indirect", Message: "partial semantics"},
		},
		CreatedAt: time.Now().UTC(),
	}, nil, ""))

	allViews := []string{"scan.list", "scan.summary", "scan.findings", "scan.compare"}
	tctxA := recallToolContext("sess-a", projectA, allViews, "recall")

	// 1. domain list vs recall(scan.list) — host-bound root isolation (Project A only, never Project B).
	legacyListRaw, err := handlers.List(ctx, map[string]any{"limit": 10}, tctxA)
	testutil.FailErr(t, "domain scan.list", err)
	recallListRaw, err := reg.Run(ctx, "recall", map[string]any{
		"record": map[string]any{"view": "scan.list", "params": map[string]any{"limit": 10}},
	}, tctxA)
	testutil.FailErr(t, "recall scan.list", err)
	recallListData, _ := extractRecallRecordData(t, recallListRaw)
	if !reflect.DeepEqual(decodeJSONMap(t, "domain list", legacyListRaw), recallListData) {
		t.Fatalf("scan.list parity mismatch:\ndomain=%s\nrecall=%v", legacyListRaw, recallListData)
	}

	// 2. domain summary vs recall(scan.summary) — single scan + multi-engine pack + action-card facts.
	for _, tc := range []struct {
		name   string
		params map[string]any
	}{
		{"single summary", map[string]any{"scan_ids": []any{newA}, "view": "summary"}},
		{"single full", map[string]any{"scan_ids": []any{newA}, "view": "full"}},
		{"multi-engine pack", map[string]any{"scan_ids": []any{newA, scaScanID}, "view": "summary"}},
	} {
		t.Run("summary/"+tc.name, func(t *testing.T) {
			legacyCtx := recallToolContext("sess-a", projectA, allViews, "recall")
			recallCtx := recallToolContext("sess-a", projectA, allViews, "recall")
			legacyRaw, err := handlers.Summary(ctx, tc.params, legacyCtx)
			testutil.FailErr(t, "domain scan.summary", err)
			recallRaw, err := reg.Run(ctx, "recall", map[string]any{
				"record": map[string]any{"view": "scan.summary", "params": tc.params},
			}, recallCtx)
			testutil.FailErr(t, "recall scan.summary", err)
			recallData, _ := extractRecallRecordData(t, recallRaw)
			if !reflect.DeepEqual(decodeJSONMap(t, "domain summary", legacyRaw), recallData) {
				t.Fatalf("scan.summary parity mismatch:\ndomain=%s\nrecall=%v", legacyRaw, recallData)
			}
		})
	}

	// 3. domain findings vs recall(scan.findings) — findings, groups, coverage, and accounting projections.
	for _, tc := range []struct {
		name   string
		params map[string]any
	}{
		{"findings filtered", map[string]any{"scan_ids": []any{newA}, "view": "findings", "level": "critical", "limit": 1}},
		{"findings groups", map[string]any{"scan_ids": []any{newA, scaScanID}, "view": "groups", "limit": 1}},
		{"findings coverage", map[string]any{"scan_ids": []any{scaScanID}, "view": "coverage", "warning_kind": "file_partial_semantics"}},
		{"findings accounting", map[string]any{
			"scan_ids":           []any{"sast-new"},
			"view":               "accounting",
			"inventory_revision": "rev-1",
			"selector":           map[string]any{"scanner": "sast", "paths": []any{"pkg/**"}},
		}},
	} {
		t.Run("findings/"+tc.name, func(t *testing.T) {
			legacyRaw, err := handlers.Findings(ctx, tc.params, tctxA)
			testutil.FailErr(t, "domain scan.findings", err)
			recallRaw, err := reg.Run(ctx, "recall", map[string]any{
				"record": map[string]any{"view": "scan.findings", "params": tc.params},
			}, tctxA)
			testutil.FailErr(t, "recall scan.findings", err)
			recallData, nextReq := extractRecallRecordData(t, recallRaw)
			if !reflect.DeepEqual(decodeJSONMap(t, "domain query", legacyRaw), recallData) {
				t.Fatalf("scan.findings parity mismatch:\ndomain=%s\nrecall=%v", legacyRaw, recallData)
			}
			if tc.name == "findings groups" {
				if nextReq == nil || nextReq.Record.View != "scan.findings" {
					t.Fatalf("expected canonical next_request for paged groups, got %+v", nextReq)
				}
			}
		})
	}

	// 4. domain compare vs recall(scan.compare) — explicit baseline, inferred baseline, and cross-project rejection.
	for _, tc := range []struct {
		name   string
		params map[string]any
	}{
		{"explicit baseline", map[string]any{"old_scan_id": oldA, "new_scan_id": newA}},
		{"inferred baseline", map[string]any{"new_scan_id": newA}},
	} {
		t.Run("compare/"+tc.name, func(t *testing.T) {
			legacyRaw, err := handlers.Compare(ctx, tc.params, tctxA)
			testutil.FailErr(t, "domain scan.compare", err)
			recallRaw, err := reg.Run(ctx, "recall", map[string]any{
				"record": map[string]any{"view": "scan.compare", "params": tc.params},
			}, tctxA)
			testutil.FailErr(t, "recall scan.compare", err)
			recallData, _ := extractRecallRecordData(t, recallRaw)
			if !reflect.DeepEqual(decodeJSONMap(t, "domain compare", legacyRaw), recallData) {
				t.Fatalf("scan.compare parity mismatch:\ndomain=%s\nrecall=%v", legacyRaw, recallData)
			}
		})
	}

	// Cross-project compare rejection parity (SCAN_COMPARE_PROJECT_MISMATCH or SCAN_COMPARE_OLD_NOT_FOUND).
	_, legacyCrossErr := handlers.Compare(ctx, map[string]any{"old_scan_id": otherB, "new_scan_id": newA}, tctxA)
	_, recallCrossErr := reg.Run(ctx, "recall", map[string]any{
		"record": map[string]any{"view": "scan.compare", "params": map[string]any{"old_scan_id": otherB, "new_scan_id": newA}},
	}, tctxA)
	var legacyRej, recallRej *toolrejection.ToolReject
	if !errors.As(legacyCrossErr, &legacyRej) || !errors.As(recallCrossErr, &recallRej) || legacyRej.Code != recallRej.Code {
		t.Fatalf("cross-project compare reject mismatch: domain=%v recall=%v", legacyCrossErr, recallCrossErr)
	}

	// 5. Denied operation enforcement: generic recall without scan.findings authorized must deny scan.findings.
	deniedCtx := recallToolContext("sess-a", projectA, []string{"scan.list"}, "recall")
	_, err = reg.Run(toolreach.WithRequest(ctx, tools.TurnReach(deniedCtx)), "recall", map[string]any{
		"record": map[string]any{"view": "scan.findings", "params": map[string]any{"scan_ids": []any{newA}}},
	}, deniedCtx)
	var scopeRej *toolrejection.ToolReject
	if !errors.As(err, &scopeRej) || scopeRej.Code != "RECALL_SCOPE_NOT_PERMITTED" {
		t.Fatalf("denied scan.findings err = %v, want RECALL_SCOPE_NOT_PERMITTED", err)
	}
}

func TestRecordViewHandlersRejectWhenSecurityScannersDisabledAndRejectProjectDir(t *testing.T) {
	ctx := context.Background()
	secStore, err := settings.NewSecurityScannersStoreAt(filepath.Join(t.TempDir(), "global-security-scanners.yaml"))
	testutil.FailErr(t, "NewSecurityScannersStoreAt", err)
	disabled := false
	testutil.FailErr(t, "disable security scanners", secStore.PutGlobal(settings.SecurityScannersUserOverlay{Enabled: &disabled}))

	acct := &stubAccounting{resp: "{}"}
	handlers := scantoolapi.NewRecordViewHandlers(nil, scantoolapi.ResultViews{}, nil, secStore, acct)
	tctx := scanToolContext("sess-disabled", t.TempDir())
	for name, fn := range map[string]tools.ToolHandler{
		"list":     handlers.List,
		"summary":  handlers.Summary,
		"findings": handlers.Findings,
		"compare":  handlers.Compare,
	} {
		_, err := fn(ctx, map[string]any{}, tctx)
		var rej *toolrejection.ToolReject
		if !errors.As(err, &rej) || rej.Code != "SECURITY_DISABLED" {
			t.Fatalf("%s with scanners disabled: err = %v, want SECURITY_DISABLED", name, err)
		}
	}

	enabled := true
	testutil.FailErr(t, "re-enable security scanners", secStore.PutGlobal(settings.SecurityScannersUserOverlay{Enabled: &enabled}))
	_, err = handlers.Findings(ctx, map[string]any{
		"view":        "accounting",
		"project_dir": filepath.Join(t.TempDir(), "other"),
	}, tctx)
	var dirRej *toolrejection.ToolReject
	if !errors.As(err, &dirRej) || dirRej.Code != scantoolapi.ScanProjectDirHostBoundCode {
		t.Fatalf("findings accounting with supplied project_dir: err = %v, want %s", err, scantoolapi.ScanProjectDirHostBoundCode)
	}
	if acct.called != 0 {
		t.Fatalf("supplied project_dir must reject before accounting dispatch, got acct.called = %d", acct.called)
	}

	// Model-facing argument validation diagnostics name recall rather than retired scan_query.
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{name: "selector without accounting view", args: map[string]any{"scan_ids": []any{"scan-1"}, "selector": map[string]any{"scanner": "sast"}}},
		{name: "inventory_revision without groups view", args: map[string]any{"scan_ids": []any{"scan-1"}, "inventory_revision": "rev-1"}},
	} {
		_, err = handlers.Findings(ctx, tc.args, tctx)
		var argsRej *toolrejection.ToolReject
		if !errors.As(err, &argsRej) || argsRej.Code != "TOOL_ARGS_INVALID" || argsRej.Data["tool"] != "recall" {
			t.Fatalf("%s: err = %v, want TOOL_ARGS_INVALID with tool=recall", tc.name, err)
		}
	}
}

func TestScanPackReceiptsHonorRecallViewReachAndValidFollowUpArgs(t *testing.T) {
	reg := recall.NewStockRecordRegistry()
	for _, req := range []recall.RecordRequest{
		{View: "scan.summary", Params: map[string]any{"pass_id": "pass-1"}},
		{View: "scan.summary", Params: map[string]any{"scan_ids": []any{"scan-1"}, "view": "full"}},
		{View: "scan.findings", Params: map[string]any{"scan_ids": []any{"scan-1"}}},
	} {
		testutil.FailErr(t, "validate follow-up "+req.View, reg.ValidateRequest(req))
	}

	pass := scanbase.FullPass{
		ID: "pass-1",
		Members: []scanbase.FullPassMember{
			{ScannerID: "sast", Phase: wire.FullPassMemberWaitingForPass},
		},
	}
	views := scantoolapi.ResultViews{}

	authorizedCtx := toolreach.WithRequest(t.Context(), tools.TurnReach(recallToolContext("sess-auth", t.TempDir(), []string{"scan.summary", "scan.findings"}, "recall")))
	authRaw, err := views.FullPassReceipt(authorizedCtx, pass, scantoolapi.ReceiptOptions{})
	testutil.FailErr(t, "FullPassReceipt authorized", err)
	var authRes scantoolapi.ScanPackToolResult
	testutil.FailErr(t, "decode authorized FullPassReceipt", json.Unmarshal([]byte(authRaw), &authRes))
	if authRes.Status != wire.CodeScanStatusPending || authRes.PassID != "pass-1" {
		t.Fatalf("authorized FullPassReceipt = %+v, want pending pass-1", authRes)
	}
	if strings.Contains(authRes.Message, "scan_summary") || strings.Contains(authRes.Message, "scan_query") {
		t.Fatalf("authorized FullPassReceipt leaked retired tool name: %q", authRes.Message)
	}
	if !strings.Contains(authRes.Message, "scan.summary") {
		t.Fatalf("authorized FullPassReceipt should guide to reachable scan.summary: %q", authRes.Message)
	}

	explicitlyDenied := recallToolContext("sess-explicit-deny", t.TempDir(), []string{"scan.summary", "scan.findings"}, "recall")
	explicitlyDenied.Turn.RecallViewDenies = map[string]bool{"scan.summary": true, "scan.findings": true}
	recallDenied := recallToolContext("sess-recall-deny", t.TempDir(), []string{"scan.summary", "scan.findings"}, "recall")
	recallDenied.Turn.RecallExplicitlyDenied = true

	for name, deniedCtx := range map[string]context.Context{
		"no reach":        t.Context(),
		"scan.list only":  toolreach.WithRequest(t.Context(), tools.TurnReach(recallToolContext("sess-denied", t.TempDir(), []string{"scan.list"}, "recall"))),
		"generic no view": toolreach.WithRequest(t.Context(), tools.TurnReach(recallToolContext("sess-generic", t.TempDir(), nil, "recall"))),
		"view deny map":   toolreach.WithRequest(t.Context(), tools.TurnReach(explicitlyDenied)),
		"recall denied":   toolreach.WithRequest(t.Context(), tools.TurnReach(recallDenied)),
	} {
		raw, err := views.FullPassReceipt(deniedCtx, pass, scantoolapi.ReceiptOptions{})
		testutil.FailErr(t, "FullPassReceipt "+name, err)
		var res scantoolapi.ScanPackToolResult
		testutil.FailErr(t, "decode "+name, json.Unmarshal([]byte(raw), &res))
		if strings.Contains(res.Message, "scan_summary") || strings.Contains(res.Message, "scan_query") || strings.Contains(res.Message, "scan.summary") || strings.Contains(res.Message, "scan.findings") {
			t.Fatalf("%s FullPassReceipt must emit neutral recovery without unavailable views or retired tools: %q", name, res.Message)
		}
	}

	// Emitted scan_ids pack cases (pending, incomplete coverage, complete with findings) via ResultViews.Summary.
	registry, handlers, _, store, projectA, _ := setupScanRecallParityHarness(t, nil)
	canonA, err := scanbase.CanonicalPath(projectA)
	testutil.FailErr(t, "canonA", err)
	companionID := seedCompareScan(t, store, compareSeedOpts{
		projectDir: projectA,
		findings:   []wire.SecurityFinding{findingstest.Finding("R-comp", wire.FindingLevelLow, "", "comp.go", 1)},
	})
	compRec, err := store.Reads.Get(t.Context(), companionID)
	testutil.FailErr(t, "get companion scan", err)
	pendingID := "scan-pending-reach"
	testutil.FailErr(t, "insert pending scan", store.Runs.Insert(t.Context(), wire.CodeScan{
		ID:               pendingID,
		CanonicalPath:    canonA,
		SourceSnapshotID: compRec.SourceSnapshotID,
		ScannerID:        "lycaon-sast",
		Categories:       []wire.ScanCategory{wire.ScanCategorySecurity},
		Status:           wire.CodeScanStatusRunning,
		CreatedAt:        time.Now().UTC(),
	}, nil, ""))
	incompleteID := "scan-incomplete-reach"
	testutil.FailErr(t, "insert incomplete scan", store.Runs.Insert(t.Context(), wire.CodeScan{
		ID:               incompleteID,
		CanonicalPath:    canonA,
		SourceSnapshotID: compRec.SourceSnapshotID,
		ScannerID:        "lycaon-sast",
		Categories:       []wire.ScanCategory{wire.ScanCategorySecurity},
		Status:           wire.CodeScanStatusComplete,
		CoverageStatus:   wire.ScanCoveragePartial,
		FindingsCount:    1,
		FindingsByLevel:  map[string]int{"medium": 1},
		Findings:         []wire.SecurityFinding{findingstest.Finding("R-inc", wire.FindingLevelMedium, "", "inc.go", 1)},
		Warnings: []wire.ScanWarning{
			{Kind: "file_partial_semantics", File: "inc.go", StartLine: 1, Construct: "indirect", Message: "partial semantics"},
		},
		CreatedAt: time.Now().UTC(),
	}, nil, ""))
	completeID := seedCompareScan(t, store, compareSeedOpts{
		projectDir: projectA,
		findings:   []wire.SecurityFinding{findingstest.Finding("R-ok", wire.FindingLevelHigh, "", "ok.go", 1)},
	})

	checkCoverageRequests(t, registry, store, projectA, incompleteID, companionID)
	for _, tc := range []struct {
		name     string
		scanIDs  []any
		wantView string
	}{
		{name: "pending scan_ids", scanIDs: []any{pendingID, companionID}, wantView: "scan.summary"},
		{name: "incomplete coverage scan_ids", scanIDs: []any{incompleteID, companionID}, wantView: "scan.summary"},
		{name: "complete findings scan_ids", scanIDs: []any{completeID, companionID}, wantView: "scan.findings"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tctxAuth := recallToolContext("sess-scan-auth", projectA, []string{"scan.summary", "scan.findings"}, "recall")
			authRaw, err := handlers.Summary(toolreach.WithRequest(t.Context(), tools.TurnReach(tctxAuth)), map[string]any{"scan_ids": tc.scanIDs}, tctxAuth)
			testutil.FailErr(t, tc.name+" authorized", err)
			var authOut scantoolapi.ScanPackToolResult
			testutil.FailErr(t, tc.name+" decode authorized", json.Unmarshal([]byte(authRaw), &authOut))
			if strings.Contains(authOut.Message, "scan_summary") || strings.Contains(authOut.Message, "scan_query") {
				t.Fatalf("%s authorized leaked retired tool name: %q", tc.name, authOut.Message)
			}
			if tc.scanIDs[0] != incompleteID && len(authOut.NextRequests) != 0 {
				t.Fatal("non-gap receipt offered coverage requests")
			}
			if !strings.Contains(authOut.Message, tc.wantView) {
				t.Fatalf("%s authorized should guide to reachable %s: %q", tc.name, tc.wantView, authOut.Message)
			}

			tctxDeny := recallToolContext("sess-scan-deny", projectA, []string{"scan.summary", "scan.findings"}, "recall")
			tctxDeny.Turn.RecallViewDenies = map[string]bool{"scan.summary": true, "scan.findings": true}
			denyRaw, err := handlers.Summary(toolreach.WithRequest(t.Context(), tools.TurnReach(tctxDeny)), map[string]any{"scan_ids": tc.scanIDs}, tctxDeny)
			testutil.FailErr(t, tc.name+" denied", err)
			var denyOut scantoolapi.ScanPackToolResult
			testutil.FailErr(t, tc.name+" decode denied", json.Unmarshal([]byte(denyRaw), &denyOut))
			if len(denyOut.NextRequests) > 0 || strings.Contains(denyOut.Message, "scan_summary") || strings.Contains(denyOut.Message, "scan_query") || strings.Contains(denyOut.Message, "scan.summary") || strings.Contains(denyOut.Message, "scan.findings") {
				t.Fatalf("%s denied must emit neutral recovery: %q", tc.name, denyOut.Message)
			}
		})
	}
}

type memScanAccountingOutcomes struct {
	records map[string]scratchexport.ExportOutcome
}

func (m *memScanAccountingOutcomes) RecordExportOutcome(_ context.Context, sessionID, invocationID string, outcome scratchexport.ExportOutcome) error {
	m.records[sessionID+"\x00"+invocationID] = outcome
	return nil
}

func (m *memScanAccountingOutcomes) LookupExportOutcome(_ context.Context, sessionID, invocationID string) (scratchexport.ExportOutcome, bool, error) {
	rec, ok := m.records[sessionID+"\x00"+invocationID]
	return rec, ok, nil
}

func TestScanFindingsAccountingSaveAsPreservesRevisionCountsAndGaps(t *testing.T) {
	acct := &stubAccounting{
		resp: `{"scan_ids":["sast-open"],"inventory_revision":"rev-42","total_groups":3,"mixed_location_groups":1,"selected_groups":2,"unaccounted_groups":1,"groups":[{"id":"g-gap","status":"unaccounted","selected":false,"locationless":false,"candidate":false,"mixed_locations":true}]}`,
	}
	reg, _, _, _, projectA, _ := setupScanRecallParityHarness(t, acct)
	ctx := t.Context()

	scratchDir := t.TempDir()
	metaDir := t.TempDir()
	outcomes := &memScanAccountingOutcomes{records: map[string]scratchexport.ExportOutcome{}}
	exportSvc := scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), outcomes)

	tctx := recallToolContext("sess-acct", projectA, []string{"scan.findings"}, "recall")
	tctx.Invocation.ID = "inv-scan-acct-1"
	tctx.Host.SessionScratchDir = scratchDir
	tctx.Host.SessionScratchExportMetaDir = metaDir
	tctx.Host.MaxToolSpillBytes = 1 << 20
	tctx.Host.ScratchExport = exportSvc
	tctx.Host.AuthorizeScratchWrite = func(context.Context, scratchexport.Destination) error { return nil }
	tctx.Effects.Out = &tools.ToolInvocationOut{}

	args := map[string]any{
		"record": map[string]any{
			"view": "scan.findings",
			"params": map[string]any{
				"scan_ids":           []any{"sast-open"},
				"view":               "accounting",
				"inventory_revision": "rev-42",
				"selector":           map[string]any{"scanner": "sast", "paths": []any{"pkg/**"}},
			},
		},
		"save_as": "accounting.json",
	}
	raw, err := reg.Run(ctx, "recall", args, tctx)
	testutil.FailErr(t, "recall scan.findings accounting save_as", err)
	if acct.called != 1 {
		t.Fatalf("accounting calls = %d, want 1", acct.called)
	}

	var env struct {
		Saved scratchexport.SavedSummary `json:"saved"`
		View  string                     `json:"view"`
	}
	testutil.FailErr(t, "decode compact saved envelope", json.Unmarshal([]byte(raw), &env))
	if env.Saved.Path != "@scratch/accounting.json" || env.View != "scan.findings" {
		t.Fatalf("unexpected compact envelope: %+v", env)
	}

	savedBytes, err := os.ReadFile(filepath.Join(scratchDir, "accounting.json"))
	testutil.FailErr(t, "read saved accounting.json", err)
	var saved recall.Result
	testutil.FailErr(t, "decode saved recall.Result", json.Unmarshal(savedBytes, &saved))
	if saved.Record == nil || saved.Record.View != "scan.findings" {
		t.Fatalf("expected saved scan.findings record, got %+v", saved)
	}
	data, ok := saved.Record.Data.(map[string]any)
	if !ok {
		t.Fatalf("expected accounting object data, got %T", saved.Record.Data)
	}
	if data["inventory_revision"] != "rev-42" || data["total_groups"] != float64(3) || data["unaccounted_groups"] != float64(1) {
		t.Fatalf("accounting revision/counts mismatch: %+v", data)
	}
	groups, _ := data["groups"].([]any)
	if len(groups) != 1 || groups[0].(map[string]any)["status"] != "unaccounted" {
		t.Fatalf("expected unaccounted gap preserved, got %+v", data["groups"])
	}

	// Replay on same invocation ID after removing working copy must not re-query accounting.
	testutil.FailErr(t, "remove working copy", os.Remove(filepath.Join(scratchDir, "accounting.json")))
	replayed, err := reg.Run(ctx, "recall", args, tctx)
	testutil.FailErr(t, "recall scan.findings accounting replay", err)
	if replayed != raw || acct.called != 1 {
		t.Fatalf("replay mismatch or extra accounting call: called=%d replayed=%s", acct.called, replayed)
	}
}

func checkCoverageRequests(t *testing.T, registry *tools.DefaultRegistry, store *scanbase.SQLStore, project, incompleteID, companionID string) {
	t.Helper()
	views := scantoolapi.ResultViews{Reads: store.Reads}
	pass := scanbase.FullPass{ID: "gap", Members: []scanbase.FullPassMember{
		{Phase: wire.FullPassMemberStarted, Scan: &wire.CodeScan{ID: incompleteID}},
		{Phase: wire.FullPassMemberStarted, Scan: &wire.CodeScan{ID: companionID}},
	}}
	read := func(t *testing.T, ctx context.Context, p scanbase.FullPass) scantoolapi.ScanPackToolResult {
		t.Helper()
		raw, err := views.FullPassReceipt(ctx, p, scantoolapi.ReceiptOptions{})
		testutil.FailErr(t, "coverage receipt", err)
		var out scantoolapi.ScanPackToolResult
		testutil.FailErr(t, "decode coverage receipt", json.Unmarshal([]byte(raw), &out))
		return out
	}
	const diagnostics, findings = "scan.summary", "scan.findings"
	both := []string{diagnostics, findings}
	for _, grants := range [][]string{both, {diagnostics}, {findings}, nil} {
		t.Run("coverage_"+strings.Join(grants, "_"), func(t *testing.T) {
			tc := recallToolContext("sess-coverage", project, grants, "recall")
			ctx := toolreach.WithRequest(t.Context(), tools.TurnReach(tc))
			out := read(t, ctx, pass)
			if len(out.NextRequests) != len(grants) || out.Status != wire.CodeScanStatusComplete || out.FindingsCount != 2 || len(out.PerScan[0].WarningSummary) == 0 {
				t.Fatalf("wrong coverage or reach: %+v", out)
			}
			for _, view := range grants {
				key := "findings"
				params := map[string]any{"scan_ids": []any{incompleteID, companionID}}
				if view == diagnostics {
					key = "diagnostics"
					params["view"] = "full"
				}
				want := map[string]any{"record": map[string]any{"view": view, "params": params}}
				args := out.NextRequests[key]
				if !reflect.DeepEqual(args, want) {
					t.Fatalf("wrong %s request: %+v", view, args)
				}
				data, err := registry.Run(ctx, "recall", args, tc)
				testutil.FailErr(t, "execute "+view, err)
				record, _ := extractRecallRecordData(t, data)
				follow, _ := record["next_requests"].(map[string]any)
				if len(record) == 0 || (view == diagnostics && follow["diagnostics"] != nil) {
					t.Fatalf("empty or recursive %s result", view)
				}
			}
		})
	}
	tc := recallToolContext("sess-coverage", project, both, "recall")
	ctx := toolreach.WithRequest(t.Context(), tools.TurnReach(tc))
	single := pass
	single.Members = single.Members[:1]
	result := read(t, ctx, single)
	if len(result.NextRequests) != 2 {
		t.Fatal("single engine lost its follow-ups")
	}
	for key, args := range result.NextRequests {
		raw, err := registry.Run(ctx, "recall", args, tc)
		testutil.FailErr(t, key, err)
		record, _ := extractRecallRecordData(t, raw)
		if len(record) == 0 {
			t.Fatal("missing single-engine data")
		}
	}
	checkZeroFindingCoverage(t, ctx, store, pass)
	for _, phase := range []wire.FullPassMemberPhase{wire.FullPassMemberWaitingForPass, wire.FullPassMemberNotStarted} {
		partial := pass
		partial.Members = append(partial.Members, scanbase.FullPassMember{Phase: phase, ScannerID: "delayed"})
		out := read(t, ctx, partial)
		if out.Status == wire.CodeScanStatusComplete || len(out.NextRequests) > 0 {
			t.Fatal("incomplete pass leaked a finished subset")
		}
	}
	tc.Turn.TurnOfferedToolNames = []string{"request_tools"}
	tc.Turn.TurnToolPlan = toolsurface.Compile(tc.Turn.TurnOfferedToolNames, []string{"recall"})
	deferred := read(t, toolreach.WithRequest(t.Context(), tools.TurnReach(tc)), pass)
	if len(deferred.NextRequests) > 0 || !strings.Contains(deferred.Message, "request_tools") {
		t.Fatal("deferred view bypassed loading")
	}
	tc.Turn.TurnOfferedToolNames = []string{"recall"}
	tc.Turn.TurnOfferedToolSchemas = map[string]map[string]any{"recall": {"properties": map[string]any{"query": map[string]any{"type": "string"}}}}
	projected := read(t, toolreach.WithRequest(t.Context(), tools.TurnReach(tc)), pass)
	if len(projected.NextRequests) > 0 || strings.Contains(projected.Message, "recall") {
		t.Fatal("query-only projection offered a record")
	}
}

func checkZeroFindingCoverage(t *testing.T, ctx context.Context, store *scanbase.SQLStore, pass scanbase.FullPass) {
	t.Helper()
	scan, err := store.Reads.Get(ctx, pass.Members[0].Scan.ID)
	testutil.FailErr(t, "read partial scan", err)
	empty := wire.CodeScan{ID: "empty-gap", CanonicalPath: scan.CanonicalPath, SourceSnapshotID: scan.SourceSnapshotID, ScannerID: scan.ScannerID, Categories: scan.Categories, Status: wire.CodeScanStatusComplete, CoverageStatus: wire.ScanCoveragePartial, CreatedAt: time.Now().UTC(), Warnings: []wire.ScanWarning{{Kind: "file_partial_semantics", File: "no-sites.go", StartLine: 1, Construct: "indirect", Message: "partial semantics"}}}
	testutil.FailErr(t, "insert zero-finding gap", store.Runs.Insert(ctx, empty, nil, ""))
	pass.Members = []scanbase.FullPassMember{{Phase: wire.FullPassMemberStarted, Scan: &empty}}
	views := scantoolapi.ResultViews{Reads: store.Reads}
	raw, err := views.FullPassReceipt(ctx, pass, scantoolapi.ReceiptOptions{})
	testutil.FailErr(t, "read zero-finding gap", err)
	var out scantoolapi.ScanPackToolResult
	testutil.FailErr(t, "decode zero-finding gap", json.Unmarshal([]byte(raw), &out))
	if out.NextRequests["diagnostics"] == nil || out.NextRequests["findings"] != nil {
		t.Fatal("empty scan should only offer coverage diagnostics")
	}
}
