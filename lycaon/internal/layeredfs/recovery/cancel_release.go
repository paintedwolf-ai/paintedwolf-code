package recovery

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
)

// ViewReleaser releases a prepared view and proves it with the receipt. An adapter releases its own views.
type ViewReleaser interface {
	Release(ctx context.Context, viewID string) (adapter.ReleaseReceipt, error)
}

// CancelReleaseRequest specifies parameters for worker cancellation and view release.
type CancelReleaseRequest struct {
	WorkerID string
	ViewID   string
	View     *adapter.PreparedView
	Adapter  ViewReleaser
}

// CancelReleaseResult reports the outcome of stopping a worker, preserving unsealed work, and
// settling runtime mounts/handles.
type CancelReleaseResult struct {
	WorkerID              string
	ViewID                string
	PreservedCheckpointID string
	QuarantinedWork       *InterruptedWorkingRecord
	ReleaseReceipt        adapter.ReleaseReceipt
	SettledProcesses      ProcessSettlementReceipt
}

// CancelAndRelease stops only the worker's recorded processes, blocks new mutations, preserves the
// last checkpoint and unsealed working data, and settles the worker's filesystem connection and
// runtime resources with a bounded failure path.
func (c *Coordinator) CancelAndRelease(ctx context.Context, req CancelReleaseRequest) (*CancelReleaseResult, error) {
	return cancelAndRelease(ctx, c, req)
}

func cancelAndRelease(ctx context.Context, c *Coordinator, req CancelReleaseRequest) (*CancelReleaseResult, error) {
	viewID := req.ViewID
	if viewID == "" && req.View != nil {
		viewID = req.View.ViewID
	}
	if req.WorkerID == "" || viewID == "" {
		return nil, fmt.Errorf("recovery: WorkerID and ViewID are required")
	}
	if err := c.RecordTransition(req.WorkerID, viewID, PhaseRelease, StateBegin, "", "cancel_and_release", nil, false); err != nil {
		return nil, err
	}
	if err := injectFault(c, PhaseRelease, "cancel_start"); err != nil {
		return nil, err
	}

	j, err := c.LoadWorkerJournal(req.WorkerID)
	if err != nil {
		return nil, err
	}
	ident, hasIdent, err := c.LoadMountIdentity(req.WorkerID, viewID)
	if err != nil {
		return nil, err
	}
	backingDir := ident.BackingDir
	if backingDir == "" && req.View != nil {
		backingDir = req.View.BackingDir
	}

	var procRec ProcessSettlementReceipt
	if hasIdent {
		procRec, err = settleRecordedProcesses(ctx, c, ident)
		if err != nil {
			return nil, err
		}
	}

	quarantined, err := preserveBeforeRelease(ctx, c, req, j, viewID, backingDir)
	if err != nil {
		return nil, err
	}

	receipt, releaseErr := releaseAndForgetView(ctx, c, req, viewID, backingDir, hasIdent, ident, "claim-view-"+viewID)
	if !receipt.Settled {
		return nil, releaseErr
	}
	result := &CancelReleaseResult{
		WorkerID:              req.WorkerID,
		ViewID:                viewID,
		PreservedCheckpointID: j.LastPublishedCheckpointID,
		QuarantinedWork:       quarantined,
		ReleaseReceipt:        receipt,
		SettledProcesses:      procRec,
	}

	if releaseErr != nil {
		return result, releaseErr
	}

	if err := c.RecordTransition(req.WorkerID, viewID, PhaseRelease, StateCommitted, j.LastPublishedCheckpointID, "cancel_and_release", nil, false); err != nil {
		return result, err
	}

	return result, nil
}

func preserveBeforeRelease(
	ctx context.Context,
	c *Coordinator,
	req CancelReleaseRequest,
	j WorkerLifecycleJournal,
	viewID, backingDir string,
) (*InterruptedWorkingRecord, error) {
	storage := layeredfs.CheckWorkingStorage(backingDir, nil)
	if req.View != nil && req.View.Core != nil {
		tok, bErr := req.View.Core.BeginCheckpointBarrier(ctx)
		if bErr == nil {
			_ = req.View.Core.EndCheckpointBarrier(tok)
		}
		if storage = req.View.Core.WorkingStorage(); bErr != nil && !errors.Is(bErr, layeredfs.ErrBarrierActive) &&
			!errors.Is(bErr, layeredfs.ErrViewReleased) && !errors.Is(storage, layeredfs.ErrWorkingStorageLost) {
			return nil, errors.Join(storage, bErr)
		}
	}
	if backingDir != "" && errors.Is(storage, layeredfs.ErrBackingUnavailable) {
		return nil, storage
	}

	var lastManifest checkpoint.Manifest
	var manifestErr error
	if j.LastPublishedCheckpointID != "" {
		lastManifest, manifestErr = c.cfg.CheckpointStore.LoadManifest(j.LastPublishedCheckpointID)
	}
	inspection, err := c.inspectWorkingStorage(ctx, j, viewID, backingDir, lastManifest)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	// What cannot be compared counts as unsaved and is kept whole: the same error would meet every
	// later try, and the cancel would never end.
	err = errors.Join(manifestErr, err)
	if err != nil || !inspection.leavesNothing() {
		diagnostic := "unsealed working data preserved on cancellation"
		if _, statErr := os.Lstat(backingDir); backingDir != "" && errors.Is(statErr, fs.ErrNotExist) {
			diagnostic = fmt.Sprintf("the working folder is missing, so no file changes could be kept: %v", statErr)
		} else if err != nil {
			diagnostic = fmt.Sprintf("kept whole, because its changes could not be compared with what is saved: %v", err)
		} else if inspection.proof != nil {
			backingDir, inspection.paths, diagnostic = "", inspection.specials, onlySpecialsDiagnostic
			if len(inspection.repositories) != 0 {
				diagnostic = unsavedGitDiagnostic
			}
		} else if inspection.deletionsOnly {
			backingDir = ""
		}
		return c.PreserveInterruptedWorkingStorage(
			WorkspaceID(req.WorkerID), j.ActiveRoundID, viewID, j.LastPublishedCheckpointID, backingDir, inspection.repositories,
			PhaseRelease, "cancel_preserve_unsealed", inspection.paths, inspection.specials, err != nil,
			diagnostic,
		)
	}
	return nil, nil
}

// releaseAndForgetView releases a view this process may still serve, then its private Git, and only
// then drops claims and the view's records. A step that fails keeps the identity a retry needs. The
// receipt is settled once the view itself is gone, also when a later step failed.
func releaseAndForgetView(
	ctx context.Context,
	c *Coordinator,
	req CancelReleaseRequest,
	viewID, backingDir string,
	hasIdent bool,
	ident MountIdentityRecord,
	claims ...string,
) (adapter.ReleaseReceipt, error) {
	receipt, err := settleMountAndAdapterRelease(ctx, c, req, viewID, backingDir, hasIdent, ident)
	if err != nil {
		return receipt, err
	}
	return receipt, forgetReleasedView(c, req.WorkerID, viewID, claims...)
}

// forgetReleasedView gives up what a released view still held, its records last.
func forgetReleasedView(c *Coordinator, workerID, viewID string, claims ...string) error {
	if c.cfg.GitManager != nil {
		if err := c.cfg.GitManager.ReleaseView(viewID); err != nil {
			return err
		}
	}
	for _, claim := range claims {
		if err := c.ReleaseClaim(claim); err != nil {
			return err
		}
	}
	return forgetSettledView(c, workerID, viewID)
}

// ForgetReleasedView finishes the release of a view that its owner released outside the coordinator.
// Without the receipt of a settled release it keeps everything the view still needs.
func (c *Coordinator) ForgetReleasedView(workerID string, released adapter.ReleaseReceipt) error {
	if !released.Settled || released.ViewID == "" {
		return fmt.Errorf("%w: worker %s has no settled release of view %q", ErrUnresolvedSettlement, workerID, released.ViewID)
	}
	return forgetReleasedView(c, workerID, released.ViewID)
}

// releaseUnownedView tears down a freshly prepared view that no worker got. A view whose release
// fails at any step keeps its claims and its identity, or gets an identity now if it had none, so
// startup or deletion settles the rest.
func releaseUnownedView(ctx context.Context, c *Coordinator, releaser ViewReleaser, workerID string, view *adapter.PreparedView, claims ...string) error {
	ident, recorded, loadErr := c.LoadMountIdentity(workerID, view.ViewID)
	_, err := releaseAndForgetView(context.WithoutCancel(ctx), c, CancelReleaseRequest{WorkerID: workerID, Adapter: releaser},
		view.ViewID, view.BackingDir, recorded, ident, claims...)
	if err != nil && !recorded && loadErr == nil {
		err = errors.Join(err, recordPreparedViewIdentity(c, workerID, view))
	}
	return errors.Join(loadErr, err)
}

// settleMountAndAdapterRelease releases a view this process serves through its adapter. A view
// from an earlier process, or one a retry already released, settles by its recorded identity.
func settleMountAndAdapterRelease(
	ctx context.Context,
	c *Coordinator,
	req CancelReleaseRequest,
	viewID, backingDir string,
	hasIdent bool,
	ident MountIdentityRecord,
) (adapter.ReleaseReceipt, error) {
	if req.Adapter != nil {
		relRec, rErr := req.Adapter.Release(ctx, viewID)
		if rErr == nil && relRec.Settled {
			return relRec, nil
		}
		if relRec.ReasonCode != adapter.ReasonViewNotFound {
			return adapter.ReleaseReceipt{}, recordUnresolvedSettlement(c, req.WorkerID, viewID, backingDir, nil, true, nil,
				"adapter release did not settle handles or mount", rErr)
		}
	} else if req.View != nil && req.View.Core != nil {
		if err := req.View.Core.ReleaseView(); err != nil && !errors.Is(err, layeredfs.ErrViewReleased) {
			return adapter.ReleaseReceipt{}, recordUnresolvedSettlement(c, req.WorkerID, viewID, backingDir, nil, true, nil,
				"core view release failed to settle", err)
		}
	}
	if hasIdent {
		if err := settleRecordedMount(ctx, c, ident); err != nil {
			return adapter.ReleaseReceipt{}, err
		}
	}
	return adapter.ReleaseReceipt{ViewID: viewID, Settled: true}, nil
}

// recordUnresolvedSettlement keeps the identity record and adds a durable claim, so eviction,
// deletion and collection all see the custody until a retry settles it.
func recordUnresolvedSettlement(
	c *Coordinator,
	workerID, viewID, backingDir string,
	pids []int,
	mountBusy bool,
	busyPaths []string,
	reason string,
	cause error,
) error {
	claimErr := c.AcquireClaim(RetentionClaim{
		ClaimID:  "claim-unsettled-" + viewID,
		Kind:     ClaimUnresolvedSettlement,
		HolderID: viewID,
		WorkerID: workerID,
		ViewID:   viewID,
	})
	return &UnresolvedSettlementError{
		WorkerID:            workerID,
		ViewID:              viewID,
		SurvivingPIDs:       pids,
		MountBusy:           mountBusy,
		BusyMountPaths:      busyPaths,
		Reason:              reason,
		RetainedCustody:     true,
		RetainedStorageRefs: []string{backingDir},
		Cause:               errors.Join(cause, claimErr),
	}
}
