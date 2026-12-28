package contract

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/scan"
	scancadence "github.com/lycaon/lycaon/internal/scan/cadence"
	scancfg "github.com/lycaon/lycaon/internal/scan/configuration"
	"github.com/lycaon/lycaon/internal/scan/registry"
	scannerfixture "github.com/lycaon/lycaon/internal/scan/scantest"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil/scantest"
	wire "github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

func TestPhaseEnterSecurityRequestsBundledEngines(t *testing.T) {
	t.Parallel()
	root := contractcheck.RepoRoot(t)
	lycaonRoot := filepath.Join(root, "lycaon")
	reg, err := registry.New(t.Context(), registry.Options{ModuleRoot: lycaonRoot})
	contractcheck.FailErr(t, "registry.New failed", err)

	const unrelatedID = "unrelated-lint"
	cadenceScanners := make([]scan.CodeScanner, 0, len(reg.List())+1)
	for _, meta := range reg.List() {
		cadenceScanners = append(cadenceScanners, &scannerfixture.MockScanner{
			IDVal:        meta.ID,
			CategoryList: append([]wire.ScanCategory(nil), meta.Categories...),
		})
	}
	cadenceScanners = append(cadenceScanners, &scannerfixture.MockScanner{
		IDVal:        unrelatedID,
		CategoryList: []wire.ScanCategory{wire.ScanCategoryLint},
	})
	cadenceReg := &scannerfixture.MockRegistry{Scanners: cadenceScanners}
	if _, err := cadenceReg.Get(unrelatedID); err != nil {
		t.Fatalf("unrelated candidate %q not registered: %v", unrelatedID, err)
	}

	sqlDB := testdbfixture.Open(t, "phase-enter-bundled.db")
	run := &wire.WorkflowRun{ID: "run-ingest", SessionID: "session-ingest"}
	testdbseed.InsertWorkflowRun(t, sqlDB, run.ID, run.SessionID, testdbseed.DefaultProjectID)
	store := scan.NewSQLStore(sqlDB)
	coord := scantest.Coordinator(t, store, nil)
	gates := scancfg.DefaultGatesConfig()
	triggers := &scan.TriggerService{Coordinator: coord, Registry: cadenceReg, Gates: gates}
	cadenceSvc := scancadence.New(store, coord, cadenceReg, nil, gates, triggers)

	projectDir := filepath.Join(root, "lycaon", "test", "testdata", "scan")
	requested := &recordedFullScanRequest{delegate: cadenceSvc}
	const entryID int64 = 42
	obligation := &scan.WorkflowObligation{
		Triggers: triggers,
		Full:     requested,
	}
	contractcheck.FailErr(t, "OnPhaseEnter", obligation.OnPhaseEnter(context.Background(), run, entryID, projectDir, map[string]any{
		"categories": []any{"security"},
		"full":       true,
	}))

	if requested.calls != 1 || requested.projectDir != projectDir || requested.trigger != wire.ScanTriggerPhaseEnter {
		t.Fatalf("full scan request = %+v, want 1 phase_enter call for %s", requested, projectDir)
	}
	if len(requested.scannerIDs) != 0 {
		t.Fatalf("requested scannerIDs = %v, want nil/empty for category-scoped phase entry", requested.scannerIDs)
	}
	if !slices.Equal(requested.bind.Categories, []wire.ScanCategory{wire.ScanCategorySecurity}) {
		t.Fatalf("requested bind categories = %v, want [security]", requested.bind.Categories)
	}
	if requested.bind.WorkflowRunID != run.ID || requested.bind.SessionID != run.SessionID || requested.bind.WorkflowEntryID != entryID {
		t.Fatalf("requested bind = %+v, want run=%q session=%q entry=%d", requested.bind, run.ID, run.SessionID, entryID)
	}

	passes, err := store.FullPasses.FullPassesForWorkflowEntry(t.Context(), run.ID, entryID)
	contractcheck.FailErr(t, "FullPassesForWorkflowEntry", err)
	if len(passes) != 1 {
		t.Fatalf("full passes for entry %d = %d, want 1", entryID, len(passes))
	}
	memberCounts := map[string]int{}
	for _, member := range passes[0].Members {
		memberCounts[member.ScannerID]++
	}
	if len(passes[0].Members) != 3 || len(memberCounts) != 3 {
		t.Fatalf("selected pass members = %+v (counts=%v), want 3 distinct bundled engines once each", passes[0].Members, memberCounts)
	}
	if memberCounts[unrelatedID] != 0 {
		t.Fatalf("unrelated scanner %q unexpectedly selected in pass members: %+v", unrelatedID, passes[0].Members)
	}

	wantEngines := map[string]wire.ScanCategory{
		"lycaon-sca":     wire.ScanCategorySCA,
		"lycaon-secrets": wire.ScanCategorySecret,
		"lycaon-sast":    wire.ScanCategorySAST,
	}
	for scannerID, wantEngine := range wantEngines {
		if memberCounts[scannerID] != 1 {
			t.Fatalf("pass member count for %q = %d, want 1 (all counts=%v)", scannerID, memberCounts[scannerID], memberCounts)
		}
		_, err := scan.SelectedScannerContract(t.Context(), reg, projectDir, scannerID, wire.ScanCategorySecurity)
		contractcheck.FailErr(t, "SelectedScannerContract "+scannerID, err)
		scanner, err := reg.Get(scannerID)
		contractcheck.FailErr(t, "get scanner "+scannerID, err)
		if !scanHasCategory(scanner.Categories(), wantEngine) || !scanHasCategory(scanner.Categories(), wire.ScanCategorySecurity) {
			t.Fatalf("scan %s categories = %v, want %s and security", scannerID, scanner.Categories(), wantEngine)
		}
	}
}

func scanHasCategory(have []wire.ScanCategory, want wire.ScanCategory) bool {
	for _, c := range have {
		if c == want {
			return true
		}
	}
	return false
}

type recordedFullScanRequest struct {
	delegate   scan.FullScanRequester
	calls      int
	projectDir string
	scannerIDs []string
	trigger    wire.ScanTrigger
	bind       scan.FullScanContext
}

func (r *recordedFullScanRequest) RequestFull(ctx context.Context, projectDir string, scannerIDs []string, trigger wire.ScanTrigger, bind scan.FullScanContext) (scan.FullPass, error) {
	r.calls++
	r.projectDir = projectDir
	r.scannerIDs = append([]string(nil), scannerIDs...)
	r.trigger = trigger
	r.bind = bind
	r.bind.Categories = append([]wire.ScanCategory(nil), bind.Categories...)
	return r.delegate.RequestFull(ctx, projectDir, scannerIDs, trigger, bind)
}
