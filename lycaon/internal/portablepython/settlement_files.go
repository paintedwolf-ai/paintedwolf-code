package portablepython

import (
	"context"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
)

// fileSettlement makes the file changes of a program that changed no session
// database, and refuses a settlement before anything is changed.
type fileSettlement struct {
	overlay             *pythondocuments.OverlayAdapter
	execID              string
	scope               SettlementScope
	receipts            *SettlementReceiptStore
	stepHook            func(context.Context, string) error
	discardedStatements int
}

func (f fileSettlement) step(ctx context.Context, name string) error {
	if f.stepHook == nil {
		return nil
	}
	return f.stepHook(ctx, name)
}

func (f fileSettlement) decision(kind CommitKind, outcome DatabaseOutcome) *SettlementDecision {
	return &SettlementDecision{
		ExecutionID: f.execID, Scope: f.scope, Kind: kind,
		Decision: outcome, DiscardedStatements: f.discardedStatements,
	}
}

// refuse ends the settlement because err stopped it before the first change.
func (f fileSettlement) refuse(ctx context.Context, kind CommitKind, err error) (*SettlementDecision, *pythonruntime.SettlementReport, error) {
	dec := f.decision(kind, DatabaseRefused)
	dec.Reason = "interrupted"
	if f.overlay != nil {
		dec.FileReport, _ = f.overlay.Settle(context.WithoutCancel(ctx), false)
	}
	return dec, dec.FileReport, errors.Join(err, saveIfStore(f.receipts, *dec))
}

// preflight ends the settlement with an error when a file the program read or
// replaces has changed. Otherwise it returns nothing.
func (f fileSettlement) preflight(ctx context.Context, kind CommitKind) (*SettlementDecision, *pythonruntime.SettlementReport, error) {
	err := f.overlay.Preflight(ctx)
	if err == nil {
		return nil, nil, nil
	}
	report := failedFileReport(err)
	var conflict *pythondocuments.RevisionConflictError
	if errors.As(err, &conflict) {
		report.Conflicts = append(report.Conflicts, conflict.Conflict)
		f.overlay.RecordPreflightConflict(conflict.Conflict)
	}
	f.overlay.ClearOverlay()
	dec := f.decision(kind, DatabaseRefused)
	dec.Reason, dec.FileReport = "file_conflict", report
	return dec, report, errors.Join(err, saveIfStore(f.receipts, *dec))
}

// publish saves the changes as pending, makes them one by one and saves the
// result. It returns no decision when they could not be saved: then nothing
// has changed and nothing is pending.
func (f fileSettlement) publish(ctx context.Context, mutations []pythondocuments.StagedFileMutation) (*SettlementDecision, *pythonruntime.SettlementReport, error) {
	dec := f.decision(CommitKindFileOnly, DatabaseOverlayPending)
	dec.OverlayPending, dec.OverlayMutations = true, mutations
	dec.CommittedSteps = []string{"outbox_written"}
	if err := saveIfStore(f.receipts, *dec); err != nil {
		return nil, nil, err
	}
	defer f.overlay.ClearOverlay()
	if err := f.step(ctx, "overlay_publish"); err != nil {
		return dec, failedFileReport(err), err
	}
	report, err := publishOverlayMutationsStepwise(ctx, f.receipts, dec, f.overlay.Store(), f.overlay, mutations, f.stepHook)
	dec.FileReport = report
	if err != nil {
		dec.endFileChanges(err)
		return dec, report, errors.Join(err, saveIfStore(f.receipts, *dec))
	}
	dec.Decision, dec.OverlayPending, dec.OverlayMutations = DatabasePublished, false, nil
	dec.CommittedSteps = appendUniqueStep(dec.CommittedSteps, "overlay_publish")
	if err := saveIfStore(f.receipts, *dec); err != nil {
		return dec, report, fmt.Errorf("save file-only published receipt: %w", err)
	}
	return dec, report, nil
}

func failedFileReport(err error) *pythonruntime.SettlementReport {
	return &pythonruntime.SettlementReport{PartialFailure: err, PartialFailureError: err.Error()}
}

// fileOnlySettlement is the workspace of a program that has no session
// databases. decision is what its result reports.
type fileOnlySettlement struct {
	*pythondocuments.OverlayAdapter
	files    fileSettlement
	decision *SettlementDecision
}

// Settle implements pythonruntime.WorkspaceAdapter.
func (f *fileOnlySettlement) Settle(ctx context.Context, clean bool) (*pythonruntime.SettlementReport, error) {
	if !clean {
		return f.OverlayAdapter.Settle(context.WithoutCancel(ctx), false)
	}
	var report *pythonruntime.SettlementReport
	if err := f.files.step(ctx, "revalidate"); err != nil {
		f.decision, report, err = f.files.refuse(ctx, CommitKindFileOnly, err)
		return report, err
	}
	mutations := f.SnapshotMutations()
	if len(mutations) == 0 {
		f.ClearOverlay()
		return &pythonruntime.SettlementReport{CleanCompletion: true}, nil
	}
	if err := f.files.step(ctx, "preflight"); err != nil {
		f.decision, report, err = f.files.refuse(ctx, CommitKindFileOnly, err)
		return report, err
	}
	dec, report, err := f.files.preflight(ctx, CommitKindFileOnly)
	if err == nil {
		if dec, report, err = f.files.publish(ctx, mutations); dec == nil {
			f.ClearOverlay()
			return failedFileReport(err), err
		}
	}
	f.decision = dec
	return report, err
}
