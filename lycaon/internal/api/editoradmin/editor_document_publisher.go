package editoradmin

import (
	"context"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/events"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// documentPublishLocks serializes event publication per document so that each
// event reads and emits the latest state in one monotonic order.
type documentPublishLocks struct {
	mu    sync.Mutex
	locks map[string]*documentPublishLock
}

type documentPublishLock struct {
	mu   sync.Mutex
	refs int
}

func (k *documentPublishLocks) lock(documentID string) (unlock func()) {
	k.mu.Lock()
	if k.locks == nil {
		k.locks = make(map[string]*documentPublishLock)
	}
	l := k.locks[documentID]
	if l == nil {
		l = &documentPublishLock{}
		k.locks[documentID] = l
	}
	l.refs++
	k.mu.Unlock()
	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		k.mu.Lock()
		l.refs--
		if l.refs == 0 {
			delete(k.locks, documentID)
		}
		k.mu.Unlock()
	}
}

// PublishEditorDocument reads the document's current state and publishes one
// editor_document event under a per-document lock. All document transitions,
// secret marks, and completed screens notify this single publisher so no event
// can deliver an older revision, participant set, screen, or held version.
func (s *Handler) PublishEditorDocument(ctx context.Context, projectID, documentID string, contentChanged bool) {
	if s == nil || s.Events == nil || s.EditorDocuments == nil {
		return
	}
	documentID = strings.TrimSpace(documentID)
	if documentID == "" {
		return
	}
	unlock := s.documentPublishes.lock(documentID)
	defer unlock()

	current, err := s.EditorDocuments.CurrentSnapshot(ctx, projectID, documentID)
	if err != nil {
		return
	}
	event := s.editorDocumentEventDTO(ctx, current, contentChanged)
	_ = s.Events.Publish(ctx, wire.EventTopicEditorDocument,
		events.PublishKey{
			Project:        current.ProjectID,
			Facet:          current.ID,
			EntityRevision: uint64(max(current.Revision, 0)),
		},
		event)
}
