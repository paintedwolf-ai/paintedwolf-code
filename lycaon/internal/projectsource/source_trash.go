package projectsource

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/desktoptrash"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/sourceeffect"
)

type SourceEffects struct {
	Journal        *SourceMutationJournal
	recovery       *sourceRecovery
	trash          func(context.Context, string) (desktoptrash.Receipt, error)
	trashRestore   func(context.Context, desktoptrash.Receipt, fseffect.Location, func(fseffect.Location, fseffect.Location, string) error) error
	sameFilesystem func(string, string) (bool, error)
	relocate       func(fseffect.Location, fseffect.Location, string) error
}

// SetTrashMover installs the platform adapter before the service starts.
func (s *SourceEffects) SetTrashMover(move func(context.Context, string) (desktoptrash.Receipt, error)) {
	if move != nil {
		s.trash = move
	}
}

// SetSameFilesystem installs the filesystem identity comparator before the service starts.
func (s *SourceEffects) SetSameFilesystem(same func(string, string) (bool, error)) {
	if same != nil {
		s.sameFilesystem = same
	}
}

// canMoveAside reports whether absPath can be renamed into the recovery area.
// It changes nothing: a probe runs before the person decides.
func (s *SourceEffects) canMoveAside(rootPath, absPath string) (bool, error) {
	same := s.sameFilesystem
	if same == nil {
		same = fspath.SameFilesystem
	}
	return same(absPath, nearestExisting(settingsoverlay.RecoveryDir(rootPath)))
}

func nearestExisting(path string) string {
	for {
		if _, err := os.Lstat(path); err == nil {
			return path
		}
		parent := filepath.Dir(path)
		if parent == path {
			return path
		}
		path = parent
	}
}

// prepareRecoveryArea creates the recovery area once a move aside is approved.
func prepareRecoveryArea(rootPath string) error {
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	rel, err := filepath.Rel(filepath.Clean(rootPath), filepath.Clean(settingsoverlay.RecoveryDir(rootPath)))
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		return ErrSourcePathDenied
	}
	if err := root.MkdirAll(rel, 0o700); err != nil {
		return err
	}
	if err := gitrepo.EnsureRecoveryExcluded(rootPath); err != nil {
		slog.Warn("the recovery folder could not be excluded from Git", "error", err)
	}
	return nil
}

func recoverySlotName(id string) string {
	digest := sha256.Sum256([]byte(id))
	return hex.EncodeToString(digest[:])
}

func (s *SourceEffects) applyMutation(ctx context.Context, row *sourceMutationRow) error {
	if err := restoreSourcePublicationMode(&row.Plan); err != nil {
		return err
	}
	switch row.Plan.Kind {
	case "delete":
		return s.applySourceDelete(ctx, row)
	case "restore":
		return s.applySourceRestore(ctx, row)
	case "rename":
		return s.applySourceMove(ctx, row)
	case "copy":
		return s.applySourceCopy(ctx, row)
	case "create":
		return applySourceCreate(ctx, s, row)
	default:
		if err := s.startSourceEffect(ctx, row); err != nil {
			return err
		}
		return applySourceMutation(ctx, &row.Plan)
	}
}

// applySourceDelete selects native recovery or the retained recovery promised by the plan.
func (s *SourceEffects) applySourceDelete(ctx context.Context, row *sourceMutationRow) error {
	plan := &row.Plan
	if plan.NativeTrash != nil {
		return s.applyNativeTrash(ctx, row)
	}
	if !plan.Unrecoverable && plan.RecoveryCount == 0 {
		return ErrSourceRecoveryFailed
	}
	identity, err := fspath.EntryIdentity(plan.AbsPath)
	if os.IsNotExist(err) && plan.DeleteStarted {
		return nil
	}
	if err != nil {
		return err
	}
	if plan.DeleteStarted && !fspath.SameEntryAcrossRestart(plan.DeleteIdentity, identity) {
		return ErrSourceMutationDiverged
	}
	if !plan.DeleteStarted && plan.Unrecoverable && plan.EntryIdentity != "" && !fspath.SameEntryAcrossRestart(plan.EntryIdentity, identity) {
		return ErrSourceMutationDiverged
	}
	resolved, _, err := resolveLifecyclePath(plan.RootPath, plan.Path)
	if err != nil {
		return err
	}
	if resolved != plan.AbsPath {
		return ErrSourceMutationDiverged
	}
	if plan.TreeSHA != "" {
		if plan.Unrecoverable {
			if err := requireRemovalMetadata(ctx, plan.AbsPath, plan.TreeSHA, row.memory); err != nil {
				return err
			}
		} else if err := requireSourceFingerprint(ctx, plan.AbsPath, plan.TreeSHA, row.memory); err != nil {
			return err
		}
	}
	if err := s.startSourceEffect(ctx, row); err != nil {
		return err
	}
	if !plan.DeleteStarted {
		plan.DeleteStarted, plan.DeleteIdentity = true, identity
		if err := s.Journal.update(ctx, row); err != nil {
			return err
		}
	}
	if err := requireSourceIdentity(plan.AbsPath, identity); err != nil {
		return err
	}
	if plan.BaseSHA256 != "" && plan.EntryKind == SourceEntryFile {
		if err := verifySourceFileSHA256(plan.AbsPath, plan.BaseSHA256); err != nil {
			return err
		}
	}
	if plan.TreeSHA != "" {
		if plan.Unrecoverable {
			if err := requireRemovalMetadata(ctx, plan.AbsPath, plan.TreeSHA, row.memory); err != nil {
				return err
			}
		} else if err := requireSourceFingerprint(ctx, plan.AbsPath, plan.TreeSHA, row.memory); err != nil {
			return err
		}
	}
	disposeErr := s.disposeSourceEntry(ctx, plan, identity)
	current, statErr := fspath.EntryIdentity(plan.AbsPath)
	if os.IsNotExist(statErr) || (statErr == nil && !fspath.SameEntryAcrossRestart(identity, current)) {
		if desktoptrash.HasSourceLeftover(disposeErr) {
			return &sourceeffect.AppliedError{OperationID: row.ID, Cause: disposeErr}
		}
		// A concurrent replacement belongs to its writer.
		return nil
	}
	if plan.Disposal == sourceDisposalDiscard {
		if disposeErr == nil {
			disposeErr = fmt.Errorf("removal left the selected item in place")
		}
		return disposeErr
	}
	if disposeErr == nil {
		disposeErr = fmt.Errorf("system trash left the selected item in place")
	}
	return &SourceTrashFailedError{Cause: disposeErr}
}

// Trash receives the original path to retain its restore destination; a
// discarded entry is removed through held descriptors bound to its identity.
func (s *SourceEffects) disposeSourceEntry(ctx context.Context, plan *sourceMutationPlan, identity string) error {
	switch plan.Disposal {
	case sourceDisposalTrash:
		_, err := s.trash(ctx, plan.AbsPath)
		return err
	case sourceDisposalDiscard:
		return fseffect.RemoveTreeGuarded(fseffect.Location{Root: plan.RootPath, Rel: filepath.FromSlash(plan.Path)}, identity)
	default:
		return fmt.Errorf("%w: unknown disposal %q", ErrSourceMutationDiverged, plan.Disposal)
	}
}

// Replay requires the original attached root.
func (s *SourceMutationService) validateLifecycleReplay(ctx context.Context, operationID string, p ProjectSource) error {
	row, found, err := s.Journal.load(ctx, operationID)
	if err != nil {
		return err
	}
	if !found || row.Status == SourceMutationCommitted {
		return nil
	}
	if err := validateSourceHistoryPlan(p, row.Plan); err != nil {
		return fmt.Errorf("%w: %w", ErrSourceMutationDiverged, err)
	}
	return nil
}

func sourceLifecycleKind(kind sourcePlanKind) bool {
	return kind.traits().lifecycle
}

func (s *SourceEffects) startSourceEffect(ctx context.Context, row *sourceMutationRow) error {
	if err := beginSourceEffect(ctx); err != nil {
		return err
	}
	row.Plan.EffectStarted = true
	return s.Journal.update(ctx, row)
}

var ErrSourceTrashUnavailable = errors.New("the item is no longer available in Trash")

// Presence selects native recovery. Absence preserves shipped retained recovery.
type sourceTrashRecovery struct {
	Receipt        desktoptrash.Receipt `json:"receipt"`
	RecoveryKey    string               `json:"recovery_key,omitempty"`
	AllocatedBytes int64                `json:"allocated_bytes,omitempty"`
	SizeMeasured   bool                 `json:"size_measured,omitempty"`
	Reclaiming     bool                 `json:"reclaiming,omitempty"`
	Reclaimed      bool                 `json:"reclaimed,omitempty"`
	PuttingBack    string               `json:"putting_back,omitempty"`
	PutBack        bool                 `json:"put_back,omitempty"`
	// Returning is set before a file that changed during its deletion moves
	// back, so an interrupted return is finished and never taken for a deletion.
	Returning bool `json:"returning,omitempty"`
}

func (s *SourceEffects) applyNativeTrash(ctx context.Context, row *sourceMutationRow) error {
	plan := &row.Plan
	if plan.NativeTrash.Returning {
		return finishReturn(ctx, s, row)
	}
	if row.startedRecoveryMove() {
		return row.verifyRecoveryMove()
	}
	recoveryDir := settingsoverlay.RecoveryDir(plan.RootPath)
	recoverySlot := recoverySlotName(row.ID)
	recoveryPath := filepath.Join(recoveryDir, recoverySlot)
	identity, err := fspath.EntryIdentity(plan.AbsPath)
	if os.IsNotExist(err) && plan.DeleteStarted {
		if !nativeTrashReceiptRecorded(plan) {
			return ErrSourceTrashUnavailable
		}
		return nil
	}
	if err != nil {
		if os.IsNotExist(err) && plan.Disposal == sourceDisposalDiscard {
			return ErrSourceMutationDiverged
		}
		return err
	}
	if !fspath.SameEntryAcrossRestart(plan.EntryIdentity, identity) {
		return ErrSourceMutationDiverged
	}
	resolved, _, err := resolveLifecyclePath(plan.RootPath, plan.Path)
	if err != nil {
		return err
	}
	if resolved != plan.AbsPath {
		return ErrSourceMutationDiverged
	}
	if plan.Disposal == sourceDisposalDiscard {
		if _, err := fspath.EntryIdentity(recoveryPath); err == nil {
			return ErrSourceMutationDiverged
		} else if !os.IsNotExist(err) {
			return err
		}
		same, sameErr := s.canMoveAside(plan.RootPath, plan.AbsPath)
		if sameErr == nil && same {
			sameErr = prepareRecoveryArea(plan.RootPath)
		}
		if sameErr != nil || !same {
			plan.NativeTrash, plan.EntryRecoveryKey, plan.RecoveryID = nil, "", ""
			if sameErr == nil {
				sameErr = errors.ErrUnsupported
			}
			return &sourceeffect.RecoveryUnavailableError{Cause: sameErr}
		}
	}
	if err := s.startSourceEffect(ctx, row); err != nil {
		return err
	}
	plan.DeleteStarted, plan.DeleteIdentity = true, identity
	*plan.NativeTrash = sourceTrashRecovery{RecoveryKey: row.ID}
	if err := s.Journal.update(ctx, row); err != nil {
		return err
	}
	if err := requireSourceIdentity(plan.AbsPath, identity); err != nil {
		plan.NativeTrash, plan.EntryRecoveryKey, plan.RecoveryID = nil, "", ""
		_ = s.Journal.update(context.WithoutCancel(ctx), row)
		return err
	}
	if plan.BaseSHA256 != "" && plan.EntryKind == SourceEntryFile {
		if err := verifySourceFileSHA256(plan.AbsPath, plan.BaseSHA256); err != nil {
			plan.NativeTrash, plan.EntryRecoveryKey, plan.RecoveryID = nil, "", ""
			_ = s.Journal.update(context.WithoutCancel(ctx), row)
			return err
		}
	}
	var receipt desktoptrash.Receipt
	var moveErr error
	if plan.Disposal == sourceDisposalDiscard {
		receipt, moveErr = desktoptrash.MoveTo(ctx, plan.AbsPath, desktoptrash.RecoveryArea(
			fseffect.Location{Root: plan.RootPath, Rel: filepath.FromSlash(plan.Path)},
			identity,
			recoveryDir,
			recoverySlot,
			s.relocate,
		))
	} else {
		move := s.trash
		if move == nil {
			move = func(ctx context.Context, path string) (desktoptrash.Receipt, error) {
				return desktoptrash.MoveTo(ctx, path, desktoptrash.SystemTrash())
			}
		}
		receipt, moveErr = move(ctx, plan.AbsPath)
	}
	if plan.Disposal == sourceDisposalDiscard {
		// Keep the proof returned by MoveTo before either name can become
		// unreadable. A later start can finish verification without moving again.
		if receipt.ValidForHost() {
			plan.NativeTrash.Receipt = receipt
			if err := s.Journal.update(context.WithoutCancel(ctx), row); err != nil {
				return errors.Join(moveErr, err)
			}
		}
		err := row.verifyRecoveryMove()
		if errors.Is(err, ErrSourceRecoveryFailed) {
			if errors.Is(moveErr, fseffect.ErrPostcondition) || os.IsExist(moveErr) {
				return errors.Join(ErrSourceMutationDiverged, moveErr)
			}
			plan.NativeTrash, plan.EntryRecoveryKey, plan.RecoveryID = nil, "", ""
			return &sourceeffect.RecoveryUnavailableError{Cause: errors.Join(err, moveErr, ctx.Err())}
		}
		if err != nil {
			return errors.Join(moveErr, err)
		}
		if moveErr != nil {
			return &sourceeffect.AppliedError{OperationID: row.ID, Cause: moveErr}
		}
		return returnChangedEntry(ctx, s, row)
	}
	plan.NativeTrash.Receipt = receipt
	// Persist the recovery location even if the native service lost its final acknowledgement.
	if err := s.Journal.update(ctx, row); err != nil {
		if moveErr == nil {
			return fseffect.WithOutcome(fseffect.Made, err)
		}
		return fseffect.WithOutcome(fseffect.PerhapsMade, errors.Join(err, moveErr))
	}
	current, statErr := fspath.EntryIdentity(plan.AbsPath)
	if os.IsNotExist(statErr) || (statErr == nil && !fspath.SameEntryAcrossRestart(identity, current)) {
		if desktoptrash.HasSourceLeftover(moveErr) {
			return &sourceeffect.AppliedError{OperationID: row.ID, Cause: moveErr}
		}
		return returnChangedEntry(ctx, s, row)
	}
	if moveErr == nil {
		moveErr = fmt.Errorf("system trash left the selected item in place")
	}
	return &SourceTrashFailedError{Cause: moveErr}
}

// returnChangedEntry puts a moved file back when a save landed between the
// content check and the move. If its path is taken again, the file stays in
// Trash with its receipt.
func returnChangedEntry(ctx context.Context, effects *SourceEffects, row *sourceMutationRow) error {
	plan := &row.Plan
	receipt := plan.NativeTrash.Receipt
	if plan.BaseSHA256 == "" || plan.EntryKind != SourceEntryFile || receipt.Path == "" {
		return nil
	}
	if _, err := os.Lstat(receipt.Path); err != nil {
		return nil //nolint:nilerr // The move is done; an unreadable Trash cannot disprove the content checked before it.
	}
	if err := verifySourceFileSHA256(receipt.Path, plan.BaseSHA256); !errors.Is(err, ErrSourceWriteConflict) {
		return nil
	}
	plan.NativeTrash.Returning = true
	if err := effects.Journal.update(context.WithoutCancel(ctx), row); err != nil {
		return keepChangedEntry(row, err)
	}
	return finishReturn(ctx, effects, row)
}

// finishReturn completes a recorded return, also after an interruption. An
// entry that has left Trash was returned already: whatever its path holds now
// is the work of a later writer.
func finishReturn(ctx context.Context, effects *SourceEffects, row *sourceMutationRow) error {
	plan := &row.Plan
	receipt := plan.NativeTrash.Receipt
	held, err := fspath.EntryIdentity(receipt.Path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	var incomplete error
	if err == nil && (receipt.Identity == "" || fspath.SameEntryAcrossRestart(receipt.Identity, held)) {
		restore := effects.trashRestore
		if restore == nil {
			restore = desktoptrash.RestoreWith
		}
		var relocate func(fseffect.Location, fseffect.Location, string) error
		if plan.Disposal == sourceDisposalDiscard {
			relocate = effects.relocate
		}
		destination := fseffect.Location{Root: plan.RootPath, Rel: filepath.FromSlash(plan.Path)}
		incomplete = restore(context.WithoutCancel(ctx), receipt, destination, relocate)
		if incomplete != nil && !publicationCommitted(incomplete) && !desktoptrash.HasSourceLeftover(incomplete) {
			return keepChangedEntry(row, incomplete)
		}
	}
	plan.NativeTrash, plan.EntryRecoveryKey, plan.RecoveryID = nil, "", ""
	plan.DeleteStarted, plan.DeleteIdentity = false, ""
	return &deleteRefused{errors.Join(ErrSourceWriteConflict, incomplete)}
}

// keepChangedEntry settles the deletion with the changed file in Trash.
func keepChangedEntry(row *sourceMutationRow, cause error) error {
	row.Plan.NativeTrash.Returning = false
	return &sourceeffect.AppliedError{OperationID: row.ID, Cause: fmt.Errorf(
		"%w: the file changed while it was being deleted and is kept at %s: %w", ErrSourceWriteConflict, row.Plan.NativeTrash.Receipt.Path, cause)}
}

// deleteRefused ends a deletion whose changed file is back at its path.
type deleteRefused struct{ error }

func (e *deleteRefused) Unwrap() error { return e.error }

func (s *SourceEffects) restoreNativeTrash(ctx context.Context, row *sourceMutationRow) error {
	plan := &row.Plan
	if plan.NativeTrash == nil || plan.NativeTrash.Reclaiming || plan.NativeTrash.Reclaimed {
		return ErrSourceTrashUnavailable
	}
	if usesRecoveryMove(plan) && plan.EffectStarted {
		// Replay verifies publication. Never relocate a reused slot.
		return requireSourceIdentity(plan.AbsPath, plan.DestinationIdentity)
	}
	if _, err := os.Lstat(plan.AbsPath); err == nil {
		if !plan.EffectStarted {
			return ErrSourceExists
		}
		return requireSourceIdentity(plan.AbsPath, plan.DestinationIdentity)
	} else if !os.IsNotExist(err) {
		return err
	}
	plan.DestinationIdentity = plan.NativeTrash.Receipt.Identity
	var kept bool
	if usesRecoveryMove(plan) {
		if err := beginSourceEffect(ctx); err != nil {
			return err
		}
		var err error
		kept, err = s.Journal.recordRestoreStep(ctx, row, startRestore)
		if err != nil {
			return err
		}
	} else if err := s.startSourceEffect(ctx, row); err != nil {
		return err
	}
	destination := fseffect.Location{Root: plan.RootPath, Rel: filepath.FromSlash(plan.Path)}
	var relocate func(fseffect.Location, fseffect.Location, string) error
	if plan.Disposal == sourceDisposalDiscard {
		relocate = s.relocate
	}
	restore := s.trashRestore
	if restore == nil {
		restore = desktoptrash.RestoreWith
	}
	err := restore(ctx, plan.NativeTrash.Receipt, destination, relocate)
	if errors.Is(err, desktoptrash.ErrUnavailable) {
		return fmt.Errorf("%w: %w", ErrSourceTrashUnavailable, err)
	}
	if err != nil && desktoptrash.HasSourceLeftover(err) {
		if identity, idErr := fspath.EntryIdentity(plan.AbsPath); idErr == nil {
			plan.DestinationIdentity = identity
			_ = s.Journal.update(ctx, row)
		}
		return &sourceeffect.AppliedError{OperationID: row.ID, Cause: err}
	}
	if err != nil {
		current, currentErr := fspath.EntryIdentity(plan.NativeTrash.Receipt.Path)
		published, publishedErr := fspath.EntryIdentity(plan.AbsPath)
		if publishedErr == nil && fspath.SameEntryAcrossRestart(plan.DestinationIdentity, published) && (os.IsNotExist(currentErr) || (currentErr == nil && !fspath.SameEntryAcrossRestart(plan.DestinationIdentity, current))) {
			return &sourceeffect.AppliedError{OperationID: row.ID, Cause: err}
		}
		if plan.Disposal != sourceDisposalDiscard {
			return err
		}
		if errors.Is(err, fseffect.ErrPostcondition) || os.IsExist(err) {
			return errors.Join(ErrSourceMutationDiverged, err)
		}
		// A previous attempt or a post-rename failure can leave a new
		// hard link at the same name. Matching identity alone is insufficient.
		var afterRename *fseffect.PublicationError
		if kept && !isSourceDivergence(err) && !errors.As(err, &afterRename) &&
			currentErr == nil && fspath.SameEntryAcrossRestart(plan.DestinationIdentity, current) && os.IsNotExist(publishedErr) {
			return &restoreRefused{err}
		}
	}
	if err != nil {
		return err
	}
	identity, err := fspath.EntryIdentity(plan.AbsPath)
	if err != nil {
		return err
	}
	plan.DestinationIdentity = identity
	return s.Journal.update(ctx, row)
}

// A completed native move needs its acknowledged location before recovery can promise Undo.
func nativeTrashReceiptRecorded(plan *sourceMutationPlan) bool {
	if plan == nil || plan.NativeTrash == nil {
		return false
	}
	return plan.NativeTrash.Receipt.ValidForHost()
}
