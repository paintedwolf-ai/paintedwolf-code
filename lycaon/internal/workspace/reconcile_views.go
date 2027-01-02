package workspace

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
)

const adapterRuntimeDirName = ".adapter"

// discoveredView joins a recorded view to the branch it serves, when one exists.
type discoveredView struct {
	view    recovery.RecordedView
	root    string
	rebuild bool
}

var errMissingIdentity = errors.New("worker view identity is unavailable")

// The adapter records the serving directory before a worker can use the
// view. Its project may differ from the active root of an older branch.
func recordedViewForBranch(coord *recovery.Coordinator, stateRoot, jobID, root string, load func(string) ([]adapter.RecordedConnection, error)) (recovery.RecordedView, bool, error) {
	meta, err := ReadBranchMeta(stateRoot, root)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return recovery.RecordedView{}, false, err
	}
	viewID := meta.ViewID
	if viewID == "" {
		viewID = jobID
	}
	id, found, err := coord.LoadMountIdentity(jobID, viewID)
	if err != nil {
		return recovery.RecordedView{}, false, err
	}
	if !found {
		switch meta.folderState() {
		case folderCleared, folderMaterialized, folderSettled:
		case folderUnknown:
			if meta.FormatVersion != 0 {
				return recovery.RecordedView{}, false, recovery.ErrCorruptRecoveryMetadata
			}
		case folderUnfinished, folderMounted:
			return recovery.RecordedView{}, false, errMissingIdentity
		}
		return recovery.RecordedView{}, false, nil
	}
	// Either record of a mount is enough: a folder that was one holds nothing without it.
	if !id.Mounted && meta.folderState() != folderMounted {
		return recovery.RecordedView{}, false, nil
	}
	if id.WorkerID != jobID || id.ViewID != viewID || id.RuntimeViewDir == "" || meta.AdapterID != "" && id.AdapterID != meta.AdapterID {
		return recovery.RecordedView{}, false, recovery.ErrCorruptRecoveryMetadata
	}
	connections, err := load(id.RuntimeViewDir)
	if err != nil {
		return recovery.RecordedView{}, false, err
	}
	if len(connections) != 0 || len(id.Connections) != 0 {
		layout, err := layoutFromJobMeta(meta)
		if err != nil {
			return recovery.RecordedView{}, false, err
		}
		targets, err := branchTargetDirs(root, grantsForSources(layout.Roots))
		if err != nil {
			return recovery.RecordedView{}, false, err
		}
		for _, rec := range slices.Concat(connections, id.Connections) {
			if !matchesView(targets, rec, viewID, id.AdapterID) {
				return recovery.RecordedView{}, false, recovery.ErrCorruptRecoveryMetadata
			}
		}
	}
	return recovery.RecordedView{
		WorkerID: jobID, ViewID: viewID, TaskID: jobID,
		AdapterID: id.AdapterID, Mounted: true, BackingDir: id.BackingDir, RuntimeViewDir: id.RuntimeViewDir,
		MountPaths: id.MountPaths, Connections: connections,
	}, true, nil
}

func (m *Manager) recoveryCoordinator() *recovery.Coordinator {
	if m.recovery != nil {
		return m.recovery
	}
	if services, err := m.layered(); err == nil && services != nil {
		return services.recovery
	}
	return nil
}

var errNoWorkerJournal = errors.New("worker journal absent")

func (m *Manager) recoveryCoordinatorForJob(jobID string) (*recovery.Coordinator, recovery.WorkerLifecycleJournal, error) {
	var empty recovery.WorkerLifecycleJournal
	if m.recovery != nil {
		journal, err := m.recovery.LoadWorkerJournal(jobID)
		if !errors.Is(err, os.ErrNotExist) {
			return m.recovery, journal, err
		}
	}
	services, err := m.layered()
	if err != nil {
		return nil, empty, err
	}
	if services == nil || services.recovery == nil {
		return nil, empty, errors.New("worker recovery coordinator unavailable")
	}
	if services.recovery != m.recovery {
		journal, err := services.recovery.LoadWorkerJournal(jobID)
		if !errors.Is(err, os.ErrNotExist) {
			return services.recovery, journal, err
		}
	}
	return services.recovery, empty, errNoWorkerJournal
}

// RecoverWorkerViews settles earlier runtimes before workers start. The programs
// of every folder are ended first, so that no later failure leaves one running.
// A connection with an unknown target can hold every earlier worker.
func (m *Manager) RecoverWorkerViews(ctx context.Context) ([]recovery.WorkerRuntimeReport, error) {
	trees, treesErr := ListJobTrees(ctx, m.placement.branchRoot)
	for _, tree := range trees {
		heldBranches.Delete(filepath.Clean(tree.Root))
	}
	left := m.endLeftPrograms(ctx, trees)
	holdUnrecovered(trees, left, m.recoverHeldBranch)
	reports, err := m.connections.start(ctx, m, false)
	reports = slices.DeleteFunc(reports, func(report recovery.WorkerRuntimeReport) bool {
		return slices.ContainsFunc(left, func(held recovery.WorkerRuntimeReport) bool { return held.WorkerID == report.WorkerID })
	})
	holdUnrecovered(trees, reports, m.recoverHeldBranch)
	return append(left, reports...), errors.Join(treesErr, err)
}

// endLeftPrograms ends what an earlier engine left running in each worker's folder,
// and reports every worker whose copied folder a program may still write into. A
// worker with a mounted view is held by the recovery of that view, which asks again.
func (m *Manager) endLeftPrograms(ctx context.Context, trees []JobTree) []recovery.WorkerRuntimeReport {
	coord := m.recoveryCoordinator() //nolint:contextcheck // The shared private Git store opens once for the engine, not for this call.
	var held []recovery.WorkerRuntimeReport
	for _, tree := range trees {
		if coord != nil {
			if err := coord.EndWorkerPrograms(ctx, tree.JobID); err != nil {
				slog.WarnContext(ctx, "end the programs of a mounted worker view", "job_id", tree.JobID, "err", err)
			}
		}
		if err := endBranchWriters(ctx, tree.Root); err != nil {
			report := recovery.WorkerRuntimeReport{
				WorkerID: tree.JobID, Disposition: recovery.RuntimeUnresolved, Reason: recovery.ReasonUnresolvedSettlement, Err: err,
			}
			logWorkerRecovery(ctx, report)
			held = append(held, report)
		}
	}
	return held
}

type startupCheck struct {
	folderCheck
	reports []recovery.WorkerRuntimeReport
}

func (c *startupConnections) start(ctx context.Context, m *Manager, retry bool) ([]recovery.WorkerRuntimeReport, error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, context.Canceled
	}
	call := c.loading
	if call == nil {
		if retry && !c.failed {
			c.mu.Unlock()
			return nil, nil
		}
		life, stop := context.WithCancel(context.WithoutCancel(ctx))
		call = &startupCheck{folderCheck: folderCheck{done: make(chan struct{}), stop: stop}}
		c.loading = call
		// Block new checks before waiting for users of the old inventory.
		var active []*folderCheck
		for _, check := range c.checks {
			active = append(active, check)
		}
		go c.load(life, m, call, active)
	}
	c.mu.Unlock()
	if err := call.wait(ctx); err != nil {
		return nil, err
	}
	return slices.Clone(call.reports), nil
}

func (c *startupConnections) load(ctx context.Context, m *Manager, call *startupCheck, active []*folderCheck) {
	defer func() {
		c.mu.Lock()
		call.stop()
		c.failed, c.loading = call.err != nil, nil
		close(call.done)
		c.mu.Unlock()
	}()
	for _, check := range active {
		<-check.done
	}
	if call.err = ctx.Err(); call.err == nil {
		call.reports, call.err = c.recoverViews(ctx, m)
		if ctx.Err() != nil {
			call.err = ctx.Err()
		}
	}
}

func (c *startupConnections) recoverViews(ctx context.Context, m *Manager) ([]recovery.WorkerRuntimeReport, error) {
	coord := m.recoveryCoordinator() //nolint:contextcheck // The shared private Git store opens once for the engine, not for this call.
	if coord == nil {
		return nil, errNoRecoveryCoordinator
	}
	workerIDs, err := coord.ListWorkerIDs()
	if err != nil {
		return nil, err
	}
	discovered, reports, err := c.discover(ctx, m.placement.branchRoot, coord, workerIDs)
	if err != nil {
		return nil, err
	}
	refused := make(map[string]struct{}, len(reports))
	for _, report := range reports {
		refused[report.WorkerID] = struct{}{}
	}
	byWorker := make(map[string]discoveredView, len(discovered))
	for _, found := range discovered {
		byWorker[found.view.WorkerID] = found
	}
	for id := range byWorker {
		workerIDs = append(workerIDs, id)
	}
	slices.Sort(workerIDs)
	for _, workerID := range slices.Compact(workerIDs) {
		if _, skip := refused[workerID]; skip {
			continue
		}
		var report recovery.WorkerRuntimeReport
		if found, ok := byWorker[workerID]; ok {
			report = c.recoverFolder(ctx, m.placement.stateRoot, coord, found)
		} else {
			report = coord.RecoverWorkerRuntime(ctx, workerID)
		}
		logWorkerRecovery(ctx, report)
		reports = append(reports, report)
	}
	return reports, m.offerMaterializedBranchesForRecovery(ctx)
}

func (c *startupConnections) recoverFolder(ctx context.Context, stateRoot string, coord *recovery.Coordinator, found discoveredView) recovery.WorkerRuntimeReport {
	v := found.view
	if v.ViewID != "" {
		if err := coord.AdoptRecordedView(v); err != nil {
			return recovery.WorkerRuntimeReport{
				WorkerID: v.WorkerID, ViewID: v.ViewID, Disposition: recovery.RuntimeRefused,
				Reason: recovery.ReasonInvalidMetadata, Err: err,
			}
		}
	}
	report := coord.RecoverWorkerRuntime(ctx, v.WorkerID)
	if report.Deletable() {
		if found.rebuild {
			if err := markBranchNeedsRebuild(stateRoot, found.root); err != nil {
				report.Disposition, report.Reason, report.Err = recovery.RuntimeUnresolved, recovery.ReasonSalvageFailed, err
				return report
			}
		}
		c.mu.Lock()
		for _, set := range c.index.dirs {
			for rec, state := range set.states {
				if state.holder == found.root {
					set.confirm(rec)
				}
			}
		}
		delete(c.pending, filepath.Clean(found.root))
		c.mu.Unlock()
	}
	return report
}

func logWorkerRecovery(ctx context.Context, report recovery.WorkerRuntimeReport) {
	if report.Deletable() && report.Err == nil {
		slog.InfoContext(ctx, "settled worker view at startup", "worker_id", report.WorkerID, "view_id", report.ViewID,
			"checkpoint_id", report.CheckpointID, "preserved_interrupted_work", report.Interrupted != nil)
		return
	}
	slog.WarnContext(ctx, "worker view recovery retained custody", "worker_id", report.WorkerID, "view_id", report.ViewID,
		"disposition", report.Disposition, "reason", report.Reason, "err", report.Err)
}

// Settlement ends custody of a mount or an interrupted preparation.
func markBranchNeedsRebuild(stateRoot, root string) error {
	dir, err := openBranchMeta(stateRoot, root)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	meta, err := loadHeldMeta(dir)
	if err != nil {
		return err
	}
	switch meta.folderState() {
	case folderUnfinished, folderMounted:
		if err := RefuseMountedBranch(root); err != nil {
			return err
		}
	case folderSettled:
		return nil
	default:
		return ErrBranchRetained
	}
	meta.markSettled()
	return writeHeldMeta(dir, meta, replaceRecord)
}

// RuntimeSettlement keeps a blocking failure distinct from writes lost on settled views.
type RuntimeSettlement struct {
	Err    error
	losses releaseLosses
}

// Report includes write losses once the caller has finished its cleanup.
func (r RuntimeSettlement) Report() error {
	r.losses.finish(&r.Err)
	return r.Err
}

// SettleBranchRuntime proves a worker's runtime is gone before its data may be deleted. A view
// this process serves releases through its adapter; anything else settles by recorded identity.
func (m *Manager) SettleBranchRuntime(ctx context.Context, root string, publish func()) RuntimeSettlement {
	var result RuntimeSettlement
	result.Err = m.settleBranchRuntime(ctx, root, nil, publish, &result.losses)
	return result
}

func (m *Manager) settleBranchRuntime(ctx context.Context, root string, removal *Binding, publish func(), losses *releaseLosses) error {
	jobID := BranchName(root)
	if err := m.CheckFolder(ctx, root); err != nil {
		return err
	}
	if err := endBranchWriters(ctx, root); err != nil {
		return err
	}
	// A previous process's view cannot be published through this manager.
	// After the disk reserve was used only mandatory retention may write.
	materialized := isMaterializedBranch(root)
	if publish != nil && (m.recovery == nil || m.recovery.HasSpaceReserve()) {
		_, live := m.views.recorded(root)
		if live || materialized {
			publish()
		}
	}
	if materialized {
		return m.settleMaterializedRuntime(ctx, root)
	}
	coord := m.recovery
	if coord == nil {
		services, err := m.layered() //nolint:contextcheck // The private Git store opens once for the engine.
		if err != nil {
			return err
		}
		coord = services.recovery
	}
	view, recorded, err := recordedViewForBranch(coord, m.placement.stateRoot, jobID, root, adapter.LoadRecordedConnections)
	needsRebuild := recorded || (removal != nil && removal.preparing != "")
	if errors.Is(err, errMissingIdentity) {
		if removal != nil && removal.preparing != "" {
			// The provision lock and the recorded directory identity tie
			// this unfinished view to the preparation being discarded.
			err = nil
		} else if meta, mErr := ReadBranchMeta(m.placement.stateRoot, root); mErr == nil {
			if released, relErr := releasedWithoutRebuildMarker(coord, jobID, meta); relErr == nil && released {
				err = nil
				needsRebuild = true
			}
		}
	}
	if err != nil {
		return &recovery.RuntimeBlockedError{Report: recovery.WorkerRuntimeReport{
			WorkerID: jobID, Disposition: recovery.RuntimeRefused, Reason: recovery.ReasonInvalidMetadata, Err: err,
		}}
	}
	if recorded {
		if err := coord.AdoptRecordedView(view); err != nil {
			return &recovery.RuntimeBlockedError{Report: recovery.WorkerRuntimeReport{
				WorkerID: jobID, ViewID: view.ViewID, Disposition: recovery.RuntimeRefused, Reason: recovery.ReasonInvalidMetadata, Err: err,
			}}
		}
	}
	if removal != nil {
		if err := m.releaseBranchRuntime(ctx, removal, root, jobID, losses); err != nil {
			return err
		}
	} else if err := m.views.releaseJournaled(ctx, coord, jobID, root, losses); err != nil {
		return err
	}
	report := coord.RecoverWorkerRuntime(ctx, jobID)
	if !report.Deletable() {
		return &recovery.RuntimeBlockedError{Report: report}
	}
	if needsRebuild {
		return markBranchNeedsRebuild(m.placement.stateRoot, root)
	}
	return nil
}

// RebuildRecoveredBranch brings a branch back on whichever adapter selection now chooses: from its
// working storage while a mount can reopen it, otherwise from its worker's last published
// checkpoint. It reports false when neither could apply, so the caller's other rebuild source still
// gets its turn.
func (m *Manager) RebuildRecoveredBranch(ctx context.Context, root string) (bool, error) {
	release, present, err := m.holdRebuild(ctx, root)
	if err != nil {
		return false, err
	}
	defer release()
	if present {
		return true, nil
	}
	return m.rebuildRecoveredBranch(ctx, root)
}

// holdRebuild lets one caller at a time rebuild a branch, from reading its records until its new view
// is in use. It reports a tree that somebody else rebuilt while this caller waited.
func (m *Manager) holdRebuild(ctx context.Context, root string) (func(), bool, error) {
	release, err := m.rebuilds.Acquire(ctx, filepath.Clean(root))
	if err != nil {
		return nil, false, err
	}
	present, err := BranchTreePresent(root)
	if err != nil {
		release()
		return nil, false, err
	}
	return release, present, nil
}

func (m *Manager) rebuildRecoveredBranch(ctx context.Context, root string) (bool, error) {
	jobID := BranchName(root)
	coord, journal, err := m.recoveryCoordinatorForJob(jobID) //nolint:contextcheck // The shared private Git store opens once for the engine, not for this call.
	if errors.Is(err, errNoWorkerJournal) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	onlyWorkingStorage := journal.LastPublishedCheckpointID == ""
	if onlyWorkingStorage && !coord.ResumesWorkingStorage(journal) {
		return false, nil
	}
	project, err := openBranchProject(m.placement.stateRoot, root, false)
	if err != nil {
		return false, err
	}
	defer func() { _ = project.Close() }()
	meta, err := readProjectMeta(project, filepath.Base(root))
	if err != nil {
		return false, err
	}
	layout, err := layoutFromJobMeta(meta)
	if err != nil {
		return false, err
	}
	grants := grantsForSources(layout.Roots)
	decision, err := m.placement.placedBranchClonability(ctx, root, layout.Roots)
	if err != nil {
		return false, err
	}
	var overrun *adapter.BudgetOverrunError
	for {
		choice, err := m.placement.chooseWorkspaceAdapter(ctx, root, grants, journal.ProjectID, decision, overrun, meta.PreparationKind == adapter.PreparationMounted && overrun == nil)
		if err != nil {
			return false, err
		}
		if onlyWorkingStorage && choice.Facts.PreparationKind != adapter.PreparationMounted {
			return false, nil
		}
		viewID := fmt.Sprintf("%s-%s", jobID, uuid.NewString()[:8])
		runtimeDir := workerRuntimeDir(m.placement.branchRoot, root)
		req := adapter.PrepareRequest{
			ViewID: viewID, RuntimeDir: runtimeDir,
			PristineDir: enginepaths.PristineTreeForBranchRoot(root), StatManifestPath: enginepaths.StatManifestForBranchRoot(root),
			CopyBudget: choice.CopyBudget, SelectionFacts: choice.Selection, CloneFile: m.placement.filesystem.CloneFile,
			HiddenPaths: m.placement.hiddenEnginePaths(),
			HiddenNames: m.placement.hiddenEngineNames(),
		}
		// A copy derives its cache from the tree and releases it with the
		// runtime. Only a mount needs working storage outside the view.
		if choice.Facts.PreparationKind == adapter.PreparationMounted {
			req.BackingDir = recoveredBacking(runtimeDir, viewID)
		}
		result, _, err := m.RebuildWorkerWorkspaceFromCheckpoint(ctx, root, coord, choice, recovery.RecoverRequest{
			WorkerID: jobID, ExpectedTaskID: journal.TaskID, ExpectedProjectID: journal.ProjectID, NewViewID: viewID,
			PrepareReq: req,
		})
		if errors.As(err, &overrun) && choice.CopyBudget != nil {
			continue
		}
		if errors.Is(err, recovery.ErrNoValidCheckpoint) {
			slog.WarnContext(ctx, "worker branch not rebuilt from its checkpoint", "job_id", jobID, "checkpoint_id", journal.LastPublishedCheckpointID, "err", err)
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if result == nil || result.PreparedView == nil {
			return true, nil
		}
		if choice.Facts.PreparationKind == adapter.PreparationMounted {
			if err := m.adoptRecoveredMountedView(ctx, root, jobID, journal.ProjectID, result.ParentCheckpointIDs, choice.Adapter, result.PreparedView); err != nil {
				return false, err
			}
		} else if err := m.adoptRecoveredMaterializedView(ctx, root, jobID, journal.ProjectID, result.ParentCheckpointIDs, choice.Adapter, result.PreparedView); err != nil {
			return false, err
		}
		parkIdleView(result.PreparedView)
		return true, nil
	}
}
