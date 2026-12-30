package recovery

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
)

// RecoverRequest specifies parameters for recovering a worker view from durable state.
type RecoverRequest struct {
	WorkerID           string
	ExpectedTaskID     string
	ExpectedProjectID  string
	NewViewID          string
	Adapter            adapter.Adapter
	PrepareReq         adapter.PrepareRequest
	PreviousViewID     string
	PreviousBackingDir string
}

// RecoveryResult reports the reconstructed worker view and any salvaged interrupted work.
type RecoveryResult struct {
	WorkerID            string
	ViewID              string
	ParentCheckpointIDs []string
	CurrentCheckpointID string
	Manifest            checkpoint.Manifest
	PreparedView        *adapter.PreparedView
	QuarantinedWork     *InterruptedWorkingRecord
	// ResumedWorkingState is set when the view kept its working storage instead of starting from
	// a checkpoint.
	ResumedWorkingState *layeredfs.ResumeReport
	SettledProcesses    ProcessSettlementReceipt
	SettledMount        MountSettlementReceipt
}

// RecoverWorkerView validates worker identity and journal state and settles any surviving same-boot
// processes and mounts belonging to this worker. A mounted view whose engine exited in this boot
// resumes its working storage; otherwise incomplete working data is salvaged and a fresh view is
// reconstructed from the last valid published checkpoint.
func (c *Coordinator) RecoverWorkerView(ctx context.Context, req RecoverRequest) (*RecoveryResult, error) {
	return recoverWorkerView(ctx, c, req)
}

func recoverWorkerView(ctx context.Context, c *Coordinator, req RecoverRequest) (*RecoveryResult, error) {
	if err := injectFault(c, PhasePreparation, "recover_start"); err != nil {
		return nil, err
	}
	j, err := c.LoadWorkerJournal(req.WorkerID)
	if err != nil {
		return nil, err
	}
	if err := validateWorkerOwnership(j, req.ExpectedTaskID, req.ExpectedProjectID); err != nil {
		return nil, err
	}

	parents, err := c.WorkerParents(ctx, req.WorkerID, j.ParentCheckpointIDs)
	if err != nil {
		return nil, err
	}
	req.PrepareReq.ParentLayers = parents.Layers
	j.ParentCheckpointIDs = parents.CheckpointIDs
	if staged, err := removingBacking(j.BackingDir); err != nil {
		return nil, err
	} else if staged != nil {
		return nil, ErrUnresolvedSettlement
	}
	prevViewID := req.PreviousViewID
	if prevViewID == "" {
		prevViewID = j.ViewID
	}
	if prevViewID != "" {
		_, unreleased, err := c.LoadMountIdentity(req.WorkerID, prevViewID)
		if err != nil {
			return nil, err
		}
		if unreleased {
			if err := noteUnreleasedRuntime(c, &j); err != nil {
				return nil, err
			}
		}
	}
	procReceipt, mountReceipt, prevBacking, err := settleOwnedRuntimeForRecovery(ctx, c, req.WorkerID, prevViewID, req.PreviousBackingDir)
	if err != nil {
		return nil, err
	}
	if prevBacking == "" {
		// Startup settled the mount already, so only the journal still names its storage.
		prevBacking = j.BackingDir
	}

	if view, resumed, err := resumeWorkingView(ctx, c, req, j, prevViewID, prevBacking); err != nil {
		return nil, err
	} else if resumed {
		result, err := finishRecovery(ctx, c, req, j, view, checkpoint.Manifest{}, nil, procReceipt, mountReceipt)
		if err != nil {
			return nil, err
		}
		result.ResumedWorkingState = view.Resumed
		// Settlement may have copied this storage aside before recovery chose to resume it; the view
		// now holds everything the copy does.
		return result, c.discardInterruptedCopies(req.WorkerID, view.ViewID)
	}

	cpID := j.LastPublishedCheckpointID
	if cpID == "" {
		return nil, fmt.Errorf("%w: worker %s has no published checkpoint", ErrNoValidCheckpoint, req.WorkerID)
	}
	manifest, err := c.VerifyCheckpointReconstructible(ctx, cpID)
	if err != nil {
		return nil, err
	}
	if manifest.WorkerID != req.WorkerID || !slices.Equal(manifest.ParentCheckpoints, parents.CheckpointIDs) {
		return nil, fmt.Errorf("%w: checkpoint %s from %s does not match the preparation of %s",
			ErrWorkerIdentityMismatch, manifest.CheckpointID, manifest.WorkerID, req.WorkerID)
	}

	quarantined, err := salvageIfInterruptedOrUnsealed(ctx, c, &j, prevViewID, prevBacking, manifest)
	if err != nil {
		return nil, err
	}

	view, err := reconstructViewFromManifest(ctx, c, req.WorkerID, req.NewViewID, req.Adapter, req.PrepareReq, manifest)
	if err != nil {
		return nil, err
	}
	return finishRecovery(ctx, c, req, j, view, manifest, quarantined, procReceipt, mountReceipt)
}

// finishRecovery records the worker's new view as committed. If recording fails for a freshly
// reconstructed view, that view is released so it is not left without an owner; a resumed view
// holds the only copy of its working state and is not deleted.
func finishRecovery(
	ctx context.Context, c *Coordinator, req RecoverRequest, j WorkerLifecycleJournal, view *adapter.PreparedView, manifest checkpoint.Manifest,
	quarantined *InterruptedWorkingRecord, procReceipt ProcessSettlementReceipt, mountReceipt MountSettlementReceipt,
) (*RecoveryResult, error) {
	j.ViewID = view.ViewID
	j.AdapterID = req.Adapter.ID()
	j.BackingDir = view.BackingDir
	if req.Adapter.Facts().PreparationKind == adapter.PreparationMaterialized {
		j.BackingDir = ""
	}
	j.BootID = c.cfg.CurrentBootID
	j.ActivePhase = ""
	j.ActiveOperation = ""
	j.ActivePaths = nil
	j.ActiveUnknownScope = false
	releaseUnowned := func(cause error) (*RecoveryResult, error) {
		if view.Resumed != nil || req.Adapter == nil {
			return nil, cause
		}
		_, relErr := req.Adapter.Release(ctx, view.ViewID)
		return nil, errors.Join(cause, relErr)
	}
	if err := c.SaveWorkerJournal(j); err != nil {
		return releaseUnowned(err)
	}
	if err := c.RecordTransition(req.WorkerID, view.ViewID, PhasePreparation, StateCommitted, manifest.CheckpointID, "recover_worker_view", nil, false); err != nil {
		return releaseUnowned(err)
	}
	return &RecoveryResult{
		WorkerID:            req.WorkerID,
		ViewID:              view.ViewID,
		ParentCheckpointIDs: j.ParentCheckpointIDs,
		CurrentCheckpointID: j.LastPublishedCheckpointID,
		Manifest:            manifest,
		PreparedView:        view,
		QuarantinedWork:     quarantined,
		SettledProcesses:    procReceipt,
		SettledMount:        mountReceipt,
	}, nil
}
