package editordoc

import (
	"context"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/project"
)

// Recover completes pending save intents.
func (c saveCommitter) Recover(ctx context.Context) error {
	s := c.s
	s.ops.Lock()
	defer s.ops.Unlock()
	mutations, err := s.store.PendingMutations(ctx, "")
	if err != nil {
		return err
	}
	var failures []error
	for _, mutation := range mutations {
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
		if err := s.recoverMutation(ctx, p, mutation); err != nil && !errors.Is(err, ErrRecoveryUnavailable) && !errors.Is(err, errPublicationUnread) {
			failures = append(failures, fmt.Errorf("editor save %s: %w", mutation.ID, err))
		}
	}
	if _, err := s.store.db.ExecContext(ctx, `DELETE FROM editor_retargets WHERE NOT EXISTS(SELECT 1 FROM source_mutations m WHERE m.id=editor_retargets.source_operation_id)`); err != nil {
		return err
	}
	retargets, err := s.pendingRetargets(ctx)
	if err != nil {
		return errors.Join(append(failures, err)...)
	}
	for _, id := range retargets {
		if err := s.reconcileRetargetLocked(ctx, id); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

// settledDocument reads a document after finishing the saves it has pending,
// so that the next change starts from what the file and its history hold.
func (c saveCommitter) settledDocument(ctx context.Context, p *project.Project, id string) (*Document, error) {
	s := c.s
	d, err := s.checked(ctx, id, p.ID)
	if err != nil {
		return nil, err
	}
	pending, err := s.store.PendingMutations(ctx, d.ID)
	if err != nil {
		return nil, err
	}
	if len(pending) == 0 {
		return d, nil
	}
	release, err := s.reserveDocumentSource(ctx, p, d)
	if err != nil {
		return nil, err
	}
	defer release()
	for _, mutation := range pending {
		if err := s.recoverMutation(ctx, p, mutation); err != nil {
			return nil, err
		}
	}
	return s.checked(ctx, id, p.ID)
}

func (c saveCommitter) recoverMutation(ctx context.Context, p *project.Project, mutation *Mutation) error {
	s := c.s
	document, err := s.store.Get(ctx, mutation.DocumentID)
	if err != nil {
		return err
	}
	if mutation.Status == MutationPrepared {
		if _, err := s.publicationApplied(ctx, document, mutation); errors.Is(err, errPublicationUnread) {
			return err
		} else if err != nil {
			return s.abandonRecovery(ctx, document, mutation, err)
		}
	}
	_, err = s.finishMutation(ctx, p, document, mutation)
	if err == nil {
		return nil
	}
	settled, readErr := s.store.Mutation(ctx, mutation.ID)
	if readErr != nil {
		return errors.Join(err, readErr)
	}
	if settled.Status == MutationFailed || settled.Status == MutationConflict {
		return nil
	}
	return err
}

// An unavailable or changed target ends the intent, not the durable draft.
func (c saveCommitter) abandonRecovery(ctx context.Context, d *Document, m *Mutation, cause error) error {
	return c.s.settlePublicationFailure(ctx, d, m, MutationConflict, cause)
}
