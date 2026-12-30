package claim

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
)

func (c *Coordinator) recordFailedClaim(
	req ClaimRequest,
	adpID adapter.AdapterID,
	reason adapter.ReasonCode,
	diag string,
	entries, bytes int64,
) WorkspaceStateSnapshot {
	snap := buildFailedPreparationSnapshot(req, adpID, reason, diag, entries, bytes)
	c.mu.Lock()
	c.failedSnapshots[req.Identity.ViewID] = snap
	c.mu.Unlock()
	return snap
}

// RecordCheckpointPublished records a durably committed checkpoint on viewID and updates its state.
func (c *Coordinator) RecordCheckpointPublished(viewID, checkpointID string) (WorkspaceStateSnapshot, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cv, ok := c.views[viewID]
	if !ok {
		return WorkspaceStateSnapshot{}, ErrViewNotFound
	}
	cv.Metadata.Checkpoints.LastPublishedCheckpointID = checkpointID
	cv.Metadata.Checkpoints.PendingCheckpointID = ""
	cv.Metadata.Checkpoints.FailedCheckpointReason = adapter.ReasonNone
	cv.State.Checkpoint = CheckpointStatus{
		State:              CheckpointPublished,
		LatestCheckpointID: checkpointID,
	}
	return cv.State, nil
}

// RecordCheckpointFailure records a failed checkpoint persistence on viewID without marking
// the workspace unready.
func (c *Coordinator) RecordCheckpointFailure(
	viewID, checkpointID string,
	reason adapter.ReasonCode,
	diagnostic string,
) (WorkspaceStateSnapshot, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cv, ok := c.views[viewID]
	if !ok {
		return WorkspaceStateSnapshot{}, ErrViewNotFound
	}
	cv.Metadata.Checkpoints.PendingCheckpointID = checkpointID
	cv.Metadata.Checkpoints.FailedCheckpointReason = reason
	cv.State.Checkpoint.State = CheckpointFailedPersistence
	cv.State.Checkpoint.PendingCheckpointID = checkpointID
	cv.State.Checkpoint.FailedReasonCode = reason
	cv.State.Checkpoint.Diagnostic = diagnostic
	cv.State.Notice = WorkspaceNotice{
		Severity:   SeverityWarning,
		ReasonCode: reason,
		Diagnostic: diagnostic,
	}
	return cv.State, nil
}

// ReleaseWorkerView settles the claimed view and only then drops its retention claim and metadata.
// A view that fails settlement stays in custody and reports recovery required; call again to retry.
func (c *Coordinator) ReleaseWorkerView(ctx context.Context, viewID string, retention RetentionRegistrar) (adapter.ReleaseReceipt, error) {
	c.mu.Lock()
	cv, active := c.views[viewID]
	pending, inCustody := c.unsettled[viewID]
	retained := c.failedSnapshots[viewID]
	c.mu.Unlock()
	var identity ClaimIdentity
	switch {
	case inCustody:
		identity = retained.Identity
		if active {
			identity = cv.Identity
		}
	case active:
		identity = cv.Identity
		pending = &unsettledView{adapter: cv.Adapter, privateGit: cv.privateGit, metaPath: cv.metaPath, retentionClaimID: cv.RetentionClaimID}
	default:
		return adapter.ReleaseReceipt{}, nil
	}
	if pending.adapter == nil {
		return adapter.ReleaseReceipt{}, fmt.Errorf("%w: view %q has no adapter to settle", ErrSettlementUnresolved, viewID)
	}
	err := c.settleView(ctx, identity, pending, retention)
	c.mu.Lock()
	defer c.mu.Unlock()
	if err == nil {
		delete(c.views, viewID)
		delete(c.failedSnapshots, viewID)
		return pending.receipt, nil
	}
	if active {
		cv.State.Readiness = StateRecoveryRequired
		cv.State.Notice = WorkspaceNotice{Severity: SeverityError, ReasonCode: adapter.ReasonCleanupFailed, Diagnostic: err.Error()}
	}
	return pending.receipt, err
}

// ForgetSettledView drops the record of a view that another path settled through its adapter.
func (c *Coordinator) ForgetSettledView(viewID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.views, viewID)
	delete(c.failedSnapshots, viewID)
}

// SettlementUnresolved reports whether viewID failed settlement and remains in custody.
func (c *Coordinator) SettlementUnresolved(viewID string) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	_, ok := c.unsettled[viewID]
	return ok
}

func (c *Coordinator) recordRecoveryRequired(viewID string, snap WorkspaceStateSnapshot, cause error) WorkspaceStateSnapshot {
	snap.Readiness = StateRecoveryRequired
	snap.Notice = WorkspaceNotice{Severity: SeverityError, ReasonCode: adapter.ReasonCleanupFailed, Diagnostic: cause.Error()}
	c.mu.Lock()
	c.failedSnapshots[viewID] = snap
	c.mu.Unlock()
	return snap
}

func checkStageBoundary(ctx context.Context, fault FaultHook, stage ClaimStage) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if fault != nil {
		if err := fault(ctx, stage); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func resolveMetadataPath(st ClaimStorage, runtimeViewDir string) string {
	if p := strings.TrimSpace(st.MetadataPath); p != "" {
		return p
	}
	return filepath.Join(runtimeViewDir, "view-metadata.json")
}

func collectPreparedRootPaths(roots []adapter.PreparedRoot) []string {
	out := make([]string, 0, len(roots))
	for _, r := range roots {
		out = append(out, r.WorkspacePath)
	}
	return out
}

func classifyClaimReason(err error) adapter.ReasonCode {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return adapter.ReasonContextCanceled
	}
	var aErr *adapter.AdapterError
	if errors.As(err, &aErr) && aErr.ReasonCode != adapter.ReasonNone {
		return aErr.ReasonCode
	}
	var capErr *adapter.WorkspaceCapacityError
	if errors.As(err, &capErr) {
		return adapter.ReasonWorkspaceDoesNotFit
	}
	return adapter.ReasonMountDenied
}

func classifyPrepareError(err error, fallbackReason adapter.ReasonCode) (adapter.ReasonCode, string, int64, int64) {
	var overrun *adapter.BudgetOverrunError
	if errors.As(err, &overrun) {
		return adapter.ReasonCopyPassedBudget, overrun.Error(), overrun.Entries, overrun.CopiedBytes
	}
	reason := classifyClaimReason(err)
	if reason == adapter.ReasonNone {
		reason = fallbackReason
	}
	return reason, err.Error(), 0, 0
}
