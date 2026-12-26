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
	view recovery.RecordedView
	root string
}

var errMissingIdentity = errors.New("worker view identity is unavailable")

// discoverRecordedViews reads durable job metadata and adapter connection records. Every
// result names one recorded identity; nothing is inferred from mount paths or the kernel.
func discoverRecordedViews(ctx context.Context, branchRoot string, coord *recovery.Coordinator) ([]discoveredView, []recovery.WorkerRuntimeReport, error) {
	trees, err := ListJobTrees(ctx, branchRoot)
	if err != nil {
		return nil, nil, err
	}
	var views []discoveredView
	var refused []recovery.WorkerRuntimeReport
	seen := make(map[string]struct{})
	missing := make(map[string]JobTree)
	for _, tree := range trees {
		view, ok, err := recordedViewForBranch(coord, tree.JobID, tree.Root)
		if errors.Is(err, errMissingIdentity) {
			missing[tree.JobID] = tree
			continue
		}
		if err != nil {
			refused = append(refused, recovery.WorkerRuntimeReport{
				WorkerID: tree.JobID, Disposition: recovery.RuntimeRefused, Reason: recovery.ReasonInvalidMetadata, Err: err,
			})
			seen[tree.JobID] = struct{}{}
			continue
		}
		if ok {
			views = append(views, discoveredView{view: view, root: tree.Root})
			seen[view.ViewID] = struct{}{}
		}
	}
	orphans, orphanRefused, err := discoverOrphanConnections(branchRoot, seen)
	if err != nil {
		return nil, nil, err
	}
	// Only the initial claim uses the job ID as its view ID. A rebuild
	// without its saved identity cannot be assigned by directory name.
	for _, orphan := range orphans {
		view := orphan.view
		tree, ok := missing[view.ViewID]
		if ok && servesInitialBranch(tree, view) {
			orphan.root = tree.Root
			orphan.view.WorkerID, orphan.view.TaskID = tree.JobID, tree.JobID
			views = append(views, orphan)
			delete(missing, tree.JobID)
			continue
		}
		orphanRefused = append(orphanRefused, recovery.WorkerRuntimeReport{
			ViewID: view.ViewID, Disposition: recovery.RuntimeRefused, Reason: recovery.ReasonInvalidMetadata, Err: errMissingIdentity,
		})
	}
	for id, tree := range missing {
		meta, err := LoadJobMeta(enginepaths.MetaDirForBranchRoot(tree.Root))
		if err == nil && meta.folderState() == folderUnfinished && tree.Present && len(orphanRefused) == 0 {
			// Startup precedes new claims. Discovery completed without
			// a serving connection. Check the worker journal as well.
			views = append(views, discoveredView{root: tree.Root, view: recovery.RecordedView{WorkerID: id}})
			continue
		}
		refused = append(refused, missingViewReport(id))
	}
	return views, append(refused, orphanRefused...), nil
}

func missingViewReport(id string) recovery.WorkerRuntimeReport {
	return recovery.WorkerRuntimeReport{
		WorkerID: id, Disposition: recovery.RuntimeRefused, Reason: recovery.ReasonInvalidMetadata, Err: errMissingIdentity,
	}
}

func servesInitialBranch(tree JobTree, view recovery.RecordedView) bool {
	meta, err := LoadJobMeta(enginepaths.MetaDirForBranchRoot(tree.Root))
	if err != nil || meta.ViewID != "" && meta.ViewID != tree.JobID || meta.AdapterID != "" && meta.AdapterID != view.AdapterID {
		return false
	}
	layout, err := layoutFromJobMeta(meta)
	if err != nil {
		return false
	}
	dirs, err := branchTargetDirs(tree.Root, grantsForSources(layout.Roots))
	if err != nil {
		return false
	}
	for _, connection := range view.Connections {
		if connection.ViewID != tree.JobID || connection.AdapterID != view.AdapterID || dirs[connection.RootID] != connection.MountPath {
			return false
		}
	}
	return true
}

// A directory identifies a view. Only a matching claim can name its worker.
func discoverOrphanConnections(branchRoot string, seen map[string]struct{}) ([]discoveredView, []recovery.WorkerRuntimeReport, error) {
	runtimeBase := filepath.Join(branchRoot, adapterRuntimeDirName)
	projects, err := os.ReadDir(runtimeBase)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	var views []discoveredView
	var refused []recovery.WorkerRuntimeReport
	for _, project := range projects {
		if !project.IsDir() {
			continue
		}
		entries, err := os.ReadDir(filepath.Join(runtimeBase, project.Name()))
		if err != nil {
			return nil, nil, err
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			if _, known := seen[entry.Name()]; known {
				continue
			}
			runtimeViewDir := filepath.Join(runtimeBase, project.Name(), entry.Name())
			connections, err := adapter.LoadRecordedConnections(runtimeViewDir)
			if err != nil {
				refused = append(refused, recovery.WorkerRuntimeReport{
					ViewID: entry.Name(), Disposition: recovery.RuntimeRefused, Reason: recovery.ReasonInvalidMetadata, Err: err,
				})
				continue
			}
			if len(connections) == 0 {
				continue
			}
			views = append(views, discoveredView{view: recovery.RecordedView{
				ViewID: entry.Name(), ProjectID: project.Name(),
				AdapterID: connections[0].AdapterID, Mounted: true, RuntimeViewDir: runtimeViewDir,
				MountPaths: connectionMountPaths(connections), Connections: connections,
			}})
		}
	}
	return views, refused, nil
}

func connectionMountPaths(connections []adapter.RecordedConnection) []string {
	paths := make([]string, 0, len(connections))
	for _, connection := range connections {
		paths = append(paths, connection.MountPath)
	}
	return paths
}

// The adapter records the serving directory before a worker can use the
// view. Its project may differ from the active root of an older branch.
func recordedViewForBranch(coord *recovery.Coordinator, jobID, root string) (recovery.RecordedView, bool, error) {
	meta, err := LoadJobMeta(enginepaths.MetaDirForBranchRoot(root))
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
		case folderUnknown:
			if meta.FormatVersion != 0 {
				return recovery.RecordedView{}, false, recovery.ErrCorruptRecoveryMetadata
			}
		case folderUnfinished, folderMounted:
			return recovery.RecordedView{}, false, errMissingIdentity
		}
		return recovery.RecordedView{}, false, nil
	}
	if !id.Mounted {
		return recovery.RecordedView{}, false, nil
	}
	if id.WorkerID != jobID || id.ViewID != viewID || id.RuntimeViewDir == "" || meta.AdapterID != "" && id.AdapterID != meta.AdapterID {
		return recovery.RecordedView{}, false, recovery.ErrCorruptRecoveryMetadata
	}
	connections, err := adapter.LoadRecordedConnections(id.RuntimeViewDir)
	if err != nil {
		return recovery.RecordedView{}, false, err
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

// RecoverWorkerViews runs once at engine startup, before any worker can run: it settles every
// recorded mount and writer left by an earlier process, preserves interrupted work and marks
// each lost mounted tree for rebuild. One stuck worker never blocks the others or the engine.
func (m *Manager) RecoverWorkerViews(ctx context.Context) ([]recovery.WorkerRuntimeReport, error) {
	coord := m.recoveryCoordinator() //nolint:contextcheck // The shared private Git store opens once for the engine, not for this call.
	if coord == nil {
		return nil, nil
	}
	discovered, reports, err := discoverRecordedViews(ctx, m.branchRoot, coord)
	if err != nil {
		return nil, err
	}
	refused := make(map[string]struct{}, len(reports))
	for _, report := range reports {
		refused[report.WorkerID] = struct{}{}
	}
	roots := make(map[string]string, len(discovered))
	for _, found := range discovered {
		if found.view.ViewID == "" {
			roots[found.view.WorkerID] = found.root
			continue
		}
		if err := coord.AdoptRecordedView(found.view); err != nil {
			reports = append(reports, recovery.WorkerRuntimeReport{
				WorkerID: found.view.WorkerID, ViewID: found.view.ViewID, Disposition: recovery.RuntimeRefused,
				Reason: recovery.ReasonInvalidMetadata, Err: err,
			})
			refused[found.view.WorkerID] = struct{}{}
			continue
		}
		if found.root != "" {
			roots[found.view.WorkerID] = found.root
		}
	}
	workerIDs, err := coord.ListWorkerIDs()
	if err != nil {
		return reports, err
	}
	for id := range roots {
		workerIDs = append(workerIDs, id)
	}
	slices.Sort(workerIDs)
	for _, workerID := range slices.Compact(workerIDs) {
		if _, skip := refused[workerID]; skip {
			continue
		}
		report := coord.RecoverWorkerRuntime(ctx, workerID)
		if report.Deletable() {
			if root, ok := roots[workerID]; ok {
				if err := markBranchNeedsRebuild(root); err != nil {
					report.Disposition, report.Reason, report.Err = recovery.RuntimeUnresolved, recovery.ReasonSalvageFailed, err
				}
			}
		}
		logWorkerRecovery(ctx, report)
		reports = append(reports, report)
	}
	return reports, m.offerMaterializedBranchesForRecovery(ctx)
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

// markBranchNeedsRebuild records that a mounted tree's content left with its mount.
func markBranchNeedsRebuild(root string) error {
	metaDir := enginepaths.MetaDirForBranchRoot(root)
	meta, err := LoadJobMeta(metaDir)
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
	return WriteJobMeta(metaDir, meta)
}

// SettleBranchRuntime proves a worker's runtime is gone before its data may be deleted. A view
// this process serves releases through its adapter; anything else settles by recorded identity.
func (m *Manager) SettleBranchRuntime(ctx context.Context, jobID, root string) error {
	return m.settleBranchRuntime(ctx, jobID, root, nil)
}

func (m *Manager) settleBranchRuntime(ctx context.Context, jobID, root string, removal *Binding) error {
	if isMaterializedBranch(root) {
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
	view, recorded, err := recordedViewForBranch(coord, jobID, root)
	if errors.Is(err, errMissingIdentity) && removal != nil && removal.preparing {
		// The creating call still holds the provision lock. Its claim
		// coordinator owns any failed adapter cleanup.
		err = nil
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
		if err := m.releaseBranchRuntime(ctx, removal, root, jobID); err != nil {
			return err
		}
	} else if err := m.releaseLiveJournaledViews(ctx, coord, jobID, root); err != nil {
		return err
	}
	report := coord.RecoverWorkerRuntime(ctx, jobID)
	if !report.Deletable() {
		return &recovery.RuntimeBlockedError{Report: report}
	}
	if recorded || removal != nil && removal.preparing {
		return markBranchNeedsRebuild(root)
	}
	return nil
}

func (m *Manager) releaseLiveJournaledViews(ctx context.Context, coord *recovery.Coordinator, jobID, root string) error {
	if _, err := coord.LoadWorkerJournal(jobID); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return &recovery.RuntimeBlockedError{Report: recovery.WorkerRuntimeReport{
			WorkerID: jobID, Disposition: recovery.RuntimeRefused, Reason: recovery.ReasonInvalidMetadata, Err: err,
		}}
	}
	key := filepath.Clean(root)
	m.viewsMu.Lock()
	state, live := m.views[key]
	m.viewsMu.Unlock()
	if !live || state.selection.Adapter == nil {
		return nil
	}
	for _, view := range state.views {
		if view == nil {
			continue
		}
		if _, err := coord.CancelAndRelease(ctx, recovery.CancelReleaseRequest{
			WorkerID: jobID, ViewID: view.ViewID, View: view, Adapter: state.selection.Adapter,
		}); err != nil {
			return err
		}
	}
	m.forgetBranchViews(key)
	forgetSettledBranchClaim(key)
	return nil
}

// RebuildRecoveredBranch reconstructs a branch from its worker's last published checkpoint on
// whichever adapter selection now chooses. It reports false when no checkpoint could apply, so
// the caller's other rebuild source still gets its turn.
func (m *Manager) RebuildRecoveredBranch(ctx context.Context, root, jobID string) (bool, error) {
	coord, journal, err := m.recoveryCoordinatorForJob(jobID) //nolint:contextcheck // The shared private Git store opens once for the engine, not for this call.
	if errors.Is(err, errNoWorkerJournal) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if journal.LastPublishedCheckpointID == "" {
		return false, nil
	}
	meta, err := LoadJobMeta(enginepaths.MetaDirForBranchRoot(root))
	if err != nil {
		return false, err
	}
	layout, err := layoutFromJobMeta(meta)
	if err != nil {
		return false, err
	}
	grants := grantsForSources(layout.Roots)
	decision, err := m.placedBranchClonability(ctx, root, layout.Roots)
	if err != nil {
		return false, err
	}
	var overrun *adapter.BudgetOverrunError
	for {
		choice, err := m.chooseWorkspaceAdapter(ctx, root, grants, journal.ProjectID, decision, overrun, meta.PreparationKind == adapter.PreparationMounted && overrun == nil)
		if err != nil {
			return false, err
		}
		viewID := fmt.Sprintf("%s-%s", jobID, uuid.NewString()[:8])
		runtimeDir := workerRuntimeDir(m.branchRoot, root)
		req := adapter.PrepareRequest{
			ViewID: viewID, RuntimeDir: runtimeDir, BackingDir: filepath.Join(runtimeDir, viewID+".backing"),
			PristineDir: enginepaths.PristineTreeForBranchRoot(root), StatManifestPath: enginepaths.StatManifestForBranchRoot(root),
			CopyBudget: choice.CopyBudget, SelectionFacts: choice.Selection, CloneFile: m.filesystem.CloneFile,
			HiddenPaths: m.hiddenEnginePaths(),
			HiddenNames: m.hiddenEngineNames(),
		}
		result, _, err := m.RebuildWorkerWorkspaceFromCheckpoint(ctx, root, coord, recovery.RecoverRequest{
			WorkerID: jobID, ExpectedTaskID: journal.TaskID, ExpectedProjectID: journal.ProjectID, NewViewID: viewID,
			Adapter: choice.Adapter, PrepareReq: req,
		})
		if errors.As(err, &overrun) && choice.CopyBudget != nil {
			continue
		}
		if err != nil {
			return false, err
		}
		if result == nil || result.PreparedView == nil {
			return true, nil
		}
		m.recordBranchViews(root, choice, result.PreparedView)
		if err := markSnapshotCompleteWithClaim(root, choice, result.PreparedView, nil, nil); err != nil {
			return false, err
		}
		if journal.LastPublishedCheckpointID != "" {
			if err := recordBranchCheckpoint(root, coord.CheckpointStore(), journal.LastPublishedCheckpointID); err != nil {
				return false, err
			}
		}
		if choice.Facts.PreparationKind == adapter.PreparationMounted {
			if err := m.adoptRecoveredMountedView(ctx, root, jobID, journal.ProjectID, choice.Adapter, result.PreparedView); err != nil {
				return false, err
			}
		} else if err := m.adoptRecoveredMaterializedView(ctx, root, jobID, journal.ProjectID, choice.Adapter, result.PreparedView); err != nil {
			return false, err
		}
		parkIdleView(result.PreparedView)
		return true, nil
	}
}
