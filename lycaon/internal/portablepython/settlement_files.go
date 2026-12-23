package portablepython

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
)

// fileSettlement makes the file changes of a program, whether it changed
// databases too or was stopped before, and refuses a settlement before anything
// is changed. overlay is nil when another program staged the changes.
type fileSettlement struct {
	documents           pythondocuments.DocumentStore
	overlay             *pythondocuments.OverlayAdapter
	execID              string
	scope               SettlementScope
	settlements         *SettlementStore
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
	return dec, dec.FileReport, errors.Join(err, f.settlements.Save(ctx, *dec))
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
	return dec, report, errors.Join(err, f.settlements.Save(ctx, *dec))
}

// publish saves the changes and makes them. It returns no decision when they
// could not be saved: then nothing has changed and nothing is pending.
func (f fileSettlement) publish(ctx context.Context, changes []pythondocuments.StagedFileMutation) (*SettlementDecision, *pythonruntime.SettlementReport, error) {
	dec := f.decision(CommitKindFileOnly, DatabaseOverlayPending)
	if err := f.settlements.Begin(ctx, *dec, changes); err != nil {
		return nil, nil, err
	}
	return f.finish(ctx, dec, newSettlementSteps(changes))
}

// finish makes the saved changes one by one and saves the end. dec stays
// pending when that end could not be saved.
func (f fileSettlement) finish(ctx context.Context, dec *SettlementDecision, steps []settlementStep) (*SettlementDecision, *pythonruntime.SettlementReport, error) {
	if f.overlay != nil {
		defer f.overlay.ClearOverlay()
	}
	if err := f.step(ctx, "overlay_publish"); err != nil {
		return dec, failedFileReport(err), err
	}
	report, err := f.makeChanges(ctx, dec.ExecutionID, steps)
	end := *dec
	end.FileReport = report
	if err == nil {
		end.Decision = DatabasePublished
		end.CommittedSteps = appendUniqueStep(slices.Clone(end.CommittedSteps), "overlay_publish")
	} else {
		end.endFileChanges(err)
	}
	if saveErr := f.settlements.Save(ctx, end); saveErr != nil {
		return dec, report, &settlementPersistenceError{op: "save the end of the file changes", err: saveErr, during: err}
	}
	return &end, report, err
}

// makeChanges makes each change that is not finished yet and records it. A
// stop at any point leaves a record that tells what was made.
func (f fileSettlement) makeChanges(ctx context.Context, execID string, steps []settlementStep) (*pythonruntime.SettlementReport, error) {
	if f.documents == nil {
		err := errors.New("file changes have no document store")
		return failedFileReport(err), err
	}
	if len(steps) == 0 {
		err := fmt.Errorf("pending settlement %q has no file changes", execID)
		return failedFileReport(err), err
	}
	known := make(map[string]pythondocuments.DocumentRevision)
	changes := make([]pythondocuments.StagedFileMutation, len(steps))
	for i, step := range steps {
		changes[i] = step.change
		maps.Copy(known, step.expected)
	}
	expected := pythondocuments.ExpectRevisions(f.documents, f.overlay, changes, known)
	report := &pythonruntime.SettlementReport{CleanCompletion: true}
	for i := range steps {
		step := &steps[i]
		if step.finished {
			report.Published = append(report.Published, *step.published)
			continue
		}
		if err := f.makeChange(ctx, execID, i, step, expected, report); err != nil {
			report.CleanCompletion = false
			report.PartialFailure, report.PartialFailureError = err, err.Error()
			return report, err
		}
	}
	return report, nil
}

func (f fileSettlement) makeChange(ctx context.Context, execID string, position int, step *settlementStep, expected *pythondocuments.ExpectedRevisions, report *pythonruntime.SettlementReport) error {
	change := step.change
	name := hookStepKey(change)
	if err := f.step(ctx, "overlay_mutation:"+name); err != nil {
		return err
	}
	change.OperationID = pythondocuments.OperationIdentity(execID, change.Operation, change.Target, change.Source)
	change, landing := expected.Begin(ctx, change)
	ledger := &stepLedger{store: f.settlements, executionID: execID, position: position, step: step, landing: landing}
	recorded, keepsParts := f.documents.(interface {
		SetOperationLedger(pythondocuments.OperationLedger)
	})
	if keepsParts {
		recorded.SetOperationLedger(ledger)
	}
	made, committed, err := pythondocuments.PublishStagedMutation(context.WithoutCancel(ctx), f.documents, f.overlay, change)
	report.Published = append(report.Published, made.Published...)
	report.Conflicts = append(report.Conflicts, made.Conflicts...)
	next := *step
	if len(made.Published) > 0 {
		next.published = &made.Published[0]
	}
	if err != nil {
		if next.published != nil {
			err = errors.Join(err, ledger.save(ctx, next))
		}
		return err
	}
	if next.published == nil {
		return fmt.Errorf("file change %s returned no committed revision", name)
	}
	if err := f.step(ctx, "overlay_mutation_before_save:"+name); err != nil {
		return err
	}
	if !keepsParts {
		next.expect(landing.Folders(ctx))
	}
	next.expect(landing.Target(committed))
	next.finished = true
	if err := ledger.save(ctx, next); err != nil {
		return err
	}
	return f.step(ctx, "overlay_mutation_after:"+name)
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
