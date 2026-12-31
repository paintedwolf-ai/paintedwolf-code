package recovery

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
)

// settleRecordedIdentity stops a view's recorded writers, then settles its connection, and only
// then forgets the identity. Any failure keeps the record, so a retry resumes from the same facts.
// A mounted view named resumable keeps its private Git, because recovery may reopen its working
// storage.
func settleRecordedIdentity(ctx context.Context, c *Coordinator, ident MountIdentityRecord, resumable string) (ProcessSettlementReceipt, MountSettlementReceipt, error) {
	procRec, err := settleRecordedProcesses(ctx, c, ident)
	if err != nil {
		return procRec, MountSettlementReceipt{}, err
	}
	mountRec, err := reconcileRecordedMount(ctx, c, ident)
	if err != nil {
		return procRec, mountRec, err
	}
	if c.cfg.GitManager != nil && (!ident.Mounted || ident.ViewID != resumable) {
		if err := c.cfg.GitManager.ReleaseView(ident.ViewID); err != nil {
			return procRec, mountRec, err
		}
	}
	return procRec, mountRec, forgetSettledView(c, ident.WorkerID, ident.ViewID)
}

func settleRecordedProcesses(ctx context.Context, c *Coordinator, ident MountIdentityRecord) (ProcessSettlementReceipt, error) {
	if c.cfg.ProcessCtrl == nil || len(ident.RecordedProcesses) == 0 {
		return ProcessSettlementReceipt{WorkerID: ident.WorkerID, ViewID: ident.ViewID, Settled: true}, nil
	}
	rec, err := c.cfg.ProcessCtrl.SettleProcesses(ctx, ident.WorkerID, ident.ViewID, ident.RecordedProcesses)
	if err != nil || !rec.Settled || len(rec.SurvivingPIDs) > 0 {
		return rec, recordUnresolvedSettlement(c, ident.WorkerID, ident.ViewID, ident.BackingDir, rec.SurvivingPIDs, false, nil,
			"surviving worker writer processes could not be settled", err)
	}
	return rec, nil
}

// EndWorkerPrograms ends the recorded writers of each view of a worker. It leaves the
// views as they are, so a worker whose view cannot be recovered runs nothing either.
func (c *Coordinator) EndWorkerPrograms(ctx context.Context, workerID string) error {
	idents, err := c.ListMountIdentities(workerID)
	errs := []error{err}
	for _, ident := range idents {
		_, err := settleRecordedProcesses(ctx, c, ident)
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func settleRecordedMount(ctx context.Context, c *Coordinator, ident MountIdentityRecord) error {
	_, err := reconcileRecordedMount(ctx, c, ident)
	return err
}

func reconcileRecordedMount(ctx context.Context, c *Coordinator, ident MountIdentityRecord) (MountSettlementReceipt, error) {
	if c.cfg.MountReconciler == nil {
		if !ident.Mounted {
			return MountSettlementReceipt{ViewID: ident.ViewID, Settled: true}, nil
		}
		return MountSettlementReceipt{ViewID: ident.ViewID}, recordUnresolvedSettlement(c, ident.WorkerID, ident.ViewID, ident.BackingDir, nil, true, ident.MountPaths,
			"no mount reconciler can settle this mounted view", nil)
	}
	rec, err := c.cfg.MountReconciler.ReconcileWorkerMount(ctx, ident)
	if err != nil || !rec.Settled || len(rec.BusyPaths) > 0 {
		return rec, recordUnresolvedSettlement(c, ident.WorkerID, ident.ViewID, ident.BackingDir, nil, true, rec.BusyPaths,
			"owned worker mount did not settle", err)
	}
	return rec, nil
}

// forgetSettledView removes the identity last and only once the rest is gone. A retry finds the
// view by its identity, so a failure must leave it.
func forgetSettledView(c *Coordinator, workerID, viewID string) error {
	if err := errors.Join(
		c.ReleaseClaim("claim-unsettled-"+viewID),
		c.RemoveInventoryEntry("inv-runtime-"+viewID),
	); err != nil {
		return err
	}
	return c.RemoveMountIdentity(workerID, viewID)
}

// SettleUnassignedConnection asks the adapter about its own record without
// fabricating a worker, claim or journal for a view interrupted before registration.
func (c *Coordinator) SettleUnassignedConnection(ctx context.Context, conn adapter.RecordedConnection) error {
	if c.cfg.MountReconciler == nil {
		return ErrCorruptRecoveryMetadata
	}
	receipt, err := c.cfg.MountReconciler.ReconcileWorkerMount(ctx, MountIdentityRecord{
		FormatVersion: FormatVersion, ViewID: conn.ViewID, AdapterID: conn.AdapterID, Mounted: true,
		MountPaths: []string{conn.MountPath}, Connections: []adapter.RecordedConnection{conn},
	})
	if err != nil {
		return err
	}
	if !receipt.Settled || len(receipt.BusyPaths) > 0 {
		return fmt.Errorf("unresolved connection %s at %s", conn.ViewID, conn.MountPath)
	}
	return nil
}

// ConnectionReconciler settles recorded mounts through the adapter contract. A mounted adapter
// with no recovery path settles only when no mount boundary remains at its recorded paths.
type ConnectionReconciler struct {
	Recoveries map[adapter.AdapterID]adapter.ConnectionRecovery
}

// ReconcileWorkerMount settles each recorded connection of rec.
func (r ConnectionReconciler) ReconcileWorkerMount(ctx context.Context, rec MountIdentityRecord) (MountSettlementReceipt, error) {
	receipt := MountSettlementReceipt{ViewID: rec.ViewID}
	recovery, known := r.Recoveries[rec.AdapterID]
	if !known {
		if rec.WorkerID == "" {
			return receipt, fmt.Errorf("no recovery for unassigned connection %s", rec.ViewID)
		}
		if err := collectMountBoundaries(rec.MountPaths, &receipt); err != nil {
			return receipt, err
		}
		receipt.Settled = len(receipt.BusyPaths) == 0
		return receipt, nil
	}
	var errs []error
	for _, connection := range rec.Connections {
		settlement, err := recovery.SettleRecordedConnection(ctx, connection)
		receipt.ConnectionAborted = receipt.ConnectionAborted || settlement.ConnectionAborted
		switch {
		case err != nil:
			errs = append(errs, err)
			receipt.BusyPaths = append(receipt.BusyPaths, connection.MountPath)
		case settlement.Settled():
			receipt.UnmountedPaths = append(receipt.UnmountedPaths, connection.MountPath)
		default:
			errs = append(errs, fmt.Errorf("connection %s: %s: %s", connection.MountPath, settlement.Disposition, settlement.Diagnostic))
			receipt.BusyPaths = append(receipt.BusyPaths, connection.MountPath)
		}
	}
	receipt.Settled = len(receipt.BusyPaths) == 0
	return receipt, errors.Join(errs...)
}

func collectMountBoundaries(paths []string, receipt *MountSettlementReceipt) error {
	for _, path := range paths {
		mounted, err := adapter.MountBoundaryPresent(path)
		if err != nil {
			return err
		}
		if mounted {
			receipt.BusyPaths = append(receipt.BusyPaths, path)
		}
	}
	return nil
}

// RecordedProcessController ends the commands whose first process is recorded, and
// never touches a PID another process has since reused.
type RecordedProcessController struct{}

// SettleProcesses ends each recorded command together with the programs it left.
func (RecordedProcessController) SettleProcesses(_ context.Context, workerID, viewID string, recorded []adapter.ProcessIdentity) (ProcessSettlementReceipt, error) {
	receipt := ProcessSettlementReceipt{WorkerID: workerID, ViewID: viewID}
	ends := make([]error, len(recorded))
	var ending sync.WaitGroup
	for i, process := range recorded {
		if first, thisBoot := process.Incarnation(); thisBoot {
			ending.Go(func() { ends[i] = exec.EndRecorded(first) })
		}
	}
	ending.Wait()
	for i, process := range recorded {
		if ends[i] == nil {
			receipt.StoppedPIDs = append(receipt.StoppedPIDs, process.PID)
		} else {
			receipt.SurvivingPIDs = append(receipt.SurvivingPIDs, process.PID)
		}
	}
	receipt.Settled = len(receipt.SurvivingPIDs) == 0
	return receipt, errors.Join(ends...)
}

// RecordWorkerProcess adds a started writer's identity to its view's record before the process
// can mutate, so a later engine can settle it. A command leaves the record once no program of it can
// run, which keeps the record short however many commands the worker runs.
func (c *Coordinator) RecordWorkerProcess(workerID, viewID string, process adapter.ProcessIdentity) error {
	c.identityMu.Lock()
	defer c.identityMu.Unlock()
	ident, ok, err := c.LoadMountIdentity(workerID, viewID)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: no recorded view %s for worker %s", ErrCorruptRecoveryMetadata, viewID, workerID)
	}
	ident.RecordedProcesses = append(StillRunning(ident.RecordedProcesses), process)
	return c.RecordMountIdentity(ident)
}

// StillRunning returns the recorded commands of which a program may still run.
func StillRunning(recorded []adapter.ProcessIdentity) []adapter.ProcessIdentity {
	var running []adapter.ProcessIdentity
	for _, process := range recorded {
		if first, thisBoot := process.Incarnation(); thisBoot && exec.RecordedMayRun(first) {
			running = append(running, process)
		}
	}
	return running
}

// SettleRecordedWriters stops the recorded writers of a view this engine is about to release.
func (c *Coordinator) SettleRecordedWriters(ctx context.Context, workerID, viewID string) error {
	ident, ok, err := c.LoadMountIdentity(workerID, viewID)
	if err != nil || !ok {
		return err
	}
	_, err = settleRecordedProcesses(ctx, c, ident)
	return err
}
