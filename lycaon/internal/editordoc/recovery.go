package editordoc

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"time"

	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/textfile"
)

// Recover completes pending save intents.
func (c saveCommitter) Recover(ctx context.Context) error {
	s := c.s
	s.ops.Lock()
	defer s.ops.Unlock()
	mutations, listErr := s.store.PendingMutations(ctx)
	if _, fault := bootrecovery.SplitItems(listErr); fault != nil {
		return fault
	}
	saves := bootrecovery.Items{Kind: "editor save"}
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
			saves.Fail(mutation.ID, err)
			continue
		}
		if err := s.recoverMutation(ctx, p, mutation); err != nil && !errors.Is(err, ErrRecoveryUnavailable) {
			saves.Fail(mutation.ID, err)
		}
	}
	if _, err := s.store.db.ExecContext(ctx, `DELETE FROM editor_retargets WHERE NOT EXISTS(SELECT 1 FROM source_mutations m WHERE m.id=editor_retargets.source_operation_id)`); err != nil {
		return err
	}
	retargets, err := s.pendingRetargets(ctx)
	if err != nil {
		return errors.Join(listErr, saves.Err(), err)
	}
	return errors.Join(listErr, saves.Err(),
		bootrecovery.Each(ctx, "editor retarget", retargets, func(id string) string { return id }, s.reconcileRetargetLocked))
}

func (c saveCommitter) recoverMutation(ctx context.Context, p *project.Project, mutation *Mutation) error {
	s := c.s
	document, err := s.store.Get(ctx, mutation.DocumentID)
	if err != nil {
		return err
	}
	if mutation.Status == MutationPrepared {
		// Recovery follows the root's current path.
		root, rootErr := s.liveRootPath(ctx, mutation.ProjectID, mutation.BranchID, mutation.RootID)
		if rootErr != nil {
			return s.abandonRecovery(ctx, document, mutation, rootErr)
		}
		if document.Path != mutation.Path || document.RootID != mutation.RootID {
			return s.abandonRecovery(ctx, document, mutation, projectsource.ErrSourceWriteConflict)
		}
		identity, parentErr := s.publicationParent(ctx, root, document)
		if parentErr != nil {
			return s.abandonRecovery(ctx, document, mutation, parentErr)
		}
		raw, readErr := readPublicationPreimage(root, mutation.Path, identity)
		// A publication that expected no file resumes while the path is still free.
		current := ""
		switch {
		case readErr == nil:
			current = textfile.SHA256(raw)
		case errors.Is(readErr, fs.ErrNotExist) && mutation.Creates():
		default:
			return s.abandonRecovery(ctx, document, mutation, readErr)
		}
		switch current {
		case mutation.AfterSHA256:
			mutation.Status = MutationFileApplied
			mutation.UpdatedAt = time.Now().UTC()
			if err := s.store.UpdateMutation(ctx, mutation); err != nil {
				return err
			}
		case mutation.ExpectedSHA256:
		default:
			return s.abandonRecovery(ctx, document, mutation, projectsource.ErrSourceWriteConflict)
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

func (c saveCommitter) mutationMatchesDisk(ctx context.Context, m *Mutation) bool {
	root, err := c.s.liveRootPath(ctx, m.ProjectID, m.BranchID, m.RootID)
	if err != nil {
		return false
	}
	document, err := c.s.store.Get(ctx, m.DocumentID)
	if err != nil || document.Path != m.Path || document.RootID != m.RootID {
		return false
	}
	identity, err := c.s.publicationParent(ctx, root, document)
	if err != nil {
		return false
	}
	raw, err := readPublicationPreimage(root, m.Path, identity)
	return err == nil && textfile.SHA256(raw) == m.AfterSHA256
}
