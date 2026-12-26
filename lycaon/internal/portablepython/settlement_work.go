package portablepython

import (
	"context"
	"errors"
	"maps"
	"path"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// settlementWork makes the changes of a record that says they go through. A
// program and the engine after a stop use it alike.
type settlementWork struct {
	store *SettlementStore
	// place puts one prepared database in place. Without it, databases wait.
	place func(ctx context.Context, image shell.PreparedImage) error
	// documents makes the file changes. Without it, files wait.
	documents pythondocuments.DocumentStore
	// rootState classifies each step's folder when resuming after a stop.
	rootState func(rootID string) SettlementRootState
	// overlay is nil once the program that staged the changes is gone.
	overlay *pythondocuments.OverlayAdapter
}

// finish makes every change that has not ended and saves what became of all. A
// failure of one change never stops the others. The error is a record that could
// not be saved: then the settlement is finished later from what is recorded.
func (w settlementWork) finish(ctx context.Context, record *SettlementRecord, steps []settlementStep) error {
	ctx = context.WithoutCancel(ctx)
	first := w.placeRoots(ctx, record, func(RecordedRoot) bool { return w.place != nil })
	failed, unsaved := w.makeChanges(ctx, record.ExecutionID, steps)
	if first == nil {
		first = failed
	}
	return errors.Join(unsaved, w.end(ctx, record, steps, errors.Join(first, unsaved)))
}

// end saves what the record says now. first is the failure that a result
// reports.
func (w settlementWork) end(ctx context.Context, record *SettlementRecord, steps []settlementStep, first error) error {
	record.Files = reportSteps(steps)
	record.settle(openSteps(steps))
	if first != nil {
		record.Files.PartialFailure, record.Files.PartialFailureError = first, first.Error()
	}
	return w.store.Save(ctx, *record)
}

// placeRoots puts the selected databases in place. One that cannot be locked or
// written now stays decided, and is placed before anything reads it.
func (w settlementWork) placeRoots(ctx context.Context, record *SettlementRecord, selected func(RecordedRoot) bool) (failed error) {
	for i := range record.Roots {
		root := &record.Roots[i]
		if root.Outcome != DatabaseDecided || !selected(*root) {
			continue
		}
		err := w.place(ctx, root.Image)
		switch {
		case err == nil:
			root.Outcome, root.Reason = DatabasePublished, ""
		case errors.Is(err, shell.ErrReplaced):
			root.Outcome, root.Reason = DatabaseIncomplete, DatabaseReplacedReason
		default:
			root.Reason = string(shell.Kind(err))
			failed = errors.Join(failed, err)
		}
	}
	return failed
}

// makeChanges returns the first change that failed, and separately the error of
// a record that could not be saved, after which nothing more is changed.
func (w settlementWork) makeChanges(ctx context.Context, execution string, steps []settlementStep) (first, unsaved error) {
	if w.documents == nil {
		return nil, nil
	}
	known := make(map[string]pythondocuments.DocumentRevision)
	changes := make([]pythondocuments.StagedFileMutation, len(steps))
	for i, step := range steps {
		changes[i] = step.change
		maps.Copy(known, step.expected)
	}
	expected := pythondocuments.ExpectRevisions(w.documents, w.overlay, changes, known)
	for i := range steps {
		if steps[i].finished {
			continue
		}
		switch w.stepRootState(steps[i].change) {
		case SettlementRootGone:
			if err := w.giveUpStep(ctx, execution, i, steps); err != nil {
				return first, err
			}
			continue
		case SettlementRootUnavailable:
			continue
		case SettlementRootReady:
		}
		failed, unsaved := w.makeChange(ctx, execution, i, steps, expected)
		if first == nil {
			first = failed
		}
		if unsaved != nil {
			return first, unsaved
		}
	}
	return first, nil
}

func (w settlementWork) stepRootState(change pythondocuments.StagedFileMutation) SettlementRootState {
	if w.rootState == nil {
		return SettlementRootReady
	}
	state := SettlementRootReady
	check := func(rootID string) {
		if rootID == "" {
			return
		}
		switch w.rootState(rootID) {
		case SettlementRootGone:
			state = SettlementRootGone
		case SettlementRootUnavailable:
			if state != SettlementRootGone {
				state = SettlementRootUnavailable
			}
		case SettlementRootReady:
		}
	}
	check(change.Target.RootID)
	if change.Source != nil {
		check(change.Source.RootID)
	}
	return state
}

func (w settlementWork) makeChange(ctx context.Context, execution string, position int, steps []settlementStep, expected *pythondocuments.ExpectedRevisions) (failed, unsaved error) {
	step := &steps[position]
	change := step.change
	change.OperationID = pythondocuments.OperationIdentity(execution, change.Operation, change.Target, change.Source)
	change, landing := expected.Begin(ctx, change)
	ledger := &stepLedger{store: w.store, executionID: execution, position: position, step: step, landing: landing}
	if dependsOnFailed(change, steps[:position]) {
		next := *step
		next.failure, next.finished = &stepFailure{Reason: pythonruntime.FileChangeDependent}, true
		return nil, ledger.save(ctx, next)
	}
	w.documents.SetOperationLedger(ledger)
	made, committed, err := pythondocuments.PublishStagedMutation(ctx, w.documents, w.overlay, change)
	if ledger.unsaved != nil {
		return nil, ledger.unsaved
	}
	next := *step
	if len(made.Published) > 0 {
		next.published = &made.Published[0]
		next.expect(landing.Entries(committed, err == nil))
	}
	var held *pythondocuments.UnsavedEditError
	if errors.As(err, &held) {
		next.published = nil
	}
	if err != nil {
		next.failure = describeFailure(err)
	}
	next.finished = true
	return err, ledger.save(ctx, next)
}

// giveUp ends the changes that nothing can make any more. One that had begun
// may have been made.
func (w settlementWork) giveUp(ctx context.Context, execution string, steps []settlementStep) error {
	for i := range steps {
		if steps[i].finished {
			continue
		}
		if err := w.giveUpStep(ctx, execution, i, steps); err != nil {
			return err
		}
	}
	return nil
}

func (w settlementWork) giveUpStep(ctx context.Context, execution string, position int, steps []settlementStep) error {
	next := steps[position]
	next.failure, next.finished = &stepFailure{Reason: pythonruntime.FileChangeFailed}, true
	for _, operation := range next.operations {
		if operation.Status == pythondocuments.OperationPending {
			next.failure = &stepFailure{Reason: pythonruntime.FileChangeUnresolved}
		}
	}
	ledger := &stepLedger{store: w.store, executionID: execution, position: position, step: &steps[position]}
	return ledger.save(ctx, next)
}

func describeFailure(err error) *stepFailure {
	var conflict *pythondocuments.RevisionConflictError
	var refused *toolrejection.ChangeRefused
	var unresolved *pythondocuments.OperationOutcomeUnresolvedError
	var unsaved *pythondocuments.UnsavedEditError
	switch {
	case errors.As(err, &unsaved) && unsaved.ChangedOutside:
		return &stepFailure{Reason: pythonruntime.FileChangeUnmerged}
	case errors.As(err, &unsaved):
		return &stepFailure{Reason: pythonruntime.FileChangeUnsaved}
	case errors.As(err, &conflict):
		return &stepFailure{Reason: pythonruntime.FileChangeConflict, Conflict: &conflict.Conflict}
	case errors.As(err, &refused):
		return &stepFailure{Reason: pythonruntime.FileChangeRefused}
	case errors.As(err, &unresolved):
		return &stepFailure{Reason: pythonruntime.FileChangeUnresolved}
	}
	return &stepFailure{Reason: pythonruntime.FileChangeFailed}
}

// dependsOnFailed reports whether an earlier change that was not made concerns
// the same entry, a folder that holds this one, or something inside it. Making
// this change could then lose what the earlier one was to keep.
func dependsOnFailed(change pythondocuments.StagedFileMutation, earlier []settlementStep) bool {
	for _, step := range earlier {
		if step.failure == nil {
			continue
		}
		for _, mine := range entries(change) {
			for _, theirs := range entries(step.change) {
				if within(mine, theirs) || within(theirs, mine) {
					return true
				}
			}
		}
	}
	return false
}

func entries(change pythondocuments.StagedFileMutation) []pythonruntime.CanonicalTarget {
	if change.Source == nil {
		return []pythonruntime.CanonicalTarget{change.Target}
	}
	return []pythonruntime.CanonicalTarget{change.Target, *change.Source}
}

// within ignores letter case. A volume may do so too, and a change that was not
// made because of a false match is still named.
func within(entry, folder pythonruntime.CanonicalTarget) bool {
	if entry.RootID != folder.RootID || entry.Branch != folder.Branch {
		return false
	}
	inner, outer := strings.ToLower(path.Clean(entry.RelPath)), strings.ToLower(path.Clean(folder.RelPath))
	return outer == "." || inner == outer || strings.HasPrefix(inner, outer+"/")
}
