package editordoc

import (
	"context"
	"errors"
	"fmt"
)

// Recover follows files that moved and then finishes pending saves there.
func (c saveCommitter) Recover(ctx context.Context) error {
	s := c.s
	s.ops.Lock()
	defer s.ops.Unlock()
	var failures []error
	if _, err := s.store.db.ExecContext(ctx, `DELETE FROM editor_retargets WHERE NOT EXISTS(SELECT 1 FROM source_mutations m WHERE m.id=editor_retargets.source_operation_id)`); err != nil {
		return err
	}
	retargets, err := s.pendingRetargets(ctx)
	if err != nil {
		return err
	}
	for _, id := range retargets {
		if err := s.reconcileRetargetLocked(ctx, id); err != nil {
			failures = append(failures, err)
		}
	}
	mutations, err := s.store.PendingMutations(ctx, "")
	if err != nil {
		return errors.Join(append(failures, err)...)
	}
	recovered := make(map[string]bool, len(mutations))
	for _, mutation := range mutations {
		if recovered[mutation.DocumentID] {
			continue
		}
		p, err := s.projectBranch(ctx, mutation.ProjectID, mutation.BranchID)
		if err != nil {
			if mutation.Status == MutationPrepared && isCheckoutGone(err) {
				document, getErr := s.store.Get(ctx, mutation.DocumentID)
				if getErr == nil {
					if settleErr := s.settlePublicationFailure(ctx, document, mutation, MutationFailed, err); settleErr == nil {
						continue
					}
				}
			}
			failures = append(failures, fmt.Errorf("editor save %s: %w", mutation.ID, err))
			continue
		}
		recovered[mutation.DocumentID] = true
		held, err := s.holdDocument(ctx, p, mutation.DocumentID)
		if err == nil {
			held.release()
		} else if !errors.Is(err, ErrRecoveryUnavailable) && !errors.Is(err, ErrFileUnread) && !errors.Is(err, errMoveUnsettled) {
			failures = append(failures, fmt.Errorf("editor document %s: %w", mutation.DocumentID, err))
		}
	}
	return errors.Join(failures...)
}

// An unavailable or changed target ends the intent, not the durable draft.
func (c saveCommitter) abandonRecovery(ctx context.Context, d *Document, m *Mutation, cause error) error {
	return c.s.settlePublicationFailure(ctx, d, m, MutationConflict, cause)
}
