package inject_test

import (
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/packboard"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func scanLimitedSnapshot(multiRoot bool) api.BoardSnapshot {
	snap := api.BoardSnapshot{
		PackContentHash: "h-scan-reach",
		Scans: &api.BoardScansSlice{
			CurrentAssessment: &api.BoardScanSummary{
				AssessmentID:   "pass-reach-1",
				WarningSummary: []api.ScanWarningSummary{{Kind: api.ScanWarningKind("timed_out"), Count: 1}},
			},
		},
	}
	if multiRoot {
		snap.OrientationRoots = []api.BoardOrientationRoot{
			{Label: "unrelated", Variable: "$ROOT_UNRELATED", IsPrimary: false},
			{Label: "scanned", Variable: "$ROOT_SCANNED", IsPrimary: true},
		}
	}
	return snap
}

func makeBoardScanReader(t *testing.T, mutate func(p *sandbox.ToolProfile), rootCount int, roots []map[string]any) prompts.Reader {
	t.Helper()
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)
	for i := range profiles {
		if profiles[i].ID == prompts.CoordinatorProfileID && mutate != nil {
			mutate(&profiles[i])
		}
	}
	r, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  profiles,
		RootCount: rootCount,
		HasGit:    true,
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		Declared:  true,
	})
	testutil.FailErr(t, "NewReader", err)
	return r.WithWorkspaceRoots(roots)
}

func TestBoardScanOptionsTypedReachAndMultiRootSelection(t *testing.T) {
	now := time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC)
	renderer := promptstest.InjectRenderer(t)

	// 1. Reader allowed sqlite3 and its root database operand, but denied scan
	//    records (Records omits RootKind) must NOT get CanReadRootRecords or a
	//    scan_coverage query.
	singleRoot := []map[string]any{{
		"id":       "root-app",
		"label":    "app",
		"variable": "$ROOT_APP",
		"active":   true,
		"database": prompts.DatabaseClaim{Operand: "$db/app.db"},
	}}
	deniedByKind := makeBoardScanReader(t, func(p *sandbox.ToolProfile) {
		p.Records = []recordrelations.Kind{recordrelations.SessionKind}
	}, 1, singleRoot)
	if !deniedByKind.CanReachProgram("sqlite3") {
		t.Fatal("precondition failed: reader should still reach sqlite3")
	}
	if deniedByKind.CanReadRecordRelation(recordrelations.ScanCoverage) {
		t.Fatal("reader omitting RootKind must not read scan_coverage")
	}
	data := inject.BuildBoardInjectData(deniedByKind, scanLimitedSnapshot(false), packboard.InjectScopeFull, false, false, now)
	if data.CanReadRootRecords || data.ScanCoverageQuery != "" {
		t.Fatalf("denied-by-kind reader got root scan query: canRead=%v query=%q", data.CanReadRootRecords, data.ScanCoverageQuery)
	}
	block, err := inject.RenderBoardOrientationInject(t.Context(), renderer, deniedByKind, "sess-1", scanLimitedSnapshot(false), packboard.InjectScopeFull, false, false, now)
	testutil.FailErr(t, "RenderBoardOrientationInject denied-by-kind", err)
	if strings.Contains(block, "scan_coverage") {
		t.Fatalf("denied-by-kind rendered scan_coverage query:\n%s", block)
	}

	// 2. Reader with CommandScope=records whose RootRelations omit "scans" must
	//    also be denied scan_coverage even when RootKind is allowed.
	deniedByScope := makeBoardScanReader(t, func(p *sandbox.ToolProfile) {
		p.Records = []recordrelations.Kind{recordrelations.RootKind}
		p.CommandScope = recordrelations.CommandScopeRecords
		p.RootRelations = []string{"workspace"}
	}, 1, singleRoot)
	if deniedByScope.CanReadRecordRelation(recordrelations.ScanCoverage) {
		t.Fatal("records-scoped reader without scans root relation must not read scan_coverage")
	}
	dataScope := inject.BuildBoardInjectData(deniedByScope, scanLimitedSnapshot(false), packboard.InjectScopeFull, false, false, now)
	if dataScope.CanReadRootRecords || dataScope.ScanCoverageQuery != "" {
		t.Fatalf("denied-by-scope reader got root scan query: canRead=%v query=%q", dataScope.CanReadRootRecords, dataScope.ScanCoverageQuery)
	}

	// 3. Multi-root reader where roots[0] is unrelated and roots[1] is the
	//    relevant primary scanned root must target roots[1], never roots[0].
	multiRoots := []map[string]any{
		{
			"id":       "root-unrelated",
			"label":    "unrelated",
			"variable": "$ROOT_UNRELATED",
			"database": prompts.DatabaseClaim{Operand: "$db/unrelated.db"},
		},
		{
			"id":       "root-scanned",
			"label":    "scanned",
			"variable": "$ROOT_SCANNED",
			"active":   true,
			"database": prompts.DatabaseClaim{Operand: "$db/scanned.db"},
		},
	}
	allowedMulti := makeBoardScanReader(t, nil, 2, multiRoots)
	if !allowedMulti.CanReadRecordRelation(recordrelations.ScanCoverage) {
		t.Fatal("coordinator reader should read scan_coverage")
	}
	dataMulti := inject.BuildBoardInjectData(allowedMulti, scanLimitedSnapshot(true), packboard.InjectScopeFull, false, false, now)
	if !dataMulti.CanReadRootRecords {
		t.Fatal("multi-root allowed reader should set CanReadRootRecords=true")
	}
	if !strings.Contains(dataMulti.ScanCoverageQuery, "$db/scanned.db") || strings.Contains(dataMulti.ScanCoverageQuery, "$db/unrelated.db") {
		t.Fatalf("multi-root query targeted wrong root: %q", dataMulti.ScanCoverageQuery)
	}
	blockMulti, err := inject.RenderBoardOrientationInject(t.Context(), renderer, allowedMulti, "sess-2", scanLimitedSnapshot(true), packboard.InjectScopeFull, false, false, now)
	testutil.FailErr(t, "RenderBoardOrientationInject multi-root", err)
	if !strings.Contains(blockMulti, "$db/scanned.db") || strings.Contains(blockMulti, "$db/unrelated.db") {
		t.Fatalf("multi-root rendered board targeted wrong root:\n%s", blockMulti)
	}

	// 4. Multi-root reader with no primary/active root fails closed rather than
	//    guessing roots[0].
	ambiguousRoots := []map[string]any{
		{"id": "root-a", "label": "a", "database": prompts.DatabaseClaim{Operand: "$db/a.db"}},
		{"id": "root-b", "label": "b", "database": prompts.DatabaseClaim{Operand: "$db/b.db"}},
	}
	ambiguous := makeBoardScanReader(t, nil, 2, ambiguousRoots)
	dataAmbig := inject.BuildBoardInjectData(ambiguous, scanLimitedSnapshot(false), packboard.InjectScopeFull, false, false, now)
	if dataAmbig.CanReadRootRecords || dataAmbig.ScanCoverageQuery != "" {
		t.Fatalf("ambiguous multi-root reader guessed a root: canRead=%v query=%q", dataAmbig.CanReadRootRecords, dataAmbig.ScanCoverageQuery)
	}
}
