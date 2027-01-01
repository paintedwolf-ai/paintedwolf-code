package app

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/branchretention"
	"github.com/lycaon/lycaon/internal/contentblob"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/debugretention"
	"github.com/lycaon/lycaon/internal/enginework"
	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/scan"
	sessioncheckpoint "github.com/lycaon/lycaon/internal/session/checkpoint"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/internal/workcount"
)

func registerBackgroundRunners(b *serveBuilder, app *ServeApp) {
	type registration struct {
		run  func(context.Context) error
		mode runnerMode
	}
	byName := make(map[string]registration, len(serveRunnerOrder))
	byName["boot-recovery"] = registration{run: b.runServeRecovery, mode: runnerStartupOnce}
	if b.workflows != nil && b.workflows.Manager != nil && b.workflows.Manager.Children != nil {
		byName["workflow-deferred-recovery"] = registration{
			run:  b.workflows.Manager.Children.RunDeferredRecoveries,
			mode: runnerBackgroundOnce,
		}
	}
	if b.storage.Projects != nil && b.storage.Directory != "" {
		byName["store-coupled-reconcile"] = registration{run: func(ctx context.Context) error {
			if err := reconcileStoreCoupledStorage(b, ctx); err != nil {
				return err
			}
			ticker := time.NewTicker(24 * time.Hour)
			defer ticker.Stop()
			tick := workcount.StartPeriodic("app.storeCoupledReconcile", 24*time.Hour)
			defer tick.Stop()
			for {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-ticker.C:
					tick.Wake()
					if err := reconcileStoreCoupledStorage(b, ctx); err != nil {
						return err
					}
				}
			}
		}}
	}
	if b.storage.Database != nil {
		byName["wal-checkpointer"] = registration{run: func(ctx context.Context) error {
			return db.RunWALCheckpointer(ctx, b.storage.Database, b.storage.Path)
		}}
	}
	if b.storage.Database != nil && b.storage.Retention.Enabled {
		byName["store-maintenance"] = registration{run: func(ctx context.Context) error {
			return db.RunMaintenance(ctx, b.storage.Database, b.storage.Retention)
		}}
	}
	if b.storage.Database != nil && b.storage.Database.IntegrityAuditDue() {
		byName["store-integrity-audit"] = registration{run: func(ctx context.Context) error {
			return runStoreIntegrityAudit(ctx, b.storage.Database, b.storage.UpgradeReady)
		}}
	}
	if service := b.security.Capabilities(); service != nil {
		byName["managed-secret-maintenance"] = registration{run: service.RunMaintenance}
	}
	if b.security.Unlocks != nil {
		byName["vault-unlock-sweep"] = registration{run: b.security.Unlocks.RunSweeper}
	}
	if b.sessions != nil && b.sessions.Manager != nil && b.sessions.Manager.Coordinator.Runtime != nil {
		if ws := b.sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Waits.Subscriptions.WatchStore(); ws != nil {
			byName["watch-scheduler"] = registration{run: func(ctx context.Context) error {
				return runWatchScheduler(ctx, ws, time.Second)
			}}
		}
	}
	if b.watchQueries != nil {
		byName["watch-queries"] = registration{run: b.watchQueries.Run}
	}
	if b.worker.poller != nil {
		byName["worker-poller"] = registration{run: b.worker.poller.Run}
	}
	if b.scanning != nil && b.scanning.Runner != nil {
		byName["scan-runner"] = registration{run: b.scanning.Runner.Run}
	}
	if b.scanning != nil && b.scanning.Cadence != nil {
		byName["scan-cadence"] = registration{run: b.scanning.Cadence.Run}
	}
	if b.boards != nil && b.boards.WarmRunner != nil {
		byName["warm-runner"] = registration{run: b.boards.WarmRunner.Run}
	}
	if _, ok := b.decisions.Warmer(); ok {
		mode := runnerStartupOnce
		if b.decisions.NeedsProvisioning() {
			mode = runnerBackgroundOnce
		}
		byName["decision-engine-warm"] = registration{run: b.decisions.Warm, mode: mode}
	}
	if b.storage.SourceLedger != nil {
		byName["source-blob-gc"] = registration{run: func(ctx context.Context) error {
			return b.storage.SourceLedger.Retention.RunBlobGC(ctx, sourceledger.BlobGCInterval, sourceledger.BlobGCRetry)
		}}
		byName["interrupted-outside-folders"] = registration{run: b.storage.SourceLedger.Commands.RecordInterruptedFolders, mode: runnerBackgroundOnce}
	}
	if b.storage.Database != nil && b.storage.Directory != "" {
		byName["content-blob-gc"] = registration{run: func(ctx context.Context) error {
			return contentblob.RunGC(ctx, contentblob.GCDeps{Database: b.storage.Database, Queries: db.New(b.storage.Database), DataDir: b.storage.Directory, Guard: &b.storage})
		}}
		byName["history-retention"] = registration{run: b.server.HistoryStorage.Run}
		byName["prompt-attachment-maintenance"] = registration{run: b.server.Server.Admin.Prompt.Attachments.RunPromptAttachmentMaintenance}
		byName["content-density"] = registration{run: func(ctx context.Context) error {
			deps := contentblob.DensityDeps{Queries: db.New(b.storage.Database), DataDir: b.storage.Directory}
			return contentblob.RunDensity(ctx, deps, contentblob.DefaultDensityConfig())
		}}
	}
	if b.storage.Directory != "" {
		byName["debug-retention"] = registration{run: func(ctx context.Context) error {
			return debugretention.Run(ctx, b.storage.Directory, debugretention.DefaultConfig())
		}}
	}
	if b.workerRuntime != nil && b.workerRuntime.Queue != nil && b.workerRuntime.BranchRoot != "" {
		byName["worker-branch-retention"] = registration{run: func(ctx context.Context) error {
			return branchretention.Run(ctx, b.workerRuntime.BranchRetentionDeps(), branchretention.DefaultConfig())
		}}
	}
	if b.storage.Directory != "" {
		if run, ok := workSnapshotRunner(b.storage.Directory); ok {
			byName["work-snapshot"] = registration{run: run}
		}
	}
	for _, name := range serveRunnerOrder {
		entry, ok := byName[name]
		if !ok {
			continue
		}
		if b.storage.Database != nil && cleanupRequiresIntegrity(name) {
			entry.run = afterIntegrityAudit(b.storage.Database, entry.run)
		}
		switch entry.mode {
		case runnerStartupOnce:
			app.registerOneShotRunner(name, entry.run)
		case runnerBackgroundOnce:
			app.registerBackgroundOneShotRunner(name, entry.run)
		default:
			app.registerRunner(name, entry.run)
		}
	}
}

// reconcileStoreCoupledStorage removes host storage that the store let go: the
// checkpoints of deleted sessions, released worker folders and the results of
// deleted scans. Files the store has no record of stay. Project trees go when
// the registry no longer names them. It refuses once the store path is replaced:
// the registry then describes another store and every tree would look orphaned.
func reconcileStoreCoupledStorage(b *serveBuilder, ctx context.Context) error {
	if err := b.storage.Verify(); err != nil {
		return err
	}
	projects, err := b.storage.Projects.List(ctx)
	if err != nil {
		return err
	}
	ids := make(map[string]struct{}, len(projects))
	var roots []string
	for i := range projects {
		ids[projects[i].ID] = struct{}{}
		for _, root := range projects[i].Roots {
			roots = append(roots, root.Path)
		}
	}
	removedHost, hostErr := project.ReconcileHostStorage(b.storage.Directory, ids)
	removedCheckpoints, checkpointErr := removeReleasedCheckpoints(ctx, db.New(b.storage.Database), b.storage.Directory)
	removedCatalogs, catalogErr := sourcecatalog.Process().Trees.ReconcileTreeStores(ctx, roots)
	var removedSandboxes int
	var sandboxErr error
	if b.workerRuntime != nil {
		removedSandboxes, sandboxErr = b.workerRuntime.ReconcileWorkerSandboxes(ctx, roots)
	}
	removedSpills, spillErr := scan.ReconcileSpills(ctx, b.storage.Directory, b.scanning.Store)
	removedWork, workErr := exec.RemoveEndedWork()
	if removedHost+removedCheckpoints+removedCatalogs+removedSandboxes+removedSpills+removedWork > 0 {
		slog.InfoContext(ctx, "reconciled orphan store-coupled storage",
			"host_trees", removedHost, "session_checkpoints", removedCheckpoints,
			"catalog_generations", removedCatalogs, "worker_sandboxes", removedSandboxes,
			"scan_spills", removedSpills, "ended_process_work", removedWork)
	}
	return errors.Join(hostErr, checkpointErr, catalogErr, sandboxErr, spillErr, workErr)
}

func removeReleasedCheckpoints(ctx context.Context, q *db.Queries, dataDir string) (int, error) {
	sessions, err := q.ReleasedFiles(ctx, db.ReleasedSession)
	if err != nil || len(sessions) == 0 {
		return 0, err
	}
	gone, removed, err := sessioncheckpoint.RemoveSessions(dataDir, sessions)
	return removed, errors.Join(err, q.ForgetReleased(ctx, db.ReleasedSession, gone))
}

func (b *serveBuilder) registerRecovery(e bootrecovery.Entry) error {
	if b.startup.recovery == nil {
		b.startup.recovery = bootrecovery.New()
	}
	return b.startup.recovery.Register(e)
}

func (b *serveBuilder) runBuildRecovery() error {
	return b.reportRecovery(b.startup.recovery.Run(b.startup.ctx, bootrecovery.PhaseBuild))
}

func (b *serveBuilder) runServeRecovery(ctx context.Context) error {
	return b.reportRecovery(b.startup.recovery.Run(ctx, bootrecovery.PhaseServe))
}

func (b *serveBuilder) reportRecovery(report bootrecovery.Report, err error) error {
	if err != nil {
		return err
	}
	log := b.startup.logger
	if log == nil {
		log = slog.Default()
	}
	for _, outcome := range report.Outcomes {
		for _, item := range outcome.Unsettled {
			log.Error("startup recovery left an item unsettled", "entry", outcome.Name,
				"item_kind", item.Kind, "item", item.ID, "error", item.Err)
		}
		if !outcome.Degraded() && !outcome.Skipped() {
			log.Debug("startup recovery settled", "entry", outcome.Name, "kind", string(outcome.Kind),
				"phase", string(outcome.Phase), "duration", outcome.Duration)
		}
	}
	for _, outcome := range report.Degraded() {
		switch {
		case outcome.Skipped():
			log.Error("startup recovery skipped; a dependency did not settle",
				"entry", outcome.Name, "kind", string(outcome.Kind),
				"phase", string(outcome.Phase), "blocked_by", outcome.Blocked)
		default:
			log.Error("startup recovery degraded; this subsystem stays unresolved",
				"entry", outcome.Name, "kind", string(outcome.Kind),
				"phase", string(outcome.Phase), "error", outcome.Err)
		}
	}
	return report.Err()
}

func runWatchScheduler(ctx context.Context, ws *watch.Store, maxIdle time.Duration) error {
	if maxIdle <= 0 {
		maxIdle = time.Second
	}
	workerCtx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		ws.RunAmbientWakes(workerCtx)
	}()
	defer wg.Wait()
	defer cancel()

	wait := ws.NextDueWait(maxIdle)
	timer := time.NewTimer(wait)
	defer timer.Stop()
	tick := workcount.StartPeriodic("app.runWatchScheduler", maxIdle)
	defer tick.Stop()
	ctx = tick.Context(ctx)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			tick.WakeAfter(wait, maxIdle)
			if err := ws.AdvanceDue(ctx); err != nil && ctx.Err() == nil {
				slog.WarnContext(ctx, "Watch scheduler deferred failed deadlines")
			}
			wait = ws.NextDueWait(maxIdle)
			timer.Reset(wait)
		}
	}
}

// workSnapshotRunner keeps the profile's engine work snapshot current when its
// diagnostics.work_snapshot setting is on.
func workSnapshotRunner(profileDir string) (func(context.Context) error, bool) {
	on, err := enginework.SnapshotEnabled(profileDir)
	if err != nil {
		slog.Warn("engine work snapshot setting unreadable; snapshot off", "error", err)
		return nil, false
	}
	if !on {
		return nil, false
	}
	path := filepath.Join(profileDir, enginework.SnapshotName)
	return func(ctx context.Context) error { return enginework.WriteSnapshots(ctx, path) }, true
}
