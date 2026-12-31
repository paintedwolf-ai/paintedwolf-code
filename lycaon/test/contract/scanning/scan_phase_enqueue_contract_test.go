package contract

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/scan/cadence"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	scancfg "github.com/lycaon/lycaon/internal/scan/configuration"
	"github.com/lycaon/lycaon/internal/scan/registry"
	scannerfixture "github.com/lycaon/lycaon/internal/scan/scantest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/sourcescope"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	wire "github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

func TestPhaseEnterSecurityRequestsBundledEngines(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	root := contractcheck.RepoRoot(t)
	lycaonRoot := filepath.Join(root, "lycaon")
	baseReg, err := registry.New(ctx, registry.Options{ModuleRoot: lycaonRoot})
	contractcheck.FailErr(t, "registry.New failed", err)

	const unrelatedID = "unrelated-lint"
	reg := bundledIdentityRegistry{
		Impl: baseReg,
		unrelated: &scannerfixture.MockScanner{
			IDVal:        unrelatedID,
			CategoryList: []wire.ScanCategory{wire.ScanCategoryLint},
		},
	}
	if _, err := reg.Get(unrelatedID); err != nil {
		t.Fatalf("unrelated candidate %q not registered: %v", unrelatedID, err)
	}
	if _, err := scan.SelectedScannerContract(ctx, reg, filepath.Join(root, "lycaon", "test", "testdata", "scan"), unrelatedID, wire.ScanCategoryLint); err != nil {
		t.Fatalf("unrelated candidate %q lacks a valid lint contract: %v", unrelatedID, err)
	}

	sqlDB := testdbfixture.Open(t, "phase-enter-bundled.db")
	run := &wire.WorkflowRun{ID: "run-ingest", SessionID: "session-ingest"}
	testdbseed.InsertWorkflowRun(t, sqlDB, run.ID, run.SessionID, testdbseed.DefaultProjectID)
	store := scan.NewSQLStore(sqlDB)
	coord := scan.NewCoordinator(store, nil, nil)
	coord.Registry = reg
	secStore, err := settings.NewSecurityScannersStoreAt(filepath.Join(t.TempDir(), "missing.yaml"))
	contractcheck.FailErr(t, "security scanners store", err)
	gates := scancfg.DefaultGatesConfig()
	triggers := &scan.TriggerService{
		Coordinator: coord,
		Registry:    reg,
		Gates:       gates,
		Settings:    secStore,
	}
	svc := cadence.New(store, coord, reg, secStore, gates, triggers)
	scopeCfg, err := sourcescope.DefaultConfig()
	contractcheck.FailErr(t, "source scope config", err)
	svc.Scopes, err = sourcescope.NewProvider(scopeCfg, nil)
	contractcheck.FailErr(t, "source scope provider", err)

	projectDir := filepath.Join(root, "lycaon", "test", "testdata", "scan")
	canonicalDir, err := scan.CanonicalPath(projectDir)
	contractcheck.FailErr(t, "canonical projectDir", err)
	requested := &recordedFullScanRequest{delegate: svc}
	const entryID int64 = 42
	obligation := &scan.WorkflowObligation{
		Triggers: triggers,
		Full:     requested,
	}
	contractcheck.FailErr(t, "OnPhaseEnter", obligation.OnPhaseEnter(ctx, run, entryID, projectDir, map[string]any{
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

	passes, err := store.FullPasses.FullPassesForWorkflowEntry(ctx, run.ID, entryID)
	contractcheck.FailErr(t, "FullPassesForWorkflowEntry", err)
	if len(passes) != 1 {
		t.Fatalf("full passes for entry %d = %d, want 1", entryID, len(passes))
	}
	pass := passes[0]
	if pass.CanonicalPath != canonicalDir || pass.Trigger != wire.ScanTriggerPhaseEnter {
		t.Fatalf("recorded pass = (path=%q trigger=%q), want (path=%q trigger=%q)", pass.CanonicalPath, pass.Trigger, canonicalDir, wire.ScanTriggerPhaseEnter)
	}
	memberCounts := map[string]int{}
	for _, member := range pass.Members {
		memberCounts[member.ScannerID]++
	}
	if len(pass.Members) != 3 || len(memberCounts) != 3 {
		t.Fatalf("selected pass members = %+v (counts=%v), want 3 distinct bundled engines once each", pass.Members, memberCounts)
	}
	if memberCounts[unrelatedID] != 0 {
		t.Fatalf("unrelated scanner %q unexpectedly selected in pass members: %+v", unrelatedID, pass.Members)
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
		_, err := scan.SelectedScannerContract(ctx, reg, projectDir, scannerID, wire.ScanCategorySecurity)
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

func scanCategoriesOverlap(have, want []wire.ScanCategory) bool {
	for _, w := range want {
		if scanHasCategory(have, w) {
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

// bundledIdentityRegistry supplies a deterministic engine byte identity for
// bundled scanners when the test binary was built without a staged artifact,
// and optionally exposes an unrelated scanner candidate for category-scoping checks.
type bundledIdentityRegistry struct {
	*registry.Impl
	unrelated scan.CodeScanner
}

func (r bundledIdentityRegistry) Get(id string) (scan.CodeScanner, error) {
	if r.unrelated != nil && id == r.unrelated.ID() {
		return r.unrelated, nil
	}
	return r.Impl.Get(id)
}

func (r bundledIdentityRegistry) unrelatedMeta() scan.ScannerMeta {
	return scan.ScannerMeta{
		ID:         r.unrelated.ID(),
		Categories: r.unrelated.Categories(),
		Name:       r.unrelated.ID(),
		Contract: scancatalog.ScannerContract{
			ScannerID:             r.unrelated.ID(),
			Engine:                "mock-lint",
			Driver:                scancatalog.DriverBundled,
			Scope:                 scancatalog.ScopeSourceHostFloor,
			DefinitionFingerprint: strings.Repeat("d", 64),
			EngineSHA256:          strings.Repeat("a", 64),
			RulesSHA256:           strings.Repeat("b", 64),
			ExclusionsSHA256:      strings.Repeat("c", 64),
		},
	}
}

func (r bundledIdentityRegistry) List(categories ...wire.ScanCategory) ([]scan.ScannerMeta, error) {
	metas, err := r.Impl.List(categories...)
	if err != nil {
		return nil, err
	}
	if r.unrelated != nil && (len(categories) == 0 || scanCategoriesOverlap(r.unrelated.Categories(), categories)) {
		metas = append(metas, r.unrelatedMeta())
	}
	return metas, nil
}

func (r bundledIdentityRegistry) SelectForProject(ctx context.Context, projectDir string, categories ...wire.ScanCategory) scan.Selection {
	sel := r.Impl.SelectForProject(ctx, projectDir, categories...)
	var unread *scancatalog.UnreadSelectionError
	metas := sel.Scanners(func(err *scancatalog.UnreadSelectionError) { unread = err })
	if unread != nil {
		return sel
	}
	for i := range metas {
		c := &metas[i].Contract
		if c.Driver == scancatalog.DriverBundled && c.EngineSHA256 == "" {
			c.EngineSHA256 = strings.Repeat("a", 64)
		}
		if c.Scope == scancatalog.ScopeSourceHostFloor {
			if c.RulesSHA256 == "" {
				c.RulesSHA256 = strings.Repeat("b", 64)
			}
			if c.ExclusionsSHA256 == "" {
				c.ExclusionsSHA256 = strings.Repeat("c", 64)
			}
		}
	}
	if r.unrelated != nil && (len(categories) == 0 || scanCategoriesOverlap(r.unrelated.Categories(), categories)) {
		metas = append(metas, r.unrelatedMeta())
	}
	return scan.ReadSelection(metas)
}
