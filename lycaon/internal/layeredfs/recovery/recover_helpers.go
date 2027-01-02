package recovery

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
)

func validateWorkerOwnership(j WorkerLifecycleJournal, expectedTaskID, expectedProjectID string) error {
	if expectedTaskID != "" && j.TaskID != expectedTaskID {
		return fmt.Errorf("%w: task_id got %q want %q", ErrWorkerIdentityMismatch, j.TaskID, expectedTaskID)
	}
	if expectedProjectID != "" && j.ProjectID != expectedProjectID {
		return fmt.Errorf("%w: project_id got %q want %q", ErrWorkerIdentityMismatch, j.ProjectID, expectedProjectID)
	}
	return nil
}

func settleOwnedRuntimeForRecovery(
	ctx context.Context,
	c *Coordinator,
	workerID, prevViewID, fallbackBacking string,
) (ProcessSettlementReceipt, MountSettlementReceipt, string, error) {
	var procRec ProcessSettlementReceipt
	var mountRec MountSettlementReceipt
	backingDir := fallbackBacking

	if prevViewID == "" {
		return procRec, mountRec, backingDir, nil
	}
	ident, ok, err := c.LoadMountIdentity(workerID, prevViewID)
	if err != nil {
		return procRec, mountRec, backingDir, err
	}
	if !ok {
		return procRec, mountRec, backingDir, nil
	}
	if backingDir == "" {
		backingDir = ident.BackingDir
	}
	procRec, mountRec, err = settleRecordedIdentity(ctx, c, ident, prevViewID)
	return procRec, mountRec, backingDir, err
}

// noteUnreleasedRuntime records that a view was never released, before settling erases the
// evidence. If its working storage cannot be resumed, what changed since its last checkpoint is of
// unknown scope. A retry after a crash during settlement still reads this.
func noteUnreleasedRuntime(c *Coordinator, j *WorkerLifecycleJournal) error {
	if j.ActiveUnknownScope {
		return nil
	}
	j.ActiveUnknownScope = true
	return c.SaveWorkerJournal(*j)
}

func salvageIfInterruptedOrUnsealed(
	ctx context.Context,
	c *Coordinator,
	j *WorkerLifecycleJournal,
	prevViewID, prevBacking string,
	manifest checkpoint.Manifest,
) (*InterruptedWorkingRecord, error) {
	if prevBacking != "" {
		if err := layeredfs.CheckWorkingStorage(prevBacking, nil); errors.Is(err, layeredfs.ErrBackingUnavailable) {
			return nil, err
		}
	}
	inspection, inspectionErr := c.inspectWorkingStorage(ctx, *j, prevViewID, prevBacking, manifest)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	hasUnsealed := inspection.proof == nil
	if j.ActivePhase == "" && inspection.leavesNothing() && !j.ActiveUnknownScope {
		existing, err := c.ListInterruptedRecords(j.WorkerID)
		var unread *UnreadInterruptedRecordsError
		if err != nil && !errors.As(err, &unread) {
			return nil, err
		}
		if len(existing) > 0 {
			last := existing[len(existing)-1]
			if prevViewID == "" || last.ViewID == prevViewID {
				return &last, nil
			}
		}
		return nil, nil
	}

	phase := j.ActivePhase
	if phase == "" {
		phase = PhaseActiveMutation
	}
	salvageFrom, diagnostic := prevBacking, "interrupted or unsealed state salvaged before recovery"
	if j.ActivePhase == "" && !hasUnsealed {
		// Every byte is already in the checkpoint; only the namespace history is unknown.
		salvageFrom, diagnostic = "", "view was not released; namespace changes since its last barrier are unknown"
	}
	paths, unknownScope := j.ActivePaths, j.ActiveUnknownScope
	if inspection.deletionsOnly {
		salvageFrom = ""
	}
	if j.ActivePhase == "" && !hasUnsealed && !j.ActiveUnknownScope {
		paths, diagnostic = inspection.specials, onlySpecialsDiagnostic
		if len(inspection.repositories) != 0 {
			diagnostic = unsavedGitDiagnostic
		}
	} else if inspection.paths != nil {
		// The view's working log names every path it changed, so the scope is known.
		paths, unknownScope = append(append([]layeredfs.QualifiedPath(nil), paths...), inspection.paths...), false
		if salvageFrom == "" {
			diagnostic = "view was not released; its working log names what changed since its last barrier"
		}
	}
	if inspectionErr != nil {
		diagnostic, unknownScope = inspectionErr.Error(), true
	}
	rec, err := c.PreserveInterruptedWorkingStorage(
		WorkspaceID(j.WorkerID), j.ActiveRoundID, prevViewID, manifest.CheckpointID, salvageFrom, inspection.repositories,
		phase, j.ActiveOperation, paths, inspection.specials, unknownScope,
		diagnostic,
	)
	if err != nil {
		return nil, err
	}
	if n := len(j.Transitions); n > 0 {
		last := j.Transitions[n-1]
		if last.State == StateInterrupted && last.Phase == phase && last.ViewID == prevViewID && last.CheckpointID == manifest.CheckpointID {
			return rec, nil
		}
	}
	j.Transitions = append(j.Transitions, LifecycleTransitionRecord{
		Seq:          uint64(len(j.Transitions) + 1),
		Phase:        phase,
		State:        StateInterrupted,
		ViewID:       prevViewID,
		CheckpointID: manifest.CheckpointID,
		Operation:    j.ActiveOperation,
		Paths:        rec.AffectedPaths,
		UnknownScope: rec.UnknownScope,
		Diagnostic:   "salvaged to " + rec.QuarantineDir,
		RecordedAt:   time.Now().UTC(),
	})
	return rec, nil
}

func reconstructViewFromManifest(
	ctx context.Context,
	c *Coordinator,
	workerID, newViewID string,
	adp adapter.Adapter,
	prepReq adapter.PrepareRequest,
	manifest checkpoint.Manifest,
) (*adapter.PreparedView, error) {
	return prepareRecoveredView(ctx, c, workerID, newViewID, adp, prepReq, func(view *adapter.PreparedView) error {
		return c.ApplyCheckpointToView(ctx, view, manifest)
	})
}

// prepareRecoveredView prepares a worker's next view, binds its private Git, lets fill bring it to
// the state it resumes from, and records its identity.
func prepareRecoveredView(
	ctx context.Context,
	c *Coordinator,
	workerID, newViewID string,
	adp adapter.Adapter,
	prepReq adapter.PrepareRequest,
	fill func(*adapter.PreparedView) error,
) (*adapter.PreparedView, error) {
	if adp == nil {
		return nil, fmt.Errorf("recovery: Adapter is required")
	}
	if newViewID != "" {
		prepReq.ViewID = newViewID
	}
	if strings.TrimSpace(prepReq.ViewID) == "" {
		prepReq.ViewID = fmt.Sprintf("view-%s-rec-%d", workerID, c.seq.Add(1))
	}
	prepReq.WorkerID = workerID
	// A copied view answers .git lookups from what it built; a mount asks the manager lazily.
	if adp.Facts().PreparationKind == adapter.PreparationMounted && c.cfg.GitManager != nil && prepReq.GitInterceptor == nil {
		prepReq.GitInterceptor = c.cfg.GitManager
	}
	if c.cfg.GitStore != nil && prepReq.GitObjectStore == nil {
		prepReq.GitObjectStore = c.cfg.GitStore
	}

	view, err := adp.Prepare(ctx, prepReq)
	if err != nil {
		return nil, err
	}
	if err := finishRecoveredView(ctx, c, adp, prepReq, view, fill); err != nil {
		return nil, errors.Join(err, releaseUnownedView(ctx, c, adp, workerID, view))
	}
	return view, nil
}

func finishRecoveredView(ctx context.Context, c *Coordinator, adp adapter.Adapter, req adapter.PrepareRequest, view *adapter.PreparedView, fill func(*adapter.PreparedView) error) error {
	if mgr := c.cfg.GitManager; mgr != nil {
		if adp.Facts().PreparationKind == adapter.PreparationMaterialized {
			if err := adapter.BindCopiedGit(ctx, mgr, view, req.WorkerID, req.BranchDir); err != nil {
				return err
			}
		}
		if err := adapter.RequireWorkerGit(mgr, view, req.WorkerID, req.BranchDir); err != nil {
			return err
		}
	}
	if fill != nil {
		if err := fill(view); err != nil {
			return err
		}
	}
	if adp.Facts().PreparationKind == adapter.PreparationMaterialized {
		return nil
	}
	return recordPreparedViewIdentity(c, req.WorkerID, view)
}

// recordPreparedViewIdentity fails rather than expose a view recovery could not later settle.
func recordPreparedViewIdentity(c *Coordinator, workerID string, view *adapter.PreparedView) error {
	var mountPaths []string
	for _, r := range view.Roots {
		mountPaths = append(mountPaths, r.WorkspacePath)
	}
	connections, err := adapter.LoadRecordedConnections(view.RuntimeViewDir)
	if err != nil {
		return err
	}
	return c.RecordMountIdentity(MountIdentityRecord{
		ViewID:         view.ViewID,
		WorkerID:       workerID,
		AdapterID:      view.AdapterID,
		Mounted:        view.Facts.PreparationKind == adapter.PreparationMounted,
		Connections:    connections,
		MountPaths:     mountPaths,
		RuntimeViewDir: view.RuntimeViewDir,
		BackingDir:     view.BackingDir,
		BootID:         c.cfg.CurrentBootID,
	})
}

// resumeWorkingView reopens a mounted worker's working storage after its engine exited in this
// boot, keeping every name and byte the view held. The view keeps its ID, which names its private
// Git as well. It reports false when the storage cannot be resumed: after a reboot, during another
// lifecycle operation, or when its log is unusable.
func resumeWorkingView(ctx context.Context, c *Coordinator, req RecoverRequest, j WorkerLifecycleJournal, prevViewID, prevBacking string) (*adapter.PreparedView, bool, error) {
	notResumed := func(reason string, attrs ...any) (*adapter.PreparedView, bool, error) {
		slog.InfoContext(ctx, "worker working storage not resumed", append([]any{"worker_id", req.WorkerID, "reason", reason}, attrs...)...)
		return nil, false, nil
	}
	if reason := c.unresumable(j, prevViewID, prevBacking); reason != "" {
		return notResumed(reason, "phase", j.ActivePhase)
	}
	if req.Adapter == nil || req.Adapter.Facts().PreparationKind != adapter.PreparationMounted {
		return notResumed("not_mounted")
	}
	prepReq := req.PrepareReq
	prepReq.BackingDir, prepReq.ResumeWorkingState = prevBacking, true
	view, err := prepareRecoveredView(ctx, c, req.WorkerID, prevViewID, req.Adapter, prepReq, nil)
	if errors.Is(err, layeredfs.ErrWorkingStateUnusable) {
		return notResumed("working_state_unusable", "error", err)
	}
	return view, err == nil, err
}

// unresumable names why the recorded state rules out reopening the view's working storage, or "".
func (c *Coordinator) unresumable(j WorkerLifecycleJournal, viewID, backing string) string {
	switch {
	case viewID == "" || backing == "":
		return "no_recorded_view"
	case j.BootID != c.cfg.CurrentBootID:
		return "other_boot"
	case j.ActivePhase != "" && j.ActivePhase != PhaseActiveMutation, j.cutOffInLifecycle(viewID):
		return "lifecycle_operation"
	}
	return ""
}

// cutOffInLifecycle reports whether viewID was interrupted in a lifecycle operation. Settling its
// runtime ends that operation, and what it left half done stays.
func (j WorkerLifecycleJournal) cutOffInLifecycle(viewID string) bool {
	return slices.ContainsFunc(j.Transitions, func(tr LifecycleTransitionRecord) bool {
		return tr.State == StateInterrupted && tr.ViewID == viewID && tr.Phase != PhaseActiveMutation
	})
}

// ResumesWorkingStorage reports whether a mounted view can try to reopen the worker's recorded
// working storage. Only reopening shows whether its log is usable.
func (c *Coordinator) ResumesWorkingStorage(j WorkerLifecycleJournal) bool {
	return c.unresumable(j, j.ViewID, j.BackingDir) == ""
}
