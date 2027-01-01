package app

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/app/scanning"
	"github.com/lycaon/lycaon/internal/app/workerruntime"
	"github.com/lycaon/lycaon/internal/app/workflows"
	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/projectcontrib"
	"github.com/lycaon/lycaon/internal/scan"
	scanexecution "github.com/lycaon/lycaon/internal/scan/execution"
	"github.com/lycaon/lycaon/internal/session/coordinatorcontrol"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/pkg/api"
)

func (b *serveBuilder) wireWorkflows() error {
	b.workerRuntime = workerruntime.New(b.storage.Database, b.events.Outbox, b.worker.cfg)

	var err error
	b.workflows, err = workflows.Build(b.startup.ctx, workflows.Dependencies{
		Database:            b.storage.Database,
		DataDir:             b.storage.Directory,
		ModuleRoot:          b.catalog.ModuleRoot,
		EffectiveCatalog:    b.catalog.Effective,
		Projects:            b.storage.Projects,
		Sessions:            b.storage.Sessions,
		SessionManager:      b.sessions.Manager,
		EventsOutbox:        b.events.Outbox,
		EventPublisher:      b.events.Publisher,
		AuthzRecorder:       b.security.Authority.Recorder,
		WebResearchConfig:   nil,
		ProjectSettingsGate: b.settings.ProjectSurfaceGate(projectcontrib.SurfaceProjectSettings, b.storage.Projects),
	}, b.registerRecovery)
	if err != nil {
		return err
	}

	b.sessions.Manager.Verification.SetEvidenceStore(b.workflows.Evidence)
	if b.settings.Service != nil {
		b.sessions.Manager.Verification.SetVerifyConfig(b.settings.Service.Verify)
		if b.execution.Host != nil {
			b.execution.Host.Commands.SetVerifyDeclaredCommand(b.settings.Service.Verify.VerifyTestCommand)
		}
	}
	return b.wireWorkflowScanServices()
}

func (b *serveBuilder) wireWorkflowScanServices() error {
	b.git.mgr = git.NewManagerAt(gitCommitRecords(b.storage.Directory))
	if err := b.registerRecovery(bootrecovery.Entry{
		Name: "git-commits", Kind: bootrecovery.KindJournal, Phase: bootrecovery.PhaseBuild,
		Run: func(ctx context.Context) error { b.git.mgr.SettleIndexLocks(ctx); return nil },
	}); err != nil {
		return err
	}
	b.git.status = git.NewStatusCache(b.git.mgr)
	releaseGitStatus := b.git.status.RegisterRepochangeObserver()
	b.startup.resources.TrackInput("git-status-observer", 22, func(context.Context) error { releaseGitStatus(); return nil })
	b.git.repoSets = git.NewRepoSetCache(git.DefaultStatusCacheTTL)
	releaseRepoSets := b.git.repoSets.RegisterRepochangeObserver()
	b.startup.resources.TrackInput("git-repo-set-observer", 22, func(context.Context) error { releaseRepoSets(); return nil })

	snapshotStore := b.storage.SourceLedger.Snapshots

	var err error
	b.scanning, err = scanning.Build(b.startup.ctx, scanning.Dependencies{
		Resources:             b.startup.resources,
		Database:              b.storage.Database,
		DataDir:               b.storage.Directory,
		ModuleRoot:            b.catalog.ModuleRoot,
		Events:                b.events.Outbox,
		Publisher:             b.events.Publisher,
		GitMgr:                b.git.mgr,
		Snapshots:             snapshotStore,
		Settings:              b.settings.Service,
		Projects:              b.storage.Projects,
		SurfaceGate:           b.settings.ProjectSurfaceGate(projectcontrib.SurfaceScanConfig, b.storage.Projects),
		EvidenceStore:         b.workflows.Evidence,
		SimpleInspector:       b.workflows.Inspector,
		FingerprintScannerKey: b.security.Fingerprinter.ScannerKey,
		ScanIgnores:           b.security.ScanIgnores,
		InjectRenderer:        b.workerRuntime.InjectRenderer,
		Fixtures: scanning.ScannerFixtures{
			Registry:         b.startup.cfg.TestScanRegistry,
			AdvisoryDatabase: b.startup.cfg.TestAdvisoryDatabase,
		},
		WorkflowRunsGet:    b.workflows.Store.Runs.Get,
		WorkflowRunParams:  b.workflows.Manager.Obligations.ObligationParams,
		WorkflowRunEntryID: b.workflows.Manager.Obligations.EntryID,
		OnDelta:            forwardScanDelta(b.sessions.Manager.Coordinator.Scans),
		OnScanDone: func(ctx context.Context, completed api.CodeScan) {
			b.sessions.Manager.Coordinator.Scans.Finished(ctx, completed)
		},
		OnScanCloseout: func(ctx context.Context, completed api.CodeScan) error {
			b.deliverOrRetry(ctx, "scan_closeout:"+completed.ID, func(retryCtx context.Context) error {
				return b.workerRuntime.OnScanCloseout(retryCtx, completed)
			})
			return nil
		},
		WorkflowTerminals: func(ctx context.Context, scanID string) error {
			if scanID == "" {
				return scanning.ReconcileTerminals(ctx, b.scanning.Store, "", b.workflows.Manager.Obligations.RecordObligationTerminal)
			}
			b.deliverOrRetry(ctx, "scan_workflow_terminals:"+scanID, func(retryCtx context.Context) error {
				return scanning.ReconcileTerminals(retryCtx, b.scanning.Store, scanID, b.workflows.Manager.Obligations.RecordObligationTerminal)
			})
			return nil
		},
		BindMovedFiles: func(ctx context.Context, completed api.CodeScan) error {
			runs, lErr := b.workflows.Store.Runs.ListRunning(ctx)
			if lErr != nil {
				return lErr
			}
			return scanning.BindMovedFiles(ctx, b.scanning.Store, runs, completed)
		},
	})
	if err != nil {
		return err
	}

	b.workflows.Manager.Coverage.Inventory = workflowScanInventory{store: b.scanning.Store}
	b.sessions.Manager.SetReportDocumentChecker(b.workflows.Manager.Reports)
	b.sessions.Manager.Coordinator.Scans.Evidence = b.workflows.Manager.Coverage
	b.sessions.Manager.Coordinator.Owed.Scan = b.scanning.Store.Reads.Get
	b.sessions.Manager.Coordinator.Owed.CompareScan = func(ctx context.Context, scanID string) (*coordinatorcontrol.ScanComparison, error) {
		return compareFinishedScan(ctx, b.scanning.Coordinator, scanID)
	}
	b.sessions.Manager.Coordinator.Owed.RunningScans = b.runningScans
	b.sessions.Manager.Coordinator.Scans.OwedSessions = func(ctx context.Context, scanID string) ([]string, error) {
		return owedresults.SessionsOwedScan(ctx, b.storage.Database, scanID)
	}

	b.events.BindWorkers(b.workerRuntime.Tasks)
	b.workerRuntime.Queue.SetWorkflowDomains(&worker.WorkflowDomains{Runs: b.workflows.Manager.Policy, Tasks: b.workflows.Manager.Fanout})
	b.workflows.Store.Transactions.SetWorkerRunnableNotifier(b.workerRuntime.Queue)

	if err := b.seedHostPowerWork(); err != nil {
		return err
	}

	return b.wireWorkflowConditions()
}

func (b *serveBuilder) seedHostPowerWork() error {
	openWorkers, err := b.workerRuntime.Tasks.List(b.startup.ctx, "", api.WorkerStatusPending, api.WorkerStatusRunning)
	if err != nil {
		return fmt.Errorf("seed host power from workers: %w", err)
	}
	for i := range openWorkers {
		b.settings.Power.SetActive("worker:"+openWorkers[i].ID, true)
	}
	openScans, err := b.scanning.Store.Reads.ListOpen(b.startup.ctx)
	if err != nil {
		return fmt.Errorf("seed host power from scans: %w", err)
	}
	for i := range openScans {
		b.settings.Power.SetActive("scan:"+openScans[i].ID, true)
	}
	return nil
}

func (b *serveBuilder) wireWorkflowConditions() error {
	var scannersEnabled func() bool
	if b.settings.Service != nil && b.settings.Service.Review != nil {
		scannersEnabled = func() bool { return b.settings.Service.SecurityScanners.Effective().Enabled }
	}
	err := b.workflows.BuildConditions(b.startup.ctx, workflows.ConditionDependencies{
		ModuleRoot:              b.catalog.ModuleRoot,
		PlanCloseout:            b.workerRuntime.PlanCloseoutComplete,
		PlanWorkIDs:             b.workerRuntime.PlanWorkIDs,
		ScanReads:               b.scanning.Store.Reads,
		ScanObligation:          b.scanning.Obligation,
		Snapshots:               b.storage.SourceLedger.Snapshots,
		GatesCfg:                b.scanning.GatesCfg,
		SecurityScannersEnabled: scannersEnabled,
		Checkpoints:             b.sessions.Checkpoints,
		WorkerTasks:             b.workerRuntime.Tasks,
		WorkerState:             b.sessions.Manager.Workers.State,
		Agents:                  b.agents.Registry,
		Postures:                b.agents.Postures,
		EffectiveCatalog:        b.catalog.Effective,
		ProjectSettingsGate:     b.settings.ProjectSurfaceGate(projectcontrib.SurfaceProjectSettings, b.storage.Projects),
		SourceVerifyPassed:      b.sessions.Manager.Verification.WorkflowSourceVerifyPassed,
		DeliveryReported:        b.sessions.Manager.Runner.Transcript.DeliveredWorkflowPhase,
		PolicyCodes:             &b.sessions.Manager.Catalog,
	})
	if err != nil {
		return err
	}

	if b.settings.Service != nil && b.settings.Service.Review != nil {
		contentApply := &toolhost.ContentApplyService{
			Mgr:      b.sessions.Checkpoints,
			Review:   b.settings.Service.Review,
			Skips:    b.sessions.ReviewSkips,
			Workflow: b.workflows.Manager.Policy,
		}
		b.execution.Host.Mutations.SetContentApply(contentApply)
		if b.execution.Host.Executor != nil && b.execution.Host.Executor.Approvals != nil {
			b.execution.Host.Executor.Approvals.SetContentReview(contentApply)
		}
	}
	if b.execution.Host != nil && b.workflows.Manager != nil {
		releaseBlueprintObserver := b.execution.Host.Mutations.SetBlueprintWriteObserver(b.workflows.Manager.Blueprints)
		b.startup.resources.Track("blueprint-write-observer", 22, releaseBlueprintObserver)
	}
	b.workflows.Manager.Obligations.Register(b.scanning.Obligation)
	workflowTaskQuery1 := func(ctx context.Context, runID string) ([]api.WorkerTask, error) {
		return b.workerRuntime.Tasks.ListByWorkflowRunID(ctx, runID)
	}
	b.workflows.Manager.Fanout.WorkerTasks = workflowTaskQuery1
	b.workflows.Manager.Coverage.WorkerTasks = workflowTaskQuery1
	b.workflows.Manager.Verdicts.Questions.WorkerTasks = workflowTaskQuery1
	b.workflows.Manager.Verdicts.WorkerTasks = workflowTaskQuery1
	b.workflows.Manager.Verdicts.Evidence.WorkerTasks = workflowTaskQuery1
	b.security.BindSpawnAgents(b.workflows.Manager.Policy.AllowedAgents)
	b.workflows.Manager.Verdicts.Evidence.EvidenceDigests = append(b.workflows.Manager.Verdicts.Evidence.EvidenceDigests, scan.WorkflowEvidenceDigest(b.scanning.Store.Reads))
	return nil
}

// gitCommitRecords is the folder that names the commits being made.
func gitCommitRecords(dataDir string) string { return filepath.Join(dataDir, "git-commits") }

func forwardScanDelta(scans *coordinatorcontrol.Scans) func(context.Context, api.CodeScan, scanexecution.DeltaAttribution) {
	return func(ctx context.Context, completed api.CodeScan, delta scanexecution.DeltaAttribution) {
		if completed.TargetKind != api.ScanTargetPaths {
			return
		}
		scans.Delta(ctx, completed, coordinatorcontrol.ScanDeltaGroups{
			IntroducedByEdits: delta.IntroducedByEdits,
			NewlyRecorded:     delta.NewlyRecorded,
			FixedByEdits:      delta.FixedByEdits,
			Cleared:           delta.Cleared,
		})
	}
}
