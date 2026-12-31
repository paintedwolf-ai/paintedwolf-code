package toolapi_test

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/advisory"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/projectroot"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scancadence "github.com/lycaon/lycaon/internal/scan/cadence"
	scancfg "github.com/lycaon/lycaon/internal/scan/configuration"
	scanexecution "github.com/lycaon/lycaon/internal/scan/execution"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/internal/scan/scantest"
	"github.com/lycaon/lycaon/internal/scan/testfixture"
	scantoolapi "github.com/lycaon/lycaon/internal/scan/toolapi"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestScanPackToolReturnsEnqueueReceipt(t *testing.T) {
	t.Setenv("LYCAON_TEST", "1")

	sqlDB := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, sqlDB, "sess-1", testdbseed.DefaultProjectID)

	projectDir := t.TempDir()
	testutil.FailErr(t, "write fixture file", os.WriteFile(filepath.Join(projectDir, "main.go"), []byte("package main\n"), 0o600))
	store := scanbase.NewSQLStore(sqlDB)
	coord := newTestCoordinator(t, store, staticHead{sha: "abc"})
	toolReg := tools.NewDefaultRegistry()
	scannerReg := &fanOutMockRegistry{scanners: []scanbase.CodeScanner{
		&scantest.MockScanner{
			IDVal:        "lycaon-sca",
			CategoryList: []api.ScanCategory{api.ScanCategorySCA, api.ScanCategorySecurity},
			Result:       &scanoutput.Result{FindingsCount: 54},
		},
		&scantest.MockScanner{
			IDVal:        "lycaon-secrets",
			CategoryList: []api.ScanCategory{api.ScanCategorySecret, api.ScanCategorySecurity},
			Result:       &scanoutput.Result{FindingsCount: 0},
		},
		&scantest.MockScanner{
			IDVal:        "lycaon-sast",
			CategoryList: []api.ScanCategory{api.ScanCategorySAST, api.ScanCategorySecurity},
			Result:       &scanoutput.Result{FindingsCount: 0},
		},
	}}
	if err := scantoolapi.RegisterScanTools(toolReg, coord, scantoolapi.ResultViews{Reads: store.Reads, FullPasses: store.FullPasses, ResolveScope: attachedPackScope}, scannerReg, scancadence.New(store, coord, scannerReg, nil, scancfg.DefaultGatesConfig(), nil), nil, nil, nil); err != nil {
		testutil.FailErr(t, "scan.RegisterScanTools failed", err)
	}

	out, err := toolReg.Run(context.Background(), "scan_pack", map[string]any{
		"categories": []any{"all"},
	}, scanToolContext("sess-1", projectDir))
	testutil.FailErr(t, "reg.Run failed", err)

	// Each reply is decoded on its own, so a missing field cannot borrow the previous reply's value.
	decode := func(what string) scantoolapi.ScanPackToolResult {
		t.Helper()
		var payload scantoolapi.ScanPackToolResult
		testutil.FailErr(t, "decode "+what, json.Unmarshal([]byte(out), &payload))
		return payload
	}
	payload := decode("scan_pack")
	if payload.Status != api.CodeScanStatusPending || payload.WaitTimedOut {
		t.Fatalf("status = %q body=%s want pending", payload.Status, out)
	}
	if len(payload.ScanIDs) != 3 {
		t.Fatalf("scan_ids = %v, want 3 engines", payload.ScanIDs)
	}

	out, err = toolReg.Run(context.Background(), "scan_pack", map[string]any{
		"categories": []any{"all"}, "completion": "summary", "timeout_ms": 25,
	}, scanToolContext("sess-1", projectDir))
	testutil.FailErr(t, "timed scan_pack", err)
	payload = decode("timed scan_pack")
	if payload.Status != api.CodeScanStatusPending || !payload.WaitTimedOut {
		t.Fatalf("timed receipt = %#v", payload)
	}

	out, err = toolReg.Run(context.Background(), "scan_pack", map[string]any{
		"categories": []any{"all"}, "paths": []any{"main.go"},
	}, scanToolContext("sess-1", projectDir))
	testutil.FailErr(t, "path scan_pack", err)
	payload = decode("path scan_pack")
	if len(payload.ScanIDs) == 0 || payload.WaitTimedOut {
		t.Fatalf("path receipt = %#v", payload)
	}

	out, err = toolReg.Run(context.Background(), "scan_pack", map[string]any{
		"categories": []any{"all"}, "paths": []any{"main.go"}, "completion": "summary", "timeout_ms": float64(25),
	}, scanToolContext("sess-1", projectDir))
	testutil.FailErr(t, "timed path scan_pack", err)
	payload = decode("timed path scan_pack")
	if payload.Status != api.CodeScanStatusPending || !payload.WaitTimedOut {
		t.Fatalf("timed path receipt = %#v", payload)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = toolReg.Run(canceledCtx, "scan_pack", map[string]any{
		"categories": []any{"all"}, "paths": []any{"main.go"}, "completion": "summary", "timeout_ms": 250,
	}, scanToolContext("sess-1", projectDir))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled path scan_pack err = %v, want context.Canceled", err)
	}
}

func TestScanPackToolCanWaitForSummary(t *testing.T) {
	t.Setenv("LYCAON_TEST", "1")

	sqlDB := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, sqlDB, "sess-1", testdbseed.DefaultProjectID)

	projectDir := t.TempDir()
	testutil.FailErr(t, "write fixture file", os.WriteFile(filepath.Join(projectDir, "main.go"), []byte("package main\n"), 0o600))
	store := scanbase.NewSQLStore(sqlDB)
	coord := newTestCoordinator(t, store, staticHead{sha: "abc"})
	scannerReg := &fanOutMockRegistry{scanners: []scanbase.CodeScanner{
		&scantest.MockScanner{
			IDVal: "scanner-a", CategoryList: []api.ScanCategory{api.ScanCategorySecurity},
			Result: &scanoutput.Result{FindingsCount: 0},
		},
	}}
	toolReg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "RegisterScanTools", scantoolapi.RegisterScanTools(toolReg, coord, scantoolapi.ResultViews{Reads: store.Reads, FullPasses: store.FullPasses}, scannerReg, scancadence.New(store, coord, scannerReg, nil, scancfg.DefaultGatesConfig(), nil), nil, nil, nil))

	runnerConfig := scancfg.DefaultRunnerConfig()
	runner := scanexecution.NewRunner(store, scannerReg, scantest.DiscardIngester{}, runnerConfig, nil)
	runner.Snapshots = coord.SnapshotStore()
	runCtx, cancel := context.WithCancel(t.Context())
	runnerDone := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		<-runnerDone
	})
	go func() {
		defer close(runnerDone)
		_ = runner.Run(runCtx)
	}()

	out, err := toolReg.Run(t.Context(), "scan_pack", map[string]any{
		"categories": []any{"security"}, "completion": "summary", "timeout_ms": 3000,
	}, scanToolContext("sess-1", projectDir))
	testutil.FailErr(t, "scan_pack summary", err)
	var payload scantoolapi.ScanPackToolResult
	testutil.FailErr(t, "decode scan_pack summary", json.Unmarshal([]byte(out), &payload))
	if payload.Status != api.CodeScanStatusComplete || payload.WaitTimedOut {
		t.Fatalf("summary receipt = %#v", payload)
	}
	if len(payload.ScanIDs) != 1 {
		t.Fatalf("summary receipt = %#v", payload)
	}
}

// projectRegistry selects a scanner for projects that the device does not select.
type projectRegistry struct {
	fanOutMockRegistry
	unread error
	// last answers while the selection can't be read.
	last bool
}

func (*projectRegistry) List(...api.ScanCategory) ([]scanbase.ScannerMeta, error) { return nil, nil }

func (r *projectRegistry) SelectForProject(_ context.Context, _ string, categories ...api.ScanCategory) scanbase.Selection {
	scanners, err := r.fanOutMockRegistry.List(categories...)
	switch {
	case err != nil:
		return scanbase.UnreadSelection(nil, err)
	case r.unread == nil:
		return scanbase.ReadSelection(scanners)
	case r.last:
		return scanbase.UnreadSelection(scanners, r.unread)
	default:
		return scanbase.UnreadSelection(nil, r.unread)
	}
}

func TestScanPackAsksTheProjectsSelection(t *testing.T) {
	broken := errors.New("scanner settings can't be read")
	for name, tc := range map[string]struct {
		unread error
		last   bool
	}{"readable": {}, "unreadable": {unread: broken}, "unreadable with a last selection": {unread: broken, last: true}} {
		t.Run(name, func(t *testing.T) {
			projectDir := t.TempDir()
			testutil.FailErr(t, "write fixture file", os.WriteFile(filepath.Join(projectDir, "main.go"), []byte("package main\n"), 0o600))
			store := scanbase.NewSQLStore(testdbfixture.Open(t, "store.db"))
			coord := newTestCoordinator(t, store, nil)
			registry := &projectRegistry{unread: tc.unread, last: tc.last}
			registry.scanners = []scanbase.CodeScanner{
				&scantest.MockScanner{IDVal: "project-sast", CategoryList: []api.ScanCategory{api.ScanCategorySAST}},
			}
			toolReg := tools.NewDefaultRegistry()
			testutil.FailErr(t, "RegisterScanTools", scantoolapi.RegisterScanTools(toolReg, coord, scantoolapi.ResultViews{Reads: store.Reads, FullPasses: store.FullPasses, ResolveScope: attachedPackScope}, registry, scancadence.New(store, coord, registry, nil, scancfg.DefaultGatesConfig(), nil), nil, nil, nil))
			for form, extra := range map[string]map[string]any{"full pass": nil, "paths": {"paths": []any{"main.go"}}} {
				args := map[string]any{"categories": []any{string(api.ScanCategorySAST)}}
				maps.Copy(args, extra)
				out, err := toolReg.Run(t.Context(), "scan_pack", args, scanToolContext("", projectDir))
				if tc.unread != nil && !tc.last {
					var reject *toolrejection.ToolReject
					if !errors.As(err, &reject) || reject.Data["scan_selection_fault"] != tc.unread.Error() {
						t.Errorf("%s: error = %v, want a rejection with the cause", form, err)
					}
					continue
				}
				testutil.FailErr(t, "scan_pack", err)
				var receipt scantoolapi.ScanPackToolResult
				testutil.FailErr(t, "decode receipt", json.Unmarshal([]byte(out), &receipt))
				want := ""
				if tc.unread != nil {
					want = tc.unread.Error()
				}
				if receipt.SelectionUnread != want || len(receipt.PerScan) != 1 {
					t.Errorf("%s: receipt = %+v, want one scanner and the cause %q", form, receipt, want)
				}
			}
		})
	}
}

func TestScanQueryAggregatesPackAcrossEnginesByPackage(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "store.db")

	projectDir := t.TempDir()
	testutil.FailErr(t, "write fixture file", os.WriteFile(filepath.Join(projectDir, "main.go"), []byte("package main\n"), 0o600))
	store := scanbase.NewSQLStore(sqlDB)
	coord := newTestCoordinator(t, store, nil)
	toolReg := tools.NewDefaultRegistry()
	registry := &fanOutMockRegistry{scanners: []scanbase.CodeScanner{
		&scantest.MockScanner{IDVal: "scanner-a", CategoryList: []api.ScanCategory{api.ScanCategorySCA}},
	}}
	testutil.FailErr(t, "RegisterScanTools", scantoolapi.RegisterScanTools(toolReg, coord, scantoolapi.ResultViews{Reads: store.Reads, FullPasses: store.FullPasses}, registry, scancadence.New(store, coord, registry, nil, scancfg.DefaultGatesConfig(), nil), nil, nil, nil))

	ids := []string{"pack-scan-a", "pack-scan-b"}
	for index, id := range ids {
		finding := scanfindings.BuildSecurityFinding(scanfindings.FindingBuildOpts{
			DriverID: []string{"scanner-a", "scanner-b"}[index],
			RuleID:   advisory.RuleID(advisory.BuildAdvisoryRef("CVE-2026-1234")), Level: api.FindingLevelHigh,
			Kind:     api.FindingKindSCA,
			Advisory: testfixture.AdvisoryWithPackage("CVE-2026-1234", "example/module", "1.2.3", "go"),
		})
		record := api.CodeScan{
			ID: id, CanonicalPath: projectDir, Categories: []api.ScanCategory{api.ScanCategorySCA},
			ScannerID: []string{"scanner-a", "scanner-b"}[index], Status: api.CodeScanStatusComplete,
			SourceSnapshotID: "snapshot-1", Trigger: api.ScanTriggerScanPack,
		}
		testutil.FailErr(t, "insert pack member", store.Runs.Insert(t.Context(), record, []string{"go.mod"}, ""))
		testutil.FailErr(t, "save pack ingest", store.Findings.SaveIngest(t.Context(), id, evidence.Record{
			Artifacts: map[string]any{
				"findings": []api.SecurityFinding{finding}, "findings_count": 1,
				"findings_stored": 1, "guidance": []api.ScanGuidanceSummary{},
			},
		}))
	}

	out, err := toolReg.Run(t.Context(), "scan_query", map[string]any{
		"scan_ids": []any{ids[0], ids[1]},
	}, scanToolContext("session", projectDir))
	testutil.FailErr(t, "scan_query pack", err)
	var response api.ScanQueryResponse
	testutil.FailErr(t, "decode pack query", json.Unmarshal([]byte(out), &response))
	if response.TotalMatch != 1 || len(response.Findings) != 1 {
		t.Fatalf("aggregate response = %#v", response)
	}
	sources := response.Findings[0].Properties.Lycaon.Sources
	if len(sources) != 2 {
		t.Fatalf("sources = %v want two engines", sources)
	}
}

func TestWaitForScanIDTimesOutWhilePending(t *testing.T) {
	t.Setenv("LYCAON_TEST", "1")

	sqlDB := testdbfixture.Open(t, "store.db")

	store := scanbase.NewSQLStore(sqlDB)
	projectDir := t.TempDir()
	if err := store.Runs.Insert(context.Background(), api.CodeScan{
		ID:            "pending-1",
		CanonicalPath: projectDir,
		Categories:    []api.ScanCategory{api.ScanCategorySCA},
		Status:        api.CodeScanStatusPending,
		CreatedAt:     time.Now().UTC(),
	}, nil, ""); err != nil {
		testutil.FailErr(t, "insert pending scan", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := scanbase.WaitForScanID(ctx, store.Reads, "pending-1", 0)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("WaitForScanID timeout err = %v, want context.DeadlineExceeded", err)
	}

	cancelCtx, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	_, err = scanbase.WaitForScanID(cancelCtx, store.Reads, "pending-1", 0)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("WaitForScanID cancel err = %v, want context.Canceled", err)
	}
}

func TestWaitForScanIDFollowsSnapshotReplacement(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "store.db")
	store := scanbase.NewSQLStore(sqlDB)
	now := time.Now().UTC()
	projectDir := t.TempDir()
	for _, rec := range []api.CodeScan{
		{ID: "superseded-1", CanonicalPath: projectDir, Categories: []api.ScanCategory{api.ScanCategorySecurity}, Status: api.CodeScanStatusPending, CreatedAt: now},
		{ID: "replacement-1", CanonicalPath: projectDir, Categories: []api.ScanCategory{api.ScanCategorySecurity}, Status: api.CodeScanStatusComplete, CreatedAt: now},
	} {
		testutil.FailErr(t, "insert scan "+rec.ID, store.Runs.Insert(t.Context(), rec, nil, ""))
	}
	won, err := store.Runs.MarkPendingSuperseded(t.Context(), "superseded-1", "replacement-1")
	testutil.FailErr(t, "supersede scan", err)
	if !won {
		t.Fatal("scan superseded-1 was not pending")
	}
	got, err := scanbase.WaitForScanID(t.Context(), store.Reads, "superseded-1", time.Millisecond)
	testutil.FailErr(t, "wait for replacement", err)
	if got == nil || got.ID != "replacement-1" || got.Status != api.CodeScanStatusComplete {
		t.Fatalf("replacement result = %+v", got)
	}
}

func scanToolContext(sessionID, dir string, agents ...string) tools.ToolContext {
	roots := []projectroot.RootRef{{ID: "r1", Label: "root", Path: dir, IsPrimary: true}}
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sessionID},
		Source: tools.InvocationSource{Roots: roots,
			ActiveRootID: "r1"},
	}
	if len(agents) > 0 {
		tctx.Identity.Agent = agents[0]
	}
	return tctx
}

// Projects can share a folder, so a pass belongs to the project of the session
// that started it.
func TestScanPackPassBelongsToTheSessionsProject(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, sqlDB, "sess-1", testdbseed.DefaultProjectID)
	dir := t.TempDir()
	testutil.FailErr(t, "write source", os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n"), 0o600))
	store := scanbase.NewSQLStore(sqlDB)
	coord := newTestCoordinator(t, store, staticHead{sha: "abc"})
	scanners := &fanOutMockRegistry{scanners: []scanbase.CodeScanner{&scantest.MockScanner{IDVal: "lycaon-sast", CategoryList: []api.ScanCategory{api.ScanCategorySAST}}}}
	cadence := scancadence.New(store, coord, scanners, nil, scancfg.DefaultGatesConfig(), nil)
	roots := map[string]string{"proj-a": "root-a", "proj-b": "root-b"}
	cadence.RootVisible = func(context.Context, string, string) (bool, error) { return true, nil }
	cadence.RootIdentity = func(_ context.Context, projectID, _ string) (scanbase.RequiredRoot, bool, error) {
		rootID, ok := roots[projectID]
		return scanbase.RequiredRoot{RootID: rootID, Incarnation: "1", ProjectID: projectID}, ok, nil
	}
	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register", scantoolapi.RegisterScanTools(reg, coord,
		scantoolapi.ResultViews{Reads: store.Reads, FullPasses: store.FullPasses}, scanners, cadence, nil, nil, nil))
	tctx := scanToolContext("sess-1", dir)
	tctx.Identity.ProjectID = "proj-a"
	body, err := reg.Run(t.Context(), "scan_pack", map[string]any{"categories": []any{"sast", "secret"}}, tctx)
	testutil.FailErr(t, "scan_pack", err)
	var receipt scantoolapi.ScanPackToolResult
	testutil.FailErr(t, "decode receipt", json.Unmarshal([]byte(body), &receipt))
	if len(receipt.UncoveredRoots) != 1 || receipt.UncoveredRoots[0].RootID != "root-a" ||
		len(receipt.UncoveredRoots[0].MissingCategories) != 1 || receipt.UncoveredRoots[0].MissingCategories[0] != api.ScanCategorySecret {
		t.Fatalf("scan_pack lost category obligations: %+v", receipt)
	}
	for projectID, want := range map[string]int{"proj-a": 1, "proj-b": 0} {
		passes, err := store.FullPasses.ListPassesWithScansForProject(t.Context(), projectID, scanbase.PassStatusOptions{})
		testutil.FailErr(t, "passes of "+projectID, err)
		if len(passes) != want {
			t.Errorf("%s has %d passes, want %d", projectID, len(passes), want)
		}
	}
}
