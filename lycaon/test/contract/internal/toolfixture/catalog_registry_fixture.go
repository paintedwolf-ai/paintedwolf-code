package toolfixture

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/blobstore"
	"github.com/lycaon/lycaon/internal/blueprint"
	"github.com/lycaon/lycaon/internal/blueprint/blueprinttest"
	"github.com/lycaon/lycaon/internal/board"
	"github.com/lycaon/lycaon/internal/browser"
	"github.com/lycaon/lycaon/internal/browser/pagesession"
	"github.com/lycaon/lycaon/internal/browser/renderhandle"
	"github.com/lycaon/lycaon/internal/call"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/credentialstore"
	"github.com/lycaon/lycaon/internal/credentialstore/credentialstoretest"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/findings/findingstest"
	"github.com/lycaon/lycaon/internal/heldcall"
	"github.com/lycaon/lycaon/internal/httpaction"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/reviewcoverage"
	"github.com/lycaon/lycaon/internal/scan"
	scancadence "github.com/lycaon/lycaon/internal/scan/cadence"
	scancfg "github.com/lycaon/lycaon/internal/scan/configuration"
	scannerfixture "github.com/lycaon/lycaon/internal/scan/scantest"
	scantoolapi "github.com/lycaon/lycaon/internal/scan/toolapi"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	repotest "github.com/lycaon/lycaon/internal/testsetup/repoinfo"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/internal/testutil/scantest"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/heldtools"
	"github.com/lycaon/lycaon/internal/tools/native/page"
	reporttools "github.com/lycaon/lycaon/internal/tools/native/reporting"
	workertools "github.com/lycaon/lycaon/internal/tools/native/workercontrol"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/internal/webresearch"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/worker/workertest"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerplan"
	"github.com/lycaon/lycaon/internal/workerplan/plantest"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workflow"
	workflowcatalog "github.com/lycaon/lycaon/internal/workflow/catalog"
	workflowcomposition "github.com/lycaon/lycaon/internal/workflow/composition"
	workflowdrafts "github.com/lycaon/lycaon/internal/workflow/drafts"
	workflowinputs "github.com/lycaon/lycaon/internal/workflow/inputs"
	workflowpersistence "github.com/lycaon/lycaon/internal/workflow/persistence"
	workflowphases "github.com/lycaon/lycaon/internal/workflow/phases"
	workflowreview "github.com/lycaon/lycaon/internal/workflow/review"
	workflowstatetools "github.com/lycaon/lycaon/internal/workflow/statetools"
	"github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/workflowfixture"
)

func contractRegistryStore(t *testing.T) *db.Store {
	t.Helper()
	sqlDB := testdbfixture.Open(t, "tool-registry.db")
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, t.TempDir())
	return sqlDB
}

func registerCatalogToolsOnto(t *testing.T, reg *tools.DefaultRegistry, sqlDB *db.Store, queue *worker.SQLQueue, tasks *worker.TaskReads) {
	t.Helper()
	repositories := store.NewSQL(sqlDB)
	workflowMgr := workflow.NewManager(workflowpersistence.New(sqlDB), repositories, contractcheck.CatalogRegistry(t), nil)
	if err := workflowstatetools.RegisterStateTools(reg, workflowstatetools.StateToolDeps{Resolver: &workflowMgr.Resolver, Starts: workflowMgr.Starts, Scaffold: workflowMgr.Blueprints.Scaffold, Sessions: repositories.Sessions}); err != nil {
		contractcheck.FailErr(t, "workflow.RegisterStateTools failed", err)
	}
	blueprintMgr := blueprint.NewManager(blueprinttest.NewFileStore(t.TempDir()))
	planDeps := plantest.Deps(workerrecords.New(sqlDB))
	planDeps.Plans, planDeps.Approvals = blueprintMgr, blueprintMgr
	planSvc := plantest.New(t, planDeps)
	if err := workerplan.RegisterPlanFromBlueprintTool(reg, planSvc); err != nil {
		contractcheck.FailErr(t, "workerplan.RegisterPlanFromBlueprintTool failed", err)
	}
	boardSnap := &board.SnapshotBuilder{Repo: repotest.NewProvider(t)}
	if err := board.RegisterBoardTools(reg, board.ToolDeps{Builder: boardSnap}); err != nil {
		contractcheck.FailErr(t, "board.RegisterBoardTools failed", err)
	}
	findingsScope := t.TempDir()
	if err := native.RegisterRecordFindingTool(reg, reporttools.RecordFindingGates{}, findingstest.New(t, findingsScope), func(_ context.Context, _ string) string {
		return findingsScope
	}); err != nil {
		contractcheck.FailErr(t, "native.RegisterRecordFindingTool failed", err)
	}
	if err := native.RegisterMessageCoordinatorTool(reg, workertools.MessageCoordinatorDeps{}); err != nil {
		contractcheck.FailErr(t, "native.RegisterMessageCoordinatorTool failed", err)
	}
	if err := worker.RegisterWorkerTools(reg, worker.WorkerToolDeps{
		Ops:     &workerops.Service{},
		Queue:   queue,
		Tasks:   tasks,
		Workers: worker.DefaultWorkersConfig(),
		Plan:    planSvc,
		ComposePrompt: func(_ context.Context, _ tools.ToolContext, _ string, brief api.WorkerTaskCharter, _ *api.WorkerTask, _ *reviewcoverage.Binding) (string, error) {
			return brief.Goal, nil
		},
	}); err != nil {
		contractcheck.FailErr(t, "worker.RegisterWorkerTools failed", err)
	}
	if err := native.RegisterUpdateProgressTool(reg, progress.NewSQLStore(sqlDB, store.NewSQL(sqlDB)), func(_ context.Context, id string) string {
		return id
	}, nil); err != nil {
		contractcheck.FailErr(t, "native.RegisterUpdateProgressTool failed", err)
	}
	if err := native.RegisterCompleteLegTool(reg, func(_ context.Context, args map[string]any, tc tools.ToolContext) (*api.WorkerReportAcceptance, error) {
		report, err := workercompletion.DecodeCompleteLegArgs(args)
		if err != nil {
			return nil, err
		}
		return &api.WorkerReportAcceptance{WorkerID: tc.Identity.WorkerJobID, Report: workercompletion.ReportWire(report), Grounding: &api.CitationGrounding{}}, nil
	}); err != nil {
		contractcheck.FailErr(t, "native.RegisterCompleteLegTool failed", err)
	}
	if err := native.RegisterRequestDecisionTool(reg, workertools.RequestDecisionDeps{}); err != nil {
		contractcheck.FailErr(t, "native.RegisterRequestDecisionTool failed", err)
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
	templates, err := workflowcomposition.LoadTemplatesEffective(extpackstest.StockCatalog(t))
	contractcheck.FailErr(t, "load workflow templates", err)
	sessionWF := workflowdrafts.NewSQL(sqlDB)
	resolver := workflowcatalog.Resolver{SessionStore: sessionWF}
	if err := workflow.RegisterCatalogSummariesTool(reg, resolver, sessionWF, templates); err != nil {
		contractcheck.FailErr(t, "workflow.RegisterCatalogSummariesTool failed", err)
	}
	if err := workflowinputs.RegisterAskUserTool(reg, workflowMgr.Asks, nil); err != nil {
		contractcheck.FailErr(t, "workflowinputs.RegisterAskUserTool failed", err)
	}
	if err := workflowphases.RegisterAdvanceTool(reg, workflowMgr.Phases); err != nil {
		contractcheck.FailErr(t, "workflowphases.RegisterAdvanceTool failed", err)
	}
	if err := workflowphases.RegisterTransitionTool(reg, workflowMgr.Phases); err != nil {
		contractcheck.FailErr(t, "workflowphases.RegisterTransitionTool failed", err)
	}
	if err := workflow.RegisterFanoutPlanTool(reg, workflowMgr.Fanout); err != nil {
		contractcheck.FailErr(t, "workflow.RegisterFanoutPlanTool failed", err)
	}
	if err := workflowreview.RegisterSubmitVerdictTool(reg, workflowMgr.Verdicts); err != nil {
		contractcheck.FailErr(t, "workflowreview.RegisterSubmitVerdictTool failed", err)
	}
	if err := workflowreview.RegisterReadReviewTool(reg, workflowMgr.Assignments.View); err != nil {
		contractcheck.FailErr(t, "workflowreview.RegisterReadReviewTool failed", err)
	}
	c := workflowfixture.ContractWorkflowComposer(t)
	c.Templates = templates
	if err := workflow.RegisterComposeTool(reg, c); err != nil {
		contractcheck.FailErr(t, "workflow.RegisterComposeTool failed", err)
	}
	if err := workflow.RegisterComposeFromTemplateTool(reg, c); err != nil {
		contractcheck.FailErr(t, "workflow.RegisterComposeFromTemplateTool failed", err)
	}
	persister := &workflowcomposition.Persister{
		SessionStore: sessionWF,
	}
	if err := workflow.RegisterPersistTool(reg, persister); err != nil {
		contractcheck.FailErr(t, "workflow.RegisterPersistTool failed", err)
	}
	callLookup := call.StoreSessionLookup{Get: func(context.Context, string) (string, error) {
		return "/tmp/project", nil
	}}
	if err := call.RegisterHandoffTools(reg, call.HandoffToolDeps{
		Calls: call.NewSQLManager(sqlDB, callLookup),
	}); err != nil {
		contractcheck.FailErr(t, "call.RegisterHandoffTools failed", err)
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
	queue, tasks := workertest.OnDatabase(t, sqlDB, 2)
	registerCatalogToolsOnto(t, rt.Registry, sqlDB, queue, tasks)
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

	agents := orchestration.NewMemoryAgentRegistry()
	contractcheck.FailErr(t, "LoadRequiredAgentRegistry", orchestration.LoadRequiredAgentRegistry(context.Background(), agents))
	planSvc := plantest.New(t, plantest.Deps(workerrecords.New(sqlDB)))
	if err := worker.RegisterTaskTool(rt.Registry, worker.TaskToolDeps{
		Queue:         queue,
		Agents:        agents,
		Workers:       worker.DefaultWorkersConfig(),
		WorkerRecords: workerrecords.New(sqlDB),
		Reviews:       &workerops.Service{},
		Plan:          planSvc,
		ComposePrompt: func(_ context.Context, _ tools.ToolContext, _ string, brief api.WorkerTaskCharter, _ *api.WorkerTask, _ *reviewcoverage.Binding) (string, error) {
			return brief.Goal, nil
		},
	}); err != nil {
		contractcheck.FailErr(t, "worker.RegisterTaskTool failed", err)
	}
	if err := worker.RegisterWorkerTools(rt.Registry, worker.WorkerToolDeps{
		Ops:     &workerops.Service{},
		Queue:   queue,
		Tasks:   tasks,
		Workers: worker.DefaultWorkersConfig(),
		Plan:    planSvc,
		ComposePrompt: func(_ context.Context, _ tools.ToolContext, _ string, brief api.WorkerTaskCharter, _ *api.WorkerTask, _ *reviewcoverage.Binding) (string, error) {
			return brief.Goal, nil
		},
	}); err != nil {
		contractcheck.FailErr(t, "worker.RegisterWorkerTools failed", err)
	}
	if err := loopwake.RegisterWaitTool(rt.Registry, loopwake.NewLoopEngine().Subscriptions, loopwake.WaitToolDeps{
		WorkerKnown: func(context.Context, string, string) bool { return true },
	}); err != nil {
		contractcheck.FailErr(t, "loopwake.RegisterWaitTool failed", err)
	}
	if err := watch.RegisterWatchTools(rt.Registry, watch.ToolDeps{
		Store: watch.NewStore(sqlDB, nil, watch.ProjectRootAuthority(sqlDB)),
	}); err != nil {
		contractcheck.FailErr(t, "watch.RegisterWatchTools failed", err)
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
	if err := heldtools.Register(rt.Registry, heldcall.New(nil, nil)); err != nil {
		contractcheck.FailErr(t, "heldtools.Register failed", err)
	}
	wireContractProgramServices(t, rt, sqlDB)
	if err := native.RegisterRecallTool(rt.Registry, recall.NewService(sqlDB, t.TempDir())); err != nil {
		contractcheck.FailErr(t, "native.RegisterRecallTool failed", err)
	}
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
	queue, tasks := workertest.OnDatabase(t, sqlDB, 2)
	registerCatalogToolsOnto(t, reg, sqlDB, queue, tasks)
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
