package editordoc

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectsource"
)

// heldDocument is a document whose file is reserved and whose saves are
// finished, so that a change starts from what the file and its history hold.
type heldDocument struct {
	*Document
	release func()
	// refused is why a pending save ended without reaching the file, by its ID.
	refused map[string]error
}

// holdDocument reserves the document's file, finishes its pending saves in the
// order they were made and reads the document again. The caller holds the
// document lock and releases the file after its change.
func (c saveCommitter) holdDocument(ctx context.Context, p *project.Project, id string) (_ *heldDocument, err error) {
	s := c.s
	d, err := s.checked(ctx, id, p.ID)
	if err != nil {
		return nil, err
	}
	release, err := s.reserveDocumentSource(ctx, p, d)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			release()
		}
	}()
	pending, err := s.store.PendingMutations(ctx, d.ID)
	if err != nil {
		return nil, err
	}
	refused := make(map[string]error, len(pending))
	for _, mutation := range pending {
		refusal, err := s.finishPending(ctx, p, mutation)
		if err != nil {
			return nil, err
		}
		if refusal != nil {
			refused[mutation.ID] = refusal
		}
	}
	if len(pending) > 0 {
		if d, err = s.checked(ctx, id, p.ID); err != nil {
			return nil, err
		}
	}
	return &heldDocument{Document: d, release: release, refused: refused}, nil
}

// finishPending ends one journaled save. A refusal is an end, too: the text
// stays in the draft. An error leaves the save pending.
func (c saveCommitter) finishPending(ctx context.Context, p *project.Project, m *Mutation) (refusal, err error) {
	s := c.s
	d, err := s.store.Get(ctx, m.DocumentID)
	if err != nil {
		return nil, err
	}
	if m.Status == MutationPrepared {
		state, err := s.publicationState(ctx, d, m)
		if state == MutationConflict || state == MutationFailed {
			return err, s.abandonRecovery(ctx, d, m, err)
		}
		if err != nil {
			return nil, err
		}
	}
	_, err = s.finishMutation(ctx, p, d, m)
	if err == nil {
		return nil, nil
	}
	settled, readErr := s.store.Mutation(ctx, m.ID)
	if readErr != nil {
		return nil, errors.Join(err, readErr)
	}
	if settled.Status == MutationFailed || settled.Status == MutationConflict {
		return err, nil
	}
	return nil, err
}

// whenFree runs a change again when the operation that holds its file lets go.
// It runs again at once when the file has moved in the meantime. The change
// keeps no lock and no file while it waits. The wait ends with that
// operation, with the caller's request or turn, or with the service.
func whenFree[T any](ctx context.Context, s *Service, change func() (T, error)) (T, error) {
	for {
		out, err := change()
		if errors.Is(err, errDocumentMoved) {
			continue
		}
		var moving *moveUnsettled
		if errors.As(err, &moving) {
			if err = s.settleMove(ctx, moving); err != nil {
				return out, err
			}
			continue
		}
		if err == nil {
			return out, nil
		}
		if err = s.awaitRelease(ctx, err); err != nil {
			return out, err
		}
	}
}

// awaitRelease waits until the operation that refused a file lets go of it.
// Any other error comes back at once.
func (s *Service) awaitRelease(ctx context.Context, err error) error {
	var reserved *projectsource.PathReserved
	if !errors.As(err, &reserved) {
		return err
	}
	select {
	case <-reserved.Released:
		return nil
	case <-ctx.Done():
		return errors.Join(err, ctx.Err())
	case <-s.closing:
		return errors.Join(err, ErrServiceClosed)
	}
}
