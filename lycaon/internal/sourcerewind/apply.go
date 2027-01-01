package sourcerewind

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/sourceeffect"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/pkg/api"
)

// Apply persists a progress marker on both sides of each source mutation. A
// failure after a source receipt is committed remains recoverable by that ID.
func (s *Service) Apply(ctx context.Context, p *project.Project, o *Operation, save func() error) error {
	if err := o.ValidateWorkspace(p); err != nil {
		return err
	}
	fresh := o.Phase == PhasePrepared
	run := func() (err error) {
		defer func() {
			if value := recover(); value != nil {
				err = fmt.Errorf("panic applying source rewind: %v", value)
			}
			if err != nil {
				err = errors.Join(err, s.Rollback(ctx, o, save))
			}
		}()
		return s.apply(ctx, o, save)
	}
	if s.Documents != nil {
		if fresh {
			return s.Documents.WithSourceRewind(ctx, p, o.Selection(), run)
		}
		return s.Documents.RecoverSourceRewind(ctx, p, o.Selection(), run)
	}
	return run()
}

func (s *Service) RollbackProject(ctx context.Context, p *project.Project, o *Operation, save func() error) error {
	if o.Phase == PhasePrepared && o.Applied == 0 && !o.Pending {
		return s.Rollback(ctx, o, save)
	}
	if err := o.ValidateWorkspace(p); err != nil {
		return err
	}
	run := func() error { return s.Rollback(ctx, o, save) }
	if s.Documents != nil {
		return s.Documents.RollbackSourceRewind(ctx, p, o.Selection(), run)
	}
	return run()
}

func (s *Service) apply(ctx context.Context, o *Operation, save func() error) error {
	if o.Phase == PhaseFilesApplied {
		return nil
	}
	recovering := o.Phase == PhaseApplying
	if o.Phase == PhasePrepared {
		// Validate the whole plan once more before the first mutation.
		for i, f := range o.Files {
			if err := errors.Join(f.step(false).require(fseffect.StepUntouched), o.checkFolders(i)); err != nil {
				return err
			}
		}
	}
	o.Phase = PhaseApplying
	if err := save(); err != nil {
		return err
	}
	for o.Applied < len(o.Files) {
		i := o.Applied
		o.Pending = true
		if err := save(); err != nil {
			return err
		}
		if err := s.applyFile(ctx, o, i, false, recovering, save); err != nil {
			return err
		}
		o.Applied++
		o.Pending = false
		o.StepAttempt = 0
		if err := save(); err != nil {
			return err
		}
	}
	o.Phase = PhaseFilesApplied
	return save()
}

// Rollback compensates only paths matching this operation's recorded states.
func (s *Service) Rollback(ctx context.Context, o *Operation, save func() error) error {
	ctx = context.WithoutCancel(ctx)
	recoveringRollback := o.Phase == PhaseRollingBack
	if o.Pending && o.Applied < len(o.Files) {
		stand, err := s.standing(ctx, o, o.Applied, false)
		if err != nil {
			return err
		}
		if stand.state == fseffect.StepDone {
			o.Applied++
		} else if err := errors.Join(o.Files[o.Applied].step(false).takeBack(stand.state), o.Files[o.Applied].ensureFolders(o.Files[o.Applied].Expected)); err != nil {
			return err
		}
		o.Pending = false
		o.StepAttempt = 0
		if err := save(); err != nil {
			return err
		}
	}
	o.Phase = PhaseRollingBack
	if err := save(); err != nil {
		return err
	}
	for o.Applied > 0 {
		if err := s.applyFile(ctx, o, o.Applied-1, true, recoveringRollback, save); err != nil {
			return err
		}
		o.Applied--
		o.StepAttempt = 0
		if err := save(); err != nil {
			return err
		}
	}
	o.Phase = PhaseRolledBack
	return save()
}

func entryKindOf(v sourceledger.RestorableVersion) string {
	if v.State == api.SourceVersionStateLink {
		return sourceledger.EntryKindLink
	}
	return sourceledger.EntryKindFile
}

func buildFileEffect(o *Operation, index int, reverse bool, stepAttempt int) (sourceeffect.Plan, error) {
	f := o.Files[index]
	before, after := f.step(reverse).before, f.step(reverse).after
	cause := sourceledger.CauseSessionRewind
	if reverse {
		cause = sourceledger.CauseSessionRewindRollback
	}
	op := api.SourceChangeOpWrite
	if before.State == api.SourceVersionStateAbsent {
		op = api.SourceChangeOpCreate
	}
	if after.State == api.SourceVersionStateAbsent {
		op = api.SourceChangeOpDelete
	}
	if before.Path != after.Path {
		op = api.SourceChangeOpRename
	}
	// History keeps the kind the step leaves behind, or the kind it deletes.
	entryKind, beforeKind, changeClass := entryKindOf(after), "", ""
	if after.State == api.SourceVersionStateAbsent {
		entryKind = entryKindOf(before)
	} else if before.State != api.SourceVersionStateAbsent && entryKindOf(before) != entryKind {
		beforeKind = entryKindOf(before)
		if op == api.SourceChangeOpWrite {
			changeClass = sourceledger.ChangeClassSymlinkReplace
		}
	}
	idSeed := fmt.Sprintf("%s/%s/%d", o.AttemptID, cause, index)
	if stepAttempt > 0 {
		idSeed = fmt.Sprintf("%s/%d", idSeed, stepAttempt)
	}
	operationID := uuid.NewSHA1(uuid.NameSpaceOID, []byte(idSeed)).String()
	loc, err := location(f.RootPath, after.Path)
	if err != nil {
		return sourceeffect.Plan{}, err
	}
	effect := sourceeffect.Plan{
		Record: sourceledger.RecordInput{
			RecordLocation: sourceledger.RecordLocation{RootID: after.RootID, Path: after.Path, EntryKind: entryKind}, ProjectID: o.ProjectID, BranchID: f.BranchID,
			FileID: f.FileID, DerivedFromVersionID: after.ID,
			Op: op, Origin: api.SourceChangeOriginUser, PersonID: o.PersonID, OperationID: operationID,
			BatchID: o.AttemptID, Cause: cause, ChangeClass: changeClass, Before: before.Content, After: after.Content,
			BeforeSHA256: before.SHA256, AfterSHA256: after.SHA256},
		Change: sourcefeed.Change{ProjectID: o.ProjectID, WorkspaceID: o.WorkspaceID, WorkspaceKind: api.SourceWorkspaceKindProject,
			RootID: after.RootID, Path: after.Path, Op: op, Origin: api.SourceChangeOriginUser,
			AfterSHA256: after.SHA256, AbsPath: filepath.Join(f.RootPath, filepath.FromSlash(after.Path))}, Target: loc,
		BeforeEntryKind: beforeKind,
	}
	if op == api.SourceChangeOpRename {
		effect.Record.FromRootID = before.RootID
		effect.Record.FromPath = before.Path
		effect.Change.FromPath = before.Path
		effect.Change.FromAbsPath = filepath.Join(f.RootPath, filepath.FromSlash(before.Path))
		effect.From = fseffect.Location{Root: f.RootPath, Rel: filepath.FromSlash(before.Path)}
	}
	return effect, nil
}

// stepStanding is where one step stands after its journal and disk are compared.
type stepStanding struct {
	state fseffect.StepState
	// attemptUsed means the current attempt already has a journal row.
	attemptUsed bool
}

// standing is the only place that decides whether a step was applied, never
// started or stopped half way. Any other combination stops the rewind.
func (s *Service) standing(ctx context.Context, o *Operation, index int, reverse bool) (stepStanding, error) {
	// Inspecting settles an interrupted row, so the disk is read afterwards.
	receipt, attemptUsed, err := s.lastReceipt(ctx, o, index, reverse)
	if err != nil {
		return stepStanding{}, err
	}
	step := o.Files[index].step(reverse)
	view := step.look()
	stand := stepStanding{state: view.State, attemptUsed: attemptUsed}
	switch receipt {
	case sourceeffect.EffectReceiptCommitted:
		if view.State == fseffect.StepDone {
			return stand, nil
		}
	case sourceeffect.EffectReceiptUnapplied:
		if view.State == fseffect.StepUntouched || view.State == fseffect.StepBothNames || view.State == fseffect.StepRenamed {
			return stand, nil
		}
	case sourceeffect.EffectReceiptFailed, sourceeffect.EffectReceiptNotFound:
		// This step wrote nothing, so a file at the new name is someone else's.
		if view.State == fseffect.StepUntouched || view.State == fseffect.StepBothNames {
			stand.state = fseffect.StepUntouched
			return stand, nil
		}
	}
	return stepStanding{}, fmt.Errorf("step %d with receipt %s: %w", index, receipt, step.unexpected(view))
}

// lastReceipt finds the newest attempt with a journal row. A stop can fall
// between saving the next attempt number and preparing its row.
func (s *Service) lastReceipt(ctx context.Context, o *Operation, index int, reverse bool) (sourceeffect.EffectReceiptStatus, bool, error) {
	for attempt := o.StepAttempt; ; attempt-- {
		effect, err := buildFileEffect(o, index, reverse, attempt)
		if err != nil {
			return "", false, err
		}
		receipt, err := s.Mutations.InspectEffectReceipt(ctx, effect)
		if err != nil {
			return "", false, err
		}
		found := receipt != sourceeffect.EffectReceiptNotFound
		if found || attempt == 0 {
			return receipt, found && attempt == o.StepAttempt, nil
		}
	}
}

func (s *Service) applyFile(ctx context.Context, o *Operation, index int, reverse bool, recovering bool, save func() error) error {
	from := fseffect.StepUntouched
	if recovering {
		stand, err := s.standing(ctx, o, index, reverse)
		if err != nil {
			return err
		}
		if stand.state == fseffect.StepDone {
			return o.Files[index].ensureFolders(o.Files[index].step(reverse).after)
		}
		from = stand.state
		if stand.attemptUsed {
			o.StepAttempt++
			if err := save(); err != nil {
				return err
			}
		}
	}
	effect, err := buildFileEffect(o, index, reverse, o.StepAttempt)
	if err != nil {
		return err
	}
	if err := o.clearFolders(index, reverse); err != nil {
		return err
	}
	pending, err := s.Mutations.PrepareEffect(ctx, effect)
	if err != nil {
		return err
	}
	pub, applyErr := o.Files[index].step(reverse).run(from)
	finishErr := pending.Finish(ctx, &pub, applyErr)
	if applyErr == nil && finishErr == nil {
		return o.Files[index].ensureFolders(o.Files[index].step(reverse).after)
	}
	if !reverse && pub == fseffect.PublicationNotCommitted {
		if err := o.Files[index].ensureFolders(o.Files[index].step(reverse).before); err != nil {
			return errors.Join(applyErr, finishErr, err)
		}
		o.Pending = false
		o.StepAttempt = 0
		finishErr = errors.Join(finishErr, save())
	}
	return errors.Join(applyErr, finishErr)
}

// Verify confirms that every step is complete, including that old names are gone.
func (o *Operation) Verify() error {
	for i, f := range o.Files {
		// The name of a file that left the folder now leads through the entry
		// that took the folder's place.
		if f.Target.State == api.SourceVersionStateAbsent && slices.ContainsFunc(o.Files[i+1:], func(above File) bool {
			return above.RootPath == f.RootPath && len(above.Folders) > 0 && below(above.Target.Path, f.Target.Path)
		}) {
			continue
		}
		if err := f.step(false).require(fseffect.StepDone); err != nil {
			return err
		}
	}
	return nil
}
