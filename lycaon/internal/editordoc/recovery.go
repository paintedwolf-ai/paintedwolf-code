package editordoc

import (
	"context"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/projectsource"
)

// Recover finishes pending saves. The moves of their files have ended before.
func (c saveCommitter) Recover(ctx context.Context) error {
	s := c.s
	s.ops.Lock()
	defer s.ops.Unlock()
	mutations, err := s.store.PendingMutations(ctx, "")
	if err != nil {
		return err
	}
	var failures []error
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
		var unfinished *projectsource.UnfinishedOperationError
		held, err := s.holdDocument(ctx, p, mutation.DocumentID)
		if err == nil {
			held.release()
		} else if !errors.Is(err, ErrRecoveryUnavailable) && !errors.Is(err, ErrFileUnread) && !errors.As(err, &unfinished) {
			failures = append(failures, fmt.Errorf("editor document %s: %w", mutation.DocumentID, err))
		}
	}
	return errors.Join(failures...)
}

// An unavailable or changed target ends the intent, not the durable draft.
func (c saveCommitter) abandonRecovery(ctx context.Context, d *Document, m *Mutation, cause error) error {
	return c.s.settlePublicationFailure(ctx, d, m, MutationConflict, cause)
}
