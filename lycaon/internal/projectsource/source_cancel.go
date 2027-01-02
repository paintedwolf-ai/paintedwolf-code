package projectsource

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/fspath"
)

// A canceled preparation owns only its private stage and new recovery references.
func (s *SourceMutationService) cancelSourcePreparation(ctx context.Context, row *sourceMutationRow) error {
	plan := &row.Plan
	// The stage holds only this operation's own copy. A held source of a move
	// between volumes still needs it.
	if plan.StageIdentity != "" && !plan.HoldStarted {
		if err := clearSourceStage(plan); err != nil && !fspath.Gone(err) {
			return err
		}
		plan.StageIdentity = ""
	}
	if plan.EffectStarted {
		return nil
	}
	if plan.RecoveryID == row.ID {
		if s.Journal.db == nil {
			s.recovery.stateMu.Lock()
			delete(s.recovery.recoveryEntries, plan.RecoveryID)
			s.recovery.stateMu.Unlock()
		}
		plan.RecoveryID = ""
		plan.RecoveryCount = 0
		plan.EntryRecoveryKey = ""
	}
	return s.Journal.update(ctx, row)
}

func (s *SourceMutationService) finishSourcePreparationFailure(ctx context.Context, row *sourceMutationRow, cause error) error {
	return errors.Join(cause, s.cancelSourcePreparation(context.WithoutCancel(ctx), row))
}
