package toolfixture

import (
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/blobstore"
	"github.com/lycaon/lycaon/internal/blueprint"
	"github.com/lycaon/lycaon/internal/blueprint/blueprinttest"
	"github.com/lycaon/lycaon/internal/browser"
	"github.com/lycaon/lycaon/internal/browser/pagesession"
	"github.com/lycaon/lycaon/internal/browser/renderhandle"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/credentialstore"
	"github.com/lycaon/lycaon/internal/credentialstore/credentialstoretest"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/httpaction"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/scan"
	scancadence "github.com/lycaon/lycaon/internal/scan/cadence"
	scancfg "github.com/lycaon/lycaon/internal/scan/configuration"
	scannerfixture "github.com/lycaon/lycaon/internal/scan/scantest"
	scantoolapi "github.com/lycaon/lycaon/internal/scan/toolapi"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/internal/testutil/scantest"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/page"
	"github.com/lycaon/lycaon/internal/webresearch"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerplan/plantest"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workflow"
	workflowpersistence "github.com/lycaon/lycaon/internal/workflow/persistence"
	workflowreview "github.com/lycaon/lycaon/internal/workflow/review"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

func contractRegistryStore(t *testing.T) *db.Store {
	t.Helper()
	sqlDB := testdbfixture.Open(t, "tool-registry.db")
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, t.TempDir())
	return sqlDB
}

func registerCatalogToolsOnto(t *testing.T, reg *tools.DefaultRegistry, sqlDB *db.Store) {
	t.Helper()
	repositories := store.NewSQL(sqlDB)
	workflowMgr := workflow.NewManager(workflowpersistence.New(sqlDB), repositories, contractcheck.CatalogRegistry(t), nil)
	workflowMgr.Blueprints.Scaffold.Store = workflowpersistence.NewSessionScaffoldSQLStore(sqlDB)
	blueprintMgr := blueprint.NewManager(blueprinttest.NewFileStore(t.TempDir()))
	planDeps := plantest.Deps(workerrecords.New(sqlDB))
	planDeps.Plans, planDeps.Approvals = blueprintMgr, blueprintMgr
	planSvc := plantest.New(t, planDeps)
		contractcheck.FailErr(t, "worker.RegisterWorkerTools failed", err)
	}
	webRT, err := webresearch.WireRuntime(t.Context(), nil)
	contractcheck.FailErr(t, "webresearch.WireRuntime", err)
	if err := webresearch.RegisterToolsWithFactory(reg, webresearch.ToolDeps{
		Crawler:     webRT.Crawler,
		Discovery:   webRT.Discovery,
		FetchBudget: webRT.FetchBudget,
		Creds:       webRT.Creds, Config: webRT.Config, Catalog: webRT.Catalog, Registry: webRT.Registry,
	}, nil); err != nil {
		contractcheck.FailErr(t, "webresearch.RegisterToolsWithFactory failed", err)
	}
	}
	if err := workflowreview.RegisterReadReviewTool(reg, workflowMgr.Assignments.View); err != nil {
		contractcheck.FailErr(t, "workflowreview.RegisterReadReviewTool failed", err)
	}
}

// ContractServeBootRegistry mirrors serve boot tool registration for honesty checks.
func ContractServeBootRegistry(t *testing.T) *tools.DefaultRegistry {
	t.Helper()
	root := contractcheck.RepoRoot(t)
	configRoot := filepath.Join(root, "lycaon")
	rt, err := toolhost.NewRuntime(toolhost.RuntimeConfig{ConfigRoot: configRoot, Catalog: extpackstest.StockCatalog(t)})
	contractcheck.FailErr(t, "toolhost.NewRuntime failed", err)
	applyStockToolSchemas(t, rt)
	sqlDB := contractRegistryStore(t)
	registerCatalogToolsOnto(t, rt.Registry, sqlDB)
	scanStore := scan.NewSQLStore(sqlDB)
	coord := scantest.Coordinator(t, scanStore, nil)
	if err := scantoolapi.RegisterScanTools(rt.Registry, coord, scantoolapi.ResultViews{Reads: scanStore.Reads, FullPasses: scanStore.FullPasses}, &scannerfixture.MockRegistry{Scanner: &scannerfixture.MockScanner{}}, scancadence.New(scanStore, coord, &scannerfixture.MockRegistry{Scanner: &scannerfixture.MockScanner{}}, nil, scancfg.DefaultGatesConfig(), nil), nil, nil, nil); err != nil {
		contractcheck.FailErr(t, "scan.RegisterScanTools failed", err)
	}
	secretValues := credentialstoretest.Open(t, credentialstore.Slot{
		Path:      filepath.Join(t.TempDir(), credentialstore.VaultBasename),
		Namespace: credentialstore.NamespaceManagedSecrets,
		Context:   "contract managed secret",
	}, func(string) bool { return true })
	if err := native.RegisterSecretCapabilityTools(rt.Registry, secretcap.NewWithStore(sqlDB, secretValues, nil)); err != nil {
		contractcheck.FailErr(t, "native.RegisterSecretCapabilityTools failed", err)
	}
	if err := rt.RegisterHTTP(httpaction.Deps{Boundary: rt.Boundary}); err != nil {
		contractcheck.FailErr(t, "bind HTTP owner", err)
	}

	if err := worker.RegisterWorkerTools(rt.Registry, worker.WorkerToolDeps{Ops: &workerops.Service{}}); err != nil {
		contractcheck.FailErr(t, "worker.RegisterWorkerTools failed", err)
	}
	renderBudgets, err := browser.LoadRenderBudgets()
	contractcheck.FailErr(t, "browser.LoadRenderBudgets failed", err)
	raster := browser.NewRasterizer("", renderBudgets)
	handleStore := renderhandle.NewStore()
	if err := native.RegisterRenderViewTool(rt.Registry, rt.Boundary, raster, handleStore); err != nil {
		contractcheck.FailErr(t, "native.RegisterRenderViewTool failed", err)
	}
	if err := native.RegisterViewImageTool(rt.Registry, page.ViewImageDeps{
		Boundary:    rt.Boundary,
		Raster:      raster,
		HandleStore: handleStore,
	}); err != nil {
		contractcheck.FailErr(t, "native.RegisterViewImageTool failed", err)
	}
	if err := native.RegisterViewVideoTool(rt.Registry, page.ViewVideoDeps{Boundary: rt.Boundary, Pool: browser.NewPool(""), MaxBytes: 1 << 20}); err != nil {
		contractcheck.FailErr(t, "native.RegisterViewVideoTool failed", err)
	}
	if err := native.RegisterCapturePageTool(rt.Registry, browser.NewPool(""), nil, nil); err != nil {
		contractcheck.FailErr(t, "native.RegisterCapturePageTool failed", err)
	}
	pageReg := pagesession.NewRegistry(pagesession.DefaultConfig())
	t.Cleanup(func() { pageReg.Close(t.Context()) })
	if err := native.RegisterMeasurePageTool(rt.Registry, browser.NewPool(""), pageReg, nil); err != nil {
		contractcheck.FailErr(t, "native.RegisterMeasurePageTool failed", err)
	}
	if err := native.RegisterPageSessionTools(rt.Registry, browser.NewPool(""), pageReg, nil, nil); err != nil {
		contractcheck.FailErr(t, "native.RegisterPageSessionTools failed", err)
	}
	bgReg := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{})
	if err := native.RegisterTerminalSessionTools(rt.Registry, bgReg); err != nil {
		contractcheck.FailErr(t, "native.RegisterTerminalSessionTools failed", err)
	}
	wireContractProgramServices(t, rt, sqlDB)
	return rt.Registry
}

// RegisterCatalogToolsForContract registers the catalog tools with their
// shipped metadata, as the serving registry does.
func RegisterCatalogToolsForContract(t *testing.T) *tools.DefaultRegistry {
	t.Helper()
	schemas, err := extpacks.LoadEffectiveRegistrySchemas(extpackstest.StockCatalog(t))
	contractcheck.FailErr(t, "LoadEffectiveRegistrySchemas", err)
	reg, err := tools.NewCatalogRegistry(schemas)
	contractcheck.FailErr(t, "NewCatalogRegistry", err)
	sqlDB := contractRegistryStore(t)
	registerCatalogToolsOnto(t, reg, sqlDB)
	return reg
}

func wireContractProgramServices(t *testing.T, rt *toolhost.Runtime, sqlDB db.ReadHandle) {
	t.Helper()
	repositories := store.NewSQL(sqlDB)
	if err := rt.Commands.SetProgramServices(toolhost.ProgramServices{
		Recorder:  invocation.NewSQLRecorder(sqlDB),
		Blobs:     blobstore.Store{Root: t.TempDir()},
		Projector: captureprojection.New(nil, nil),
		Sessions:  repositories.Sessions, Provenance: repositories.Evidence, SourceObserver: repositories.Evidence,
	}); err != nil {
		contractcheck.FailErr(t, "rt.Commands.SetProgramServices failed", err)
	}
}
