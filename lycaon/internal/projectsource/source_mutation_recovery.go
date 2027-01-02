package projectsource

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/desktoptrash"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/sourceeffect"
)

// Recover completes pending filesystem and ledger phases before requests are served.
func (s *SourceMutationService) Recover(ctx context.Context) error {
	memory, err := newSourceOperationMemory()
	if err != nil {
		return err
	}

	if s == nil {
		return nil
	}
	rows, err := s.Journal.pending(ctx)
	if err != nil {
		return err
	}
	recoveryErr := bootrecovery.Each(ctx, "source mutation", rows,
		func(row *sourceMutationRow) string { return row.ID },
		func(ctx context.Context, row *sourceMutationRow) error {
			return s.recoverOne(ctx, row, memory)
		},
	)
	scheduleReclamation(s)
	return errors.Join(recoveryErr, s.WaitReclamation(ctx))
}

func (s *SourceMutationService) recoverOne(ctx context.Context, row *sourceMutationRow, memory sourceeffect.Memory) error {
	s.History.policyMu.RLock()
	defer s.History.policyMu.RUnlock()
	unlock, err := s.operationLocks.Acquire(ctx, row.ID)
	if err != nil {
		return err
	}
	defer unlock()
	s.recovery.lifecycle.RLock()
	defer s.recovery.lifecycle.RUnlock()

	// The row may change while recovery waits for the operation lock.
	current, found, err := s.Journal.load(ctx, row.ID)
	if err != nil {
		return err
	}
	if !found || !current.Status.IsInFlight() {
		return nil
	}
	current.memory = memory
	if current.Plan.AgentEffect != nil {
		return s.recoverAgentEffect(ctx, current)
	}
	if err := restoreSourcePublicationMode(&current.Plan); err != nil {
		if !isSourceDivergence(err) && !fspath.Gone(err) {
			return err
		}
		current.Status, current.Error = SourceMutationFailed, s.finishSourcePreparationFailure(ctx, current, err).Error()
		return s.Journal.update(ctx, current)
	}
	if current.Status == SourceMutationPrepared && current.Plan.CrossVolume && current.Plan.HoldStarted {
		holdExists, statErr := sourcePathExists(current.Plan.HoldAbs)
		if statErr != nil {
			return statErr
		}
		if holdExists {
			var applied *sourceeffect.AppliedError
			if err := s.Effects.publishSourceMove(ctx, current); err != nil && !errors.As(err, &applied) {
				if !isSourceDivergence(err) {
					return err
				}
				current.Status, current.Error = SourceMutationFailed, err.Error()
				return s.Journal.update(ctx, current)
			}
		}
	}
	if current.Status == SourceMutationPrepared && sourceLifecycleKind(current.Plan.Kind) && !current.startedRecoveryMove() {
		applied, verifyErr := preparedMutationApplied(ctx, &current.Plan, memory)
		if verifyErr != nil {
			return verifyErr
		}
		if applied && (current.Plan.Kind == "delete" || current.Plan.Kind == "restore") && current.Plan.NativeTrash != nil && !nativeTrashReceiptRecorded(&current.Plan) {
			current.Status, current.Error = SourceMutationFailed, "Native Trash did not acknowledge a recovery receipt before interruption. Automatic Undo is unavailable; recover the item through system Trash."
			return s.Journal.update(ctx, current)
		}
		if !applied {
			current.Status, current.Error = SourceMutationFailed, "File operation was interrupted before completion. Retry explicitly to continue."
			if err := s.cancelSourcePreparation(ctx, current); err != nil {
				current.Error = fmt.Sprintf("%s Temporary data cleanup: %v", current.Error, err)
			}
			return s.Journal.update(ctx, current)
		}
		current.Status = SourceMutationFileApplied
		if err := s.Journal.update(ctx, current); err != nil {
			return err
		}
		return s.settlement.commit(ctx, current)
	}
	if _, err = s.resume(ctx, current); err == nil {
		return nil
	}
	// A failed operation may have settled, but resume can also fail to
	// persist that decision. Only the journal distinguishes the two.
	stored, found, readErr := s.Journal.load(ctx, row.ID)
	if readErr != nil {
		return errors.Join(err, readErr)
	}
	if !found {
		return errors.Join(err, fmt.Errorf("source mutation %s missing after recovery", row.ID))
	}
	if stored.Status.IsInFlight() {
		return err
	}
	slog.WarnContext(ctx, "source mutation settled during recovery", "operation_id", stored.ID, "status", stored.Status, "err", err)
	return nil
}

// preparedMutationApplied reports whether an interrupted lifecycle mutation
// already took effect on disk, propagating unreadable path errors so recovery
// leaves the journal entry open.
func preparedMutationApplied(ctx context.Context, plan *sourceMutationPlan, memory sourceeffect.Memory) (bool, error) {
	applied := false
	if plan.EffectStarted {
		verifyErr := verifySourceMutationApplied(ctx, plan, memory)
		if verifyErr != nil && !isSourceDivergence(verifyErr) && !fspath.Gone(verifyErr) {
			return false, verifyErr
		}
		// Without the identity of its entry, a create cannot claim the one it finds.
		applied = verifyErr == nil && (plan.Kind != "create" || plan.DestinationIdentity != "")
	}
	if plan.Kind == "delete" {
		identity, statErr := fspath.EntryIdentity(plan.AbsPath)
		if statErr != nil && !fspath.Gone(statErr) {
			return false, statErr
		}
		applied = plan.DeleteStarted && (fspath.Gone(statErr) || (statErr == nil && !fspath.SameEntryAcrossRestart(plan.DeleteIdentity, identity)))
	}
	return applied, nil
}

// startedRecoveryMove reports a deletion that only its two names can settle: a
// started move into the recovery area, or the return of a changed file.
func (row *sourceMutationRow) startedRecoveryMove() bool {
	plan := &row.Plan
	return plan.Kind == "delete" && plan.NativeTrash != nil && plan.DeleteStarted &&
		(plan.Disposal == sourceDisposalDiscard || plan.NativeTrash.Returning)
}

// verifyRecoveryMove checks the two names without repeating the rename.
// Only an interrupted move with no receipt can have one reconstructed.
func (row *sourceMutationRow) verifyRecoveryMove() error {
	plan := &row.Plan
	slot := filepath.Join(settingsoverlay.RecoveryDir(plan.RootPath), recoverySlotName(row.ID))
	receipt := plan.NativeTrash.Receipt
	recorded := receipt != (desktoptrash.Receipt{})
	if recorded && (!receipt.ValidForHost() || receipt.Path != slot) {
		return ErrSourceMutationDiverged
	}
	current, err := fspath.EntryIdentity(plan.AbsPath)
	if err != nil && !fspath.Gone(err) {
		return err
	}
	unchanged := err == nil && fspath.SameEntryAcrossRestart(plan.DeleteIdentity, current)
	held, err := fspath.EntryIdentity(slot)
	if err != nil && !fspath.Gone(err) {
		return err
	}
	if unchanged && fspath.Gone(err) && !recorded && row.Status == SourceMutationPrepared {
		return ErrSourceRecoveryFailed
	}
	if unchanged || err != nil || !fspath.SameEntryAcrossRestart(plan.DeleteIdentity, held) {
		return ErrSourceMutationDiverged
	}
	if !recorded {
		plan.NativeTrash.Receipt = desktoptrash.NewReceipt(slot, held)
	} else if !fspath.SameEntryAcrossRestart(receipt.Identity, held) {
		return ErrSourceMutationDiverged
	}
	return nil
}
