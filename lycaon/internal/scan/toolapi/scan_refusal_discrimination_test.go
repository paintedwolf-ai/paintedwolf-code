package toolapi_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scancadence "github.com/lycaon/lycaon/internal/scan/cadence"
	scancfg "github.com/lycaon/lycaon/internal/scan/configuration"
	"github.com/lycaon/lycaon/internal/scan/findings/findingstest"
	"github.com/lycaon/lycaon/internal/scan/scantest"
	scantoolapi "github.com/lycaon/lycaon/internal/scan/toolapi"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type failingVisibleRegistry struct {
	scanbase.CodeScannerRegistry
	err error
}

func (r failingVisibleRegistry) ListVisible(...api.ScanCategory) ([]scanbase.ScannerMeta, error) {
	return nil, r.err
}

type singleReadChangingRegistry struct {
	scanbase.CodeScannerRegistry
	firstMetas       []scanbase.ScannerMeta
	secondErr        error
	listVisibleCalls int
	listCalls        int
}

func (r *singleReadChangingRegistry) ListVisible(...api.ScanCategory) ([]scanbase.ScannerMeta, error) {
	r.listVisibleCalls++
	if r.listVisibleCalls == 1 {
		return r.firstMetas, nil
	}
	return nil, r.secondErr
}

func (r *singleReadChangingRegistry) List(...api.ScanCategory) []scanbase.ScannerMeta {
	r.listCalls++
	return nil
}

type missingSnapshotRequester struct {
	pass scanbase.FullPass
}

func (r missingSnapshotRequester) RequestFull(context.Context, string, []string, api.ScanTrigger, scanbase.FullScanContext) (scanbase.FullPass, error) {
	return r.pass, nil
}

func TestScanCompareDistinguishesExplicitVsAutomaticMissingBaseline(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "compare-discriminators.db")
	store := scanbase.NewSQLStore(sqlDB)
	coord := newTestCoordinator(t, store, nil)
	projectDir := t.TempDir()

	s1 := seedCompareScan(t, store, compareSeedOpts{
		projectDir: projectDir,
		categories: []api.ScanCategory{api.ScanCategorySecurity},
		findings: []api.SecurityFinding{
			findingstest.Finding("only-in-first", api.FindingLevelHigh, "", "a.go", 1),
		},
	})

	reg := tools.NewDefaultRegistry()
	mockReg := &scantest.MockRegistry{Scanner: &scantest.MockScanner{}}
	testutil.FailErr(t, "RegisterScanTools", scantoolapi.RegisterScanTools(
		reg, coord,
		scantoolapi.ResultViews{Reads: store.Reads, FullPasses: store.FullPasses},
		mockReg, scancadence.New(store, coord, mockReg, nil, scancfg.DefaultGatesConfig(), nil),
		nil, nil, nil,
	))

	// Explicit missing old_scan_id must NOT set scan_baseline_missing.
	_, err := reg.Run(context.Background(), "scan_compare", map[string]any{
		"old_scan_id": "00000000-0000-0000-0000-000000000000",
		"new_scan_id": s1,
	}, scanToolContext("sess-1", projectDir))
	explicitRej := toolrejection.AsToolReject(err)
	if explicitRej == nil || explicitRej.Code != policycode.ScanCompareOldNotFound {
		t.Fatalf("explicit missing old_scan_id returned %v, want %s", err, policycode.ScanCompareOldNotFound)
	}
	if explicitRej.Data["scan_baseline_missing"] == true {
		t.Fatalf("explicit missing old_scan_id must not set scan_baseline_missing: %+v", explicitRej.Data)
	}

	// Omitted old_scan_id with no prior compatible scan sets scan_baseline_missing and no_previous_complete.
	_, err = reg.Run(context.Background(), "scan_compare", map[string]any{
		"new_scan_id": s1,
	}, scanToolContext("sess-1", projectDir))
	autoRej := toolrejection.AsToolReject(err)
	if autoRej == nil || autoRej.Code != policycode.ScanCompareOldNotFound {
		t.Fatalf("omitted old_scan_id returned %v, want %s", err, policycode.ScanCompareOldNotFound)
	}
	if autoRej.Data["scan_baseline_missing"] != true || autoRej.Data["reason"] != "no_previous_complete" {
		t.Fatalf("automatic missing baseline data = %+v, want scan_baseline_missing=true and reason=no_previous_complete", autoRej.Data)
	}

	// Three compatible scans plus an incompatible scan separate explicit oldest from immediate predecessor.
	s2 := seedCompareScan(t, store, compareSeedOpts{
		projectDir: projectDir,
		categories: []api.ScanCategory{api.ScanCategorySecurity},
		findings: []api.SecurityFinding{
			findingstest.Finding("only-in-second", api.FindingLevelHigh, "", "b.go", 2),
		},
	})
	_ = seedCompareScan(t, store, compareSeedOpts{
		projectDir: projectDir,
		categories: []api.ScanCategory{api.ScanCategorySecret},
		findings: []api.SecurityFinding{
			findingstest.Finding("incompatible-secret", api.FindingLevelHigh, "", "c.go", 3),
		},
	})
	s3 := seedCompareScan(t, store, compareSeedOpts{
		projectDir: projectDir,
		categories: []api.ScanCategory{api.ScanCategorySecurity},
		findings: []api.SecurityFinding{
			findingstest.Finding("only-in-third", api.FindingLevelHigh, "", "d.go", 4),
		},
	})

	explicitRaw, err := reg.Run(context.Background(), "scan_compare", map[string]any{
		"old_scan_id": s1,
		"new_scan_id": s3,
	}, scanToolContext("sess-1", projectDir))
	testutil.FailErr(t, "explicit oldest scan_compare", err)
	var explicitResp scanbase.Comparison
	testutil.FailErr(t, "unmarshal explicit compare", json.Unmarshal([]byte(explicitRaw), &explicitResp))
	if explicitResp.OldScanID != s1 || explicitResp.NewScanID != s3 {
		t.Fatalf("explicit compare chose old=%s new=%s, want old=%s new=%s", explicitResp.OldScanID, explicitResp.NewScanID, s1, s3)
	}

	autoRaw, err := reg.Run(context.Background(), "scan_compare", map[string]any{
		"new_scan_id": s3,
	}, scanToolContext("sess-1", projectDir))
	testutil.FailErr(t, "automatic predecessor scan_compare", err)
	var autoResp scanbase.Comparison
	testutil.FailErr(t, "unmarshal automatic compare", json.Unmarshal([]byte(autoRaw), &autoResp))
	if autoResp.OldScanID != s2 || autoResp.NewScanID != s3 {
		t.Fatalf("automatic compare chose old=%s new=%s, want old=%s new=%s", autoResp.OldScanID, autoResp.NewScanID, s2, s3)
	}
}

func TestScanPackDistinguishesEmptyInventoryIncompatibleEngineInvalidCategoryAndListError(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "pack-discriminators.db")
	store := scanbase.NewSQLStore(sqlDB)
	coord := newTestCoordinator(t, store, nil)
	projectDir := t.TempDir()

	register := func(reg scanbase.CodeScannerRegistry) *tools.DefaultRegistry {
		toolReg := tools.NewDefaultRegistry()
		testutil.FailErr(t, "RegisterScanTools", scantoolapi.RegisterScanTools(
			toolReg, coord,
			scantoolapi.ResultViews{Reads: store.Reads, FullPasses: store.FullPasses},
			reg, scancadence.New(store, coord, reg, nil, scancfg.DefaultGatesConfig(), nil),
			nil, nil, nil,
		))
		return toolReg
	}

	// 1. Empty visible inventory -> ScanPackNoHostEngine with scan_no_engines=true.
	emptyToolReg := register(&fanOutMockRegistry{})
	_, err := emptyToolReg.Run(context.Background(), "scan_pack", map[string]any{
		"categories": []any{string(api.ScanCategorySecret)},
	}, scanToolContext("sess-1", projectDir, "coordinator"))
	emptyRej := toolrejection.AsToolReject(err)
	if emptyRej == nil || emptyRej.Code != policycode.ScanPackNoHostEngine {
		t.Fatalf("empty inventory returned %v, want %s", err, policycode.ScanPackNoHostEngine)
	}
	if emptyRej.Data["scan_no_engines"] != true || emptyRej.Data["engines"] != "" {
		t.Fatalf("empty inventory data = %+v, want scan_no_engines=true and empty engines", emptyRej.Data)
	}

	// 2. Incompatible engine (SCA-only) -> ScanPackNoHostEngine with scan_no_engines=false and engine metadata.
	scaOnlyReg := register(&fanOutMockRegistry{scanners: []scanbase.CodeScanner{
		&scantest.MockScanner{IDVal: "lycaon-sca", CategoryList: []api.ScanCategory{api.ScanCategorySCA}},
	}})
	_, err = scaOnlyReg.Run(context.Background(), "scan_pack", map[string]any{
		"categories": []any{string(api.ScanCategorySecret)},
	}, scanToolContext("sess-1", projectDir, "coordinator"))
	incompatRej := toolrejection.AsToolReject(err)
	if incompatRej == nil || incompatRej.Code != policycode.ScanPackNoHostEngine {
		t.Fatalf("incompatible engine returned %v, want %s", err, policycode.ScanPackNoHostEngine)
	}
	if incompatRej.Data["scan_no_engines"] != false || incompatRej.Data["engines"] != "lycaon-sca" || incompatRej.Data["valid_categories"] != "all, sca" {
		t.Fatalf("incompatible engine data = %+v", incompatRej.Data)
	}

	// 3. Invalid category -> distinct ScanPackCategoryInvalid code.
	_, err = scaOnlyReg.Run(context.Background(), "scan_pack", map[string]any{
		"categories": []any{"bogus_category"},
	}, scanToolContext("sess-1", projectDir, "coordinator"))
	invalidCatRej := toolrejection.AsToolReject(err)
	if invalidCatRej == nil || invalidCatRej.Code != policycode.ScanPackCategoryInvalid {
		t.Fatalf("invalid category returned %v, want %s", err, policycode.ScanPackCategoryInvalid)
	}

	// 4. List error must NOT be misclassified as empty visible inventory (ScanPackNoHostEngine).
	listErr := errors.New("corrupted user scanner config")
	brokenReg := register(failingVisibleRegistry{
		CodeScannerRegistry: &fanOutMockRegistry{},
		err:                 listErr,
	})
	_, err = brokenReg.Run(context.Background(), "scan_pack", map[string]any{
		"categories": []any{string(api.ScanCategorySecret)},
	}, scanToolContext("sess-1", projectDir, "coordinator"))
	if !errors.Is(err, listErr) || toolrejection.AsToolReject(err) != nil {
		t.Fatalf("inventory load error returned %v, want wrapped list error without ScanPackNoHostEngine", err)
	}

	// 4b. A failing or changing subsequent read must not alter the rejection metadata from the first snapshot.
	changing := &singleReadChangingRegistry{
		CodeScannerRegistry: &fanOutMockRegistry{},
		firstMetas: []scanbase.ScannerMeta{
			{ID: "lycaon-sca", Name: "lycaon-sca", Categories: []api.ScanCategory{api.ScanCategorySCA}},
		},
		secondErr: errors.New("config changed on second read"),
	}
	changingReg := register(changing)
	_, err = changingReg.Run(context.Background(), "scan_pack", map[string]any{
		"categories": []any{string(api.ScanCategorySecret)},
	}, scanToolContext("sess-1", projectDir, "coordinator"))
	changingRej := toolrejection.AsToolReject(err)
	if changingRej == nil || changingRej.Code != policycode.ScanPackNoHostEngine {
		t.Fatalf("changing inventory returned %v, want %s", err, policycode.ScanPackNoHostEngine)
	}
	if changingRej.Data["scan_no_engines"] != false || changingRej.Data["engines"] != "lycaon-sca" || changingRej.Data["valid_categories"] != "all, sca" {
		t.Fatalf("changing inventory data = %+v", changingRej.Data)
	}
	if changing.listVisibleCalls != 1 || changing.listCalls != 0 {
		t.Fatalf("expected single ListVisible read without List fallback, got ListVisible=%d List=%d", changing.listVisibleCalls, changing.listCalls)
	}

	// 5. Control: matching secret engine succeeds.
	matchingReg := register(&fanOutMockRegistry{scanners: []scanbase.CodeScanner{
		&scantest.MockScanner{IDVal: "lycaon-secret", CategoryList: []api.ScanCategory{api.ScanCategorySecret}},
	}})
	raw, err := matchingReg.Run(context.Background(), "scan_pack", map[string]any{
		"categories": []any{string(api.ScanCategorySecret)},
	}, scanToolContext("", projectDir, "coordinator"))
	testutil.FailErr(t, "matching secret scan_pack", err)
	var receipt scantoolapi.ScanPackToolResult
	testutil.FailErr(t, "unmarshal scan_pack receipt", json.Unmarshal([]byte(raw), &receipt))
	if receipt.PassID == "" {
		t.Fatalf("expected non-empty pass_id from matching scan_pack receipt: %+v", receipt)
	}
}

func TestScanPackMissingPassSnapshotDistinguishedFromScanSummaryUnknownPass(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "pass-not-found.db")
	store := scanbase.NewSQLStore(sqlDB)
	coord := newTestCoordinator(t, store, nil)
	projectDir := t.TempDir()

	cfg, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "LoadHintConfigStock", err)
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
	rejectFmt := guidance.NewStaticRejectFormatter(cfg)

	reg := &fanOutMockRegistry{scanners: []scanbase.CodeScanner{
		&scantest.MockScanner{IDVal: "lycaon-secret", CategoryList: []api.ScanCategory{api.ScanCategorySecret}},
	}}

	// 1. Registered scan_pack where RequestFull returns a pass ID whose snapshot is missing before receipt.
	missingToolReg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "RegisterScanTools missing snapshot", scantoolapi.RegisterScanTools(
		missingToolReg, coord,
		scantoolapi.ResultViews{Reads: store.Reads, FullPasses: store.FullPasses},
		reg, missingSnapshotRequester{pass: scanbase.FullPass{ID: "missing-before-receipt"}},
		rejectFmt, nil, nil,
	))
	_, err = missingToolReg.Run(context.Background(), "scan_pack", map[string]any{
		"categories": []any{string(api.ScanCategorySecret)},
	}, scanToolContext("sess-1", projectDir, "coordinator"))
	packRej := toolrejection.AsToolReject(err)
	if packRej == nil || packRej.Code != policycode.ScanPassNotFound {
		t.Fatalf("missing snapshot after RequestFull returned %v, want %s", err, policycode.ScanPassNotFound)
	}
	if packRej.Data["pass_id"] != "missing-before-receipt" {
		t.Fatalf("scan_pack missing snapshot data = %+v, want pass_id=missing-before-receipt", packRej.Data)
	}

	// 2. Registered scan_summary with user-supplied unknown pass_id reports ScanPassNotFound with that pass_id.
	_, err = missingToolReg.Run(context.Background(), "scan_summary", map[string]any{
		"pass_id": "unknown-user-pass",
	}, scanToolContext("sess-1", projectDir, "coordinator"))
	summaryRej := toolrejection.AsToolReject(err)
	if summaryRej == nil || summaryRej.Code != policycode.ScanPassNotFound {
		t.Fatalf("unknown scan_summary pass_id returned %v, want %s", err, policycode.ScanPassNotFound)
	}
	if summaryRej.Data["pass_id"] != "unknown-user-pass" {
		t.Fatalf("scan_summary unknown pass data = %+v", summaryRej.Data)
	}

	// 3. Control: real cadence full pass returns valid pass_id and scan_summary accepts it.
	validToolReg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "RegisterScanTools valid cadence", scantoolapi.RegisterScanTools(
		validToolReg, coord,
		scantoolapi.ResultViews{Reads: store.Reads, FullPasses: store.FullPasses},
		reg, scancadence.New(store, coord, reg, nil, scancfg.DefaultGatesConfig(), nil),
		rejectFmt, nil, nil,
	))
	raw, err := validToolReg.Run(context.Background(), "scan_pack", map[string]any{
		"categories": []any{string(api.ScanCategorySecret)},
	}, scanToolContext("", projectDir, "coordinator"))
	testutil.FailErr(t, "valid scan_pack", err)
	var receipt scantoolapi.ScanPackToolResult
	testutil.FailErr(t, "unmarshal valid scan_pack receipt", json.Unmarshal([]byte(raw), &receipt))
	if receipt.PassID == "" {
		t.Fatalf("valid scan_pack receipt missing pass_id: %+v", receipt)
	}
	// Calling scan_summary on the valid pass_id before completion must NOT return ScanPassNotFound,
	// and if it returns a summary payload, it must identify the requested pass.
	sumRaw, err := validToolReg.Run(context.Background(), "scan_summary", map[string]any{
		"pass_id": receipt.PassID,
	}, scanToolContext("", projectDir, "coordinator"))
	if rej := toolrejection.AsToolReject(err); rej != nil && rej.Code == policycode.ScanPassNotFound {
		t.Fatalf("valid pass_id %s unexpectedly rejected as ScanPassNotFound: %v", receipt.PassID, err)
	}
	if err != nil {
		if !strings.Contains(err.Error(), policycode.ScanNotComplete.String()) {
			t.Fatalf("valid pass_id scan_summary returned unexpected error: %v", err)
		}
		return
	}
	var sum scantoolapi.ScanPackToolResult
	testutil.FailErr(t, "unmarshal valid scan_summary", json.Unmarshal([]byte(sumRaw), &sum))
	if sum.PassID != receipt.PassID {
		t.Fatalf("valid scan_summary pass_id = %q, want %q", sum.PassID, receipt.PassID)
	}
}
