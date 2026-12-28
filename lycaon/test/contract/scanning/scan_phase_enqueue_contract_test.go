package contract

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/scan/cadence"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	scancfg "github.com/lycaon/lycaon/internal/scan/configuration"
	"github.com/lycaon/lycaon/internal/scan/registry"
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
	reg := bundledIdentityRegistry{Impl: baseReg}

	sqlDB := testdbfixture.Open(t, "phase-enter-bundled.db")
	testdbseed.InsertWorkflowRun(t, sqlDB, "run-ingest", "session-ingest", testdbseed.DefaultProjectID)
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
	run := &wire.WorkflowRun{ID: "run-ingest", SessionID: "session-ingest"}
	obligation := &scan.WorkflowObligation{
		Triggers: triggers,
		Full:     svc,
	}
	contractcheck.FailErr(t, "OnPhaseEnter", obligation.OnPhaseEnter(ctx, run, 1, projectDir, map[string]any{
		"categories": []any{"security"},
		"full":       true,
	}))

	passes, err := store.FullPasses.FullPassesForWorkflowEntry(ctx, run.ID, 1)
	contractcheck.FailErr(t, "FullPassesForWorkflowEntry", err)
	if len(passes) != 1 {
		t.Fatalf("recorded passes = %d, want 1", len(passes))
	}
	pass := passes[0]
	if pass.CanonicalPath != canonicalDir || pass.Trigger != wire.ScanTriggerPhaseEnter {
		t.Fatalf("recorded pass = (path=%q trigger=%q), want (path=%q trigger=%q)", pass.CanonicalPath, pass.Trigger, canonicalDir, wire.ScanTriggerPhaseEnter)
	}
	sessionIDs, err := store.FullPasses.SessionIDsForPass(ctx, pass.ID)
	contractcheck.FailErr(t, "SessionIDsForPass", err)
	if len(sessionIDs) != 1 || sessionIDs[0] != run.SessionID {
		t.Fatalf("pass session audience = %v, want [%q]", sessionIDs, run.SessionID)
	}
	otherEntryPasses, err := store.FullPasses.FullPassesForWorkflowEntry(ctx, run.ID, 2)
	contractcheck.FailErr(t, "FullPassesForWorkflowEntry(other entry)", err)
	if len(otherEntryPasses) != 0 {
		t.Fatalf("unrelated entry passes = %d, want 0", len(otherEntryPasses))
	}
	otherRunPasses, err := store.FullPasses.FullPassesForWorkflowEntry(ctx, "run-other", 1)
	contractcheck.FailErr(t, "FullPassesForWorkflowEntry(other run)", err)
	if len(otherRunPasses) != 0 {
		t.Fatalf("unrelated run passes = %d, want 0", len(otherRunPasses))
	}
	scannerIDs := pass.ScannerIDs()
	if len(scannerIDs) != 3 {
		t.Fatalf("selected scanners = %v, want three bundled engines", scannerIDs)
	}
	got := map[string]bool{}
	for _, scannerID := range scannerIDs {
		got[scannerID] = true
		_, err := scan.SelectedScannerContract(ctx, reg, projectDir, scannerID, wire.ScanCategorySecurity)
		contractcheck.FailErr(t, "SelectedScannerContract "+scannerID, err)
		scanner, err := reg.Get(scannerID)
		contractcheck.FailErr(t, "get scanner "+scannerID, err)
		wantEngine := map[string]wire.ScanCategory{
			"lycaon-sca":     wire.ScanCategorySCA,
			"lycaon-secrets": wire.ScanCategorySecret,
			"lycaon-sast":    wire.ScanCategorySAST,
		}[scannerID]
		if !scanHasCategory(scanner.Categories(), wantEngine) || !scanHasCategory(scanner.Categories(), wire.ScanCategorySecurity) {
			t.Fatalf("scan %s categories = %v, want %s and security", scannerID, scanner.Categories(), wantEngine)
		}
	}
	for _, want := range []string{"lycaon-sca", "lycaon-secrets", "lycaon-sast"} {
		if !got[want] {
			t.Fatalf("missing request for scanner %q", want)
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

// bundledIdentityRegistry supplies a deterministic engine byte identity for
// bundled scanners when the test binary was built without a staged artifact.
type bundledIdentityRegistry struct {
	*registry.Impl
}

func (r bundledIdentityRegistry) ListForProject(ctx context.Context, projectDir string, categories ...wire.ScanCategory) []scan.ScannerMeta {
	metas := r.Impl.ListForProject(ctx, projectDir, categories...)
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
	return metas
}
