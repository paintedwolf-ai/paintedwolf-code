package workspace

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"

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

// discoverRecordedViews reads durable job metadata and adapter connection records. Every
// result names one recorded identity; nothing is inferred from mount paths or the kernel.
func discoverRecordedViews(ctx context.Context, branchRoot string) ([]discoveredView, []recovery.WorkerRuntimeReport, error) {
	trees, err := ListJobTrees(ctx, branchRoot)
	if err != nil {
		return nil, nil, err
	}
	var views []discoveredView
	var refused []recovery.WorkerRuntimeReport
	seen := make(map[string]struct{})
	for _, tree := range trees {
		view, ok, err := recordedViewForBranch(branchRoot, tree.JobID, tree.Root)
		if err != nil {
			refused = append(refused, recovery.RefusedReport(tree.JobID, "", err))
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
	return append(views, orphans...), append(refused, orphanRefused...), nil
}

// discoverOrphanConnections finds mounts recorded before their job metadata completed. The view
// id doubles as the worker id, as the claim path assigns it.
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
				refused = append(refused, recovery.RefusedReport(entry.Name(), "", err))
				continue
			}
			if len(connections) == 0 {
				continue
			}
			views = append(views, discoveredView{view: recovery.RecordedView{
				WorkerID: entry.Name(), ViewID: entry.Name(), TaskID: entry.Name(), ProjectID: project.Name(),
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

// brokenRecordOfNothing reports a record that can never be read again beside neither a tree nor a mounted
// view's files. Such a branch goes like one without a record: what recovery holds for its worker has
// records of its own. A read that only failed this time, or any file left, keeps the branch.
func brokenRecordOfNothing(branchRoot, root string, readErr error) (bool, error) {
	if !errors.Is(readErr, recovery.ErrCorruptRecoveryMetadata) {
		return false, nil
	}
	projectKey, name := branchIdentity(root)
	for _, place := range []string{root, filepath.Join(branchRoot, adapterRuntimeDirName, projectKey, name)} {
		_, err := os.Lstat(place)
		if err == nil {
			return false, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
	}
	return true, nil
}

// recordedViewForBranch reads a branch's mounted view from its job metadata, and reports whether the
// view is still held: a released one stays on record until the branch is rebuilt, and must not be
// settled again. Materialized trees need no settlement: nothing but their own tree holds their state.
func recordedViewForBranch(branchRoot, jobID, root string) (recovery.RecordedView, bool, error) {
	meta, err := LoadJobMeta(enginepaths.MetaDirForBranchRoot(root))
	if errors.Is(err, os.ErrNotExist) {
		return recovery.RecordedView{}, false, nil
	}
	if err != nil {
		if empty, placeErr := brokenRecordOfNothing(branchRoot, root, err); placeErr != nil || empty {
			return recovery.RecordedView{}, false, placeErr
		}
		return recovery.RecordedView{}, false, err
	}
	if meta.PreparationKind != adapter.PreparationMounted || strings.TrimSpace(meta.ViewID) == "" {
		return recovery.RecordedView{}, false, nil
	}
	projectKey := filepath.Base(filepath.Dir(root))
	runtimeViewDir := filepath.Join(branchRoot, adapterRuntimeDirName, projectKey, meta.ViewID)
	connections, err := adapter.LoadRecordedConnections(runtimeViewDir)
	if err != nil {
		return recovery.RecordedView{}, false, err
	}
	backing := ""
	if journal := strings.TrimSpace(meta.JournalPath); journal != "" {
		backing = filepath.Dir(journal)
	}
	mountPaths := []string{root}
	if len(connections) > 0 {
		mountPaths = connectionMountPaths(connections)
	}
	return recovery.RecordedView{
		WorkerID: jobID, ViewID: meta.ViewID, TaskID: jobID, ProjectID: projectKey,
		AdapterID: meta.AdapterID, Mounted: true, BackingDir: backing, RuntimeViewDir: runtimeViewDir,
		MountPaths: mountPaths, Connections: connections,
	}, meta.SnapshotComplete, nil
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

func (m *Manager) recoveryCoordinatorForJob(jobID string) (*recovery.Coordinator, recovery.WorkerLifecycleJournal, error) {
	coord := m.recoveryCoordinator()
	if coord == nil {
		return nil, recovery.WorkerLifecycleJournal{}, os.ErrNotExist
	}
	journal, err := coord.LoadWorkerJournal(jobID)
	if errors.Is(err, os.ErrNotExist) && m.recovery != nil {
		if services, sErr := m.layered(); sErr == nil && services != nil && services.recovery != nil && services.recovery != coord {
			if j2, err2 := services.recovery.LoadWorkerJournal(jobID); err2 == nil {
				return services.recovery, j2, nil
			}
		}
	}
	return coord, journal, err
}

// RecoverWorkerViews runs once at engine startup, before any worker can run: it settles every
// recorded mount and writer left by an earlier process, preserves interrupted work and marks
// each lost mounted tree for rebuild. One stuck worker never blocks the others or the engine.
func (m *Manager) RecoverWorkerViews(ctx context.Context) ([]recovery.WorkerRuntimeReport, error) {
	coord := m.recoveryCoordinator() //nolint:contextcheck // The shared private Git store opens once for the engine, not for this call.
	if coord == nil {
		return nil, nil
	}
	discovered, reports, err := discoverRecordedViews(ctx, m.branchRoot)
	if err != nil {
		return nil, err
	}
	refused := make(map[string]struct{}, len(reports))
	for _, report := range reports {
		refused[report.WorkerID] = struct{}{}
	}
	roots := make(map[string]string, len(discovered))
	released := make(map[string]bool, len(discovered))
	for _, found := range discovered {
		gone, err := adoptUnlessReleased(coord, found.view)
		if err != nil {
			reports = append(reports, recovery.RefusedReport(found.view.WorkerID, found.view.ViewID, err))
			refused[found.view.WorkerID] = struct{}{}
			continue
		}
		released[found.view.WorkerID] = gone
		if found.root != "" {
			roots[found.view.WorkerID] = found.root
		}
	}
	workerIDs, err := coord.ListWorkerIDs()
	if err != nil {
		return reports, err
	}
	for _, workerID := range workerIDs {
		if _, skip := refused[workerID]; skip {
			continue
		}
		report := coord.RecoverWorkerRuntime(ctx, workerID)
		report.HadRuntime = report.HadRuntime || released[workerID]
		if report.Deletable() && report.HadRuntime {
			if root, ok := roots[workerID]; ok {
				if err := markBranchNeedsRebuild(root); err != nil {
					report.Disposition, report.Reason, report.Err = recovery.RuntimeUnresolved, recovery.ReasonSalvageFailed, err
				}
			}
		}
		if report.Interrupted != nil {
			if err := m.workMoved(ctx, workerID, report.Interrupted); err != nil {
				slog.WarnContext(ctx, "work of a lost view was moved, but the results do not say so yet", "worker_id", workerID, "err", err)
			}
		}
		logWorkerRecovery(ctx, report)
		reports = append(reports, report)
	}
	return reports, m.offerMaterializedBranchesForRecovery(ctx)
}

// adoptUnlessReleased hands recovery a view that may still be there, and reports one whose release is on
// record. The branch's own record does not say that its view was released.
func adoptUnlessReleased(coord *recovery.Coordinator, view recovery.RecordedView) (released bool, err error) {
	if released, err = coord.ViewReleased(view.WorkerID, view.ViewID); released || err != nil {
		return released, err
	}
	return false, coord.AdoptRecordedView(view)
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
	if !meta.SnapshotComplete {
		return nil
	}
	meta.SnapshotComplete = false
	return WriteJobMeta(metaDir, meta)
}

// EndBranchWriters stops the recorded writers of a branch's view and leaves the view held.
func (m *Manager) EndBranchWriters(ctx context.Context, root string) error {
	if m.recovery == nil || isMaterializedBranch(root) {
		return nil
	}
	owner := jobIDForBranch(root)
	// A damaged record does not keep the programs of the others running.
	idents, damaged := m.recovery.ListMountIdentities(owner)
	for _, ident := range idents {
		if err := m.recovery.SettleRecordedWriters(ctx, owner, ident.ViewID); err != nil {
			return err
		}
	}
	return damaged
}

// SettleBranchRuntime proves a worker's runtime is gone before its data may be deleted. A view
// this engine still serves is released through its adapter; one an earlier engine left is settled
// from its recorded identity. A materialized branch holds its state in the tree alone, so its
// claim is simply dropped.
//
// It returns the record of work no checkpoint holds, which it moved to the recovery folder. Its
// records are filed under the branch, because a lane outlives the job in it.
func (m *Manager) SettleBranchRuntime(ctx context.Context, root string) (*recovery.InterruptedWorkingRecord, error) {
	if m.recovery == nil {
		return nil, nil
	}
	if isMaterializedBranch(root) {
		return nil, m.settleMaterializedRuntime(ctx, root)
	}
	owner := jobIDForBranch(root)
	view, held, err := recordedViewForBranch(m.branchRoot, owner, root)
	if err != nil {
		return nil, &recovery.RuntimeBlockedError{Report: recovery.RefusedReport(owner, "", err)}
	}
	if held {
		if _, err := adoptUnlessReleased(m.recovery, view); err != nil {
			return nil, &recovery.RuntimeBlockedError{Report: recovery.RefusedReport(owner, view.ViewID, err)}
		}
	}
	if err := m.releaseLiveJournaledViews(ctx, owner, root); err != nil {
		return nil, err
	}
	report := m.recovery.RecoverWorkerRuntime(ctx, owner)
	if !report.Deletable() {
		return nil, &recovery.RuntimeBlockedError{Report: report}
	}
	if held {
		// The content left with the view, so whoever uses the branch next rebuilds it.
		err := markBranchNeedsRebuild(root)
		if errors.Is(err, syscall.ENOSPC) && m.ReleaseSpaceReserve() {
			err = markBranchNeedsRebuild(root)
		}
		if err != nil {
			return nil, err
		}
	}
	interrupted := report.Interrupted
	if interrupted == nil && view.ViewID != "" {
		// An engine that started after the view was lost moved its work there already.
		if interrupted, err = m.recovery.InterruptedRecordOfView(owner, view.ViewID); err != nil {
			return nil, err
		}
	}
	if interrupted == nil {
		return nil, nil
	}
	return interrupted, m.workMoved(ctx, owner, interrupted)
}

func (m *Manager) releaseLiveJournaledViews(ctx context.Context, jobID, root string) error {
	if _, err := m.recovery.LoadWorkerJournal(jobID); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return &recovery.RuntimeBlockedError{Report: recovery.RefusedReport(jobID, "", err)}
	}
	state, live := m.views.of(root)
	if !live || state.selection.Adapter == nil {
		return nil
	}
	for _, view := range state.views {
		if view == nil {
			continue
		}
		if _, err := m.recovery.CancelAndRelease(ctx, recovery.CancelReleaseRequest{
			WorkerID: jobID, ViewID: view.ViewID, View: view, Adapter: state.selection.Adapter,
		}); err != nil {
			return err
		}
	}
	m.views.forget(root)
	m.claims.forgetSettled(root)
	return nil
}

// RebuildRecoveredBranch reconstructs a branch from its worker's last published checkpoint on
// whichever adapter selection now chooses. It reports false when no checkpoint could apply, so
// the caller's other rebuild source still gets its turn.
func (m *Manager) RebuildRecoveredBranch(ctx context.Context, root string) (bool, error) {
	jobID := jobIDForBranch(root)
	coord, journal, err := m.recoveryCoordinatorForJob(jobID) //nolint:contextcheck // The shared private Git store opens once for the engine, not for this call.
	if errors.Is(err, os.ErrNotExist) || coord == nil {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if journal.LastPublishedCheckpointID == "" {
		return false, nil
	}
	meta, err := LoadJobMeta(enginepaths.MetaDirForBranchRoot(root))
	if errors.Is(err, os.ErrNotExist) {
		// Without its record nothing says where the branch belongs.
		return false, nil
	}
	if err != nil {
		return false, err
	}
	layout, err := layoutFromJobMeta(meta)
	if err != nil {
		return false, err
	}
	grants := grantsForSources(layout.Roots)
	projectKey := filepath.Base(filepath.Dir(root))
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
		runtimeDir := filepath.Join(m.branchRoot, adapterRuntimeDirName, projectKey)
		req := adapter.PrepareRequest{
			ViewID: viewID, RuntimeDir: runtimeDir, BackingDir: filepath.Join(runtimeDir, viewID+".backing"),
			PristineDir: enginepaths.PristineTreeForBranchRoot(root), StatManifestPath: enginepaths.StatManifestForBranchRoot(root),
			CopyBudget: choice.CopyBudget, SelectionFacts: choice.Selection, CloneFile: m.filesystem.CloneFile,
			QuiesceHook: viewWritersHeldByBarrier, FlushClientHook: viewWritersHeldByBarrier,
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
		if err := markSnapshotCompleteWithClaim(&m.claims, root, choice, result.PreparedView, nil, nil); err != nil {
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
