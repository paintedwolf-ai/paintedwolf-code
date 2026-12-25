package editordoc

import (
	"context"
	"errors"
	"log/slog"

	"github.com/lycaon/lycaon/internal/db"
)

// documentsMoved publishes what a recorded move did to the documents, and drops
// the runtime state of those that gave way to it. A rewind calls it while it
// holds every document, so it takes no document lock. A document that followed
// its file has the same text in its new revision.
func (r externalReconciler) documentsMoved(ctx context.Context, documents []db.MovedEditorDocument) {
	s := r.s
	var removed []string
	for _, moved := range documents {
		if moved.Outcome == db.EditorDocumentGaveWay {
			// The event of the move names the place, which is what windows go by.
			removed = append(removed, moved.ID)
			continue
		}
		if moved.Outcome == db.EditorDocumentFollowed {
			s.moved.add(moved.ID, moved.Revision)
		}
		d, err := s.store.Get(ctx, moved.ID)
		if errors.Is(err, ErrRecoveryUnavailable) {
			continue // Another device's vault holds the draft; its address is settled.
		}
		if err != nil {
			slog.WarnContext(ctx, "read moved editor document", "document_id", moved.ID, "err", err)
			continue
		}
		s.changed(ctx, d, false)
		// A move between file systems is a copy, so the entry is another one.
		if p, err := s.projectBranch(ctx, d.ProjectID, d.BranchID); err == nil {
			s.noteEntry(ctx, p, d)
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
	s.moved.forget(ids)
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
