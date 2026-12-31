package contract

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scancadence "github.com/lycaon/lycaon/internal/scan/cadence"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	scancfg "github.com/lycaon/lycaon/internal/scan/configuration"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/internal/scan/scantest"
	scantoolapi "github.com/lycaon/lycaon/internal/scan/toolapi"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/snapshottest"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/rejectinventory"
)

type witnessScanRegistry struct {
	scanners []scanbase.CodeScanner
}

func (r *witnessScanRegistry) Register(scanbase.CodeScanner) error { return nil }

func (r *witnessScanRegistry) List(categories ...api.ScanCategory) ([]scanbase.ScannerMeta, error) {
	out := make([]scanbase.ScannerMeta, 0, len(r.scanners))
	for _, sc := range r.scanners {
		entry := scancatalog.ScannerEntry{
			ID: sc.ID(), Driver: "mock", Engine: "mock",
			ScopeKind: string(scancatalog.ScopeCustom), Categories: []string{string(api.ScanCategorySecurity)},
		}
		out = append(out, scanbase.ScannerMeta{ID: sc.ID(), Categories: sc.Categories(), Contract: entry.Contract()})
	}
	return out, nil
}

func (r *witnessScanRegistry) Get(id string) (scanbase.CodeScanner, error) {
	for _, sc := range r.scanners {
		if sc.ID() == id {
			return sc, nil
		}
	}
	return nil, fmt.Errorf("scanner %q not found", id)
}

func (r *witnessScanRegistry) RunBest(ctx context.Context, categories []api.ScanCategory, req scanbase.ScanRequest) (*scanoutput.Result, error) {
	candidates, err := r.List(categories...)
	if err != nil || len(candidates) == 0 {
		return nil, fmt.Errorf("no scanner")
	}
	sc, err := r.Get(candidates[0].ID)
	if err != nil {
		return nil, err
	}
	return sc.Run(ctx, req)
}

func (r *witnessScanRegistry) SelectForProject(_ context.Context, _ string, categories ...api.ScanCategory) scanbase.Selection {
	meta, _ := r.List()
	return scanbase.ReadSelection(meta).ForCategories(categories)
}

func collectScanPathAuthorityWitnesses(t *testing.T) []rejectinventory.Witness {
	t.Helper()
	var witnesses refusalWitnesses
	ctx := t.Context()

	db := testdbfixture.Open(t, "scan-witness.db")
	testdbseed.InsertSession(t, db, "sess", testdbseed.DefaultProjectID)
	store := scanbase.NewSQLStore(db)
	coord := scanbase.NewCoordinator(store, nil, snapshottest.Open(t, store.DB(), t.TempDir()))
	scanners := &witnessScanRegistry{scanners: []scanbase.CodeScanner{
		&scantest.MockScanner{IDVal: "sast", CategoryList: []api.ScanCategory{api.ScanCategorySAST}},
	}}
	coord.Registry = scanners
	full := scancadence.New(store, coord, scanners, nil, scancfg.DefaultGatesConfig(), nil)

	root, err := scanbase.CanonicalPath(t.TempDir())
	contractcheck.FailErr(t, "canonical root", err)
	contractcheck.FailErr(t, "write root source", os.WriteFile(filepath.Join(root, "source.go"), []byte("package p\n"), 0o600))

	// 1. scan_paths.go: resolveScanPaths denies named paths when caller scope is unenforced.
	regUnscoped := tools.NewDefaultRegistry()
	viewsUnscoped := scantoolapi.ResultViews{Reads: store.Reads, FullPasses: store.FullPasses}
	contractcheck.FailErr(t, "register unscoped scan tools", scantoolapi.RegisterScanTools(regUnscoped, coord, viewsUnscoped, scanners, full, nil, nil, nil))
	projectRoots := []projectroot.RootRef{{ID: "r1", Label: "primary", Path: root, IsPrimary: true}}
	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess", ProjectID: testdbseed.DefaultProjectID},
		Source: tools.InvocationSource{
			ActiveRootID: "r1",
			Roots:        projectRoots,
		},
	}
	_, err = regUnscoped.Run(ctx, "scan_pack", map[string]any{"paths": []any{"source.go"}}, tc)
	witnesses.record(t,
		"scan_pack named path without caller scope",
		err,
		policycode.SandboxReadPathDenied.String(),
		"field github.com/lycaon/lycaon/internal/scan/toolapi.CallerScope.Enforced",
		rejectinventory.Source{Function: "github.com/lycaon/lycaon/internal/scan/toolapi.resolveScanPaths", Target: rejectCarrier},
	)

	// Prepare a real isolated worker branch layout for worker branch refusals.
	manager := workspace.NewManager(filepath.Join(t.TempDir(), "branches"), platform.NewSelector(platform.Config{}), workspace.Filesystem{})
	binding, layout, err := manager.CreateWorkerBranch(ctx, projectRoots, "r1", "job-1")
	contractcheck.FailErr(t, "create worker branch", err)

	// 2. worker_source.go: branchTarget denies a worker branch scan without worker identity/scope.
	tcBranchNoWorker := tc
	tcBranchNoWorker.Source.Roots = layout.Roots
	tcBranchNoWorker.Source.WorkerBranchRoot = binding.Root
	tcBranchNoWorker.Source.BranchWorkspace = testutil.CompleteBranchWorkspace{}
	_, err = regUnscoped.Run(ctx, "scan_pack", map[string]any{"paths": []any{"source.go"}}, tcBranchNoWorker)
	witnesses.record(t,
		"scan_pack worker branch target without worker identity",
		err,
		policycode.SandboxReadPathDenied.String(),
		"call github.com/lycaon/lycaon/internal/scan/toolapi.CallerScope.resolveBranchTarget",
		rejectinventory.Source{Function: rejectinventory.MethodIdentity(scantoolapi.CallerScope{}, "branchTarget"), Target: rejectCarrier},
	)

	// 3. worker_source.go: workerFiles denies a worker directory target when no entries are readable.
	regWorker := tools.NewDefaultRegistry()
	viewsWorker := scantoolapi.ResultViews{
		Reads:      store.Reads,
		FullPasses: store.FullPasses,
		ResolveScope: func(context.Context, tools.ToolContext) (scantoolapi.CallerScope, error) {
			return scantoolapi.CallerScope{
				ProjectID: testdbseed.DefaultProjectID,
				Folders: []scantoolapi.AuthorizedFolder{{
					RootID:        "r1",
					Incarnation:   "inc-1",
					CanonicalPath: root,
					Inventory:     scanfindings.InventoryScope{Readable: func(string) bool { return false }},
				}},
			}, nil
		},
	}
	contractcheck.FailErr(t, "register worker scan tools", scantoolapi.RegisterScanTools(regWorker, coord, viewsWorker, scanners, full, nil, nil, nil))
	tcWorker := tcBranchNoWorker
	tcWorker.Identity.WorkerJobID = "job-1"
	tcWorker.Identity.WorkerRecordID = "worker-1"
	tcWorker.Identity.ParentSessionID = "parent-sess"
	_, err = regWorker.Run(ctx, "scan_pack", map[string]any{"paths": []any{"."}, "categories": []any{"sast"}}, tcWorker)
	witnesses.record(t,
		"scan_pack worker directory target with no readable entries",
		err,
		policycode.SandboxReadPathDenied.String(),
		"call github.com/lycaon/lycaon/internal/scan/findings.InventoryScope.PathReadable",
		rejectinventory.Source{Function: "github.com/lycaon/lycaon/internal/scan/toolapi.scanFolder.workerFiles", Target: rejectCarrier},
	)

	return witnesses
}
