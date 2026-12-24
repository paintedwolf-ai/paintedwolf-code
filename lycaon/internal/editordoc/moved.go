package editordoc

import (
	"context"
	"errors"
	"log/slog"
)

// documentsMoved publishes documents that a recorded move took along, and drops
// the runtime state of those that gave way to it. A rewind calls it while it
// holds every document, so it takes no document lock.
func (r externalReconciler) documentsMoved(ctx context.Context, ids []string) {
	s := r.s
	var removed []string
	for _, id := range ids {
		d, err := s.store.Get(ctx, id)
		switch {
		case errors.Is(err, ErrNotFound):
			removed = append(removed, id)
		case errors.Is(err, ErrRecoveryUnavailable):
			// Another device's vault holds the draft; its address is settled.
		case err != nil:
			slog.WarnContext(ctx, "read moved editor document", "document_id", id, "err", err)
		default:
			s.changed(ctx, d, false)
			// A move between file systems is a copy, so the entry is another one.
			if p, err := s.projectBranch(ctx, d.ProjectID, d.BranchID); err == nil {
				s.noteEntry(ctx, p, d)
			}
		}
	}
	r.forgetDocuments(ctx, removed)
}

// forgetDocuments drops the runtime state of documents whose rows are gone.
func (r externalReconciler) forgetDocuments(ctx context.Context, ids []string) {
	s := r.s
	if len(ids) == 0 {
		return
	}
	s.ForgetRemoved(ids)
	s.replicas.mu.Lock()
	for _, id := range ids {
		s.replicas.evict(ctx, id)
	}
	s.replicas.mu.Unlock()
	s.agentReads.mu.Lock()
	for key := range s.agentReads.bases {
		for _, id := range ids {
			if key.document == id {
				delete(s.agentReads.bases, key)
			}
		}
	}
	s.agentReads.mu.Unlock()
}
