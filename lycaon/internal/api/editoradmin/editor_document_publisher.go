package editoradmin

import (
	"context"
	"log/slog"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/editordoc"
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

func (s *Handler) publishLogger() *slog.Logger {
	if s != nil && s.responses != nil && s.responses.Logger != nil {
		return s.responses.Logger
	}
	return slog.Default()
}

// publishContext detaches publication from the triggering request so a client
// disconnect right after a save does not cancel event delivery to other viewers,
// while still honoring server shutdown.
func (s *Handler) publishContext(ctx context.Context) (context.Context, func()) {
	if ctx == nil {
		ctx = context.Background()
	}
	publishCtx := context.WithoutCancel(ctx)
	if s.background == nil {
		return publishCtx, func() {}
	}
	publishCtx, cancel := context.WithCancel(publishCtx)
	stop := context.AfterFunc(s.background.Context(), cancel) //nolint:contextcheck // Server shutdown triggers cancellation.
	return publishCtx, func() {
		stop()
		cancel()
	}
}

// PublishEditorDocument reads the document's current state and publishes one
// editor_document event under a per-document lock. All document transitions,
// secret marks, and completed screens notify this single publisher so no event
// can deliver an older revision, participant set, screen, or held version.
func (s *Handler) PublishEditorDocument(ctx context.Context, projectID, documentID string, contentChanged bool) {
	s.publishEditorDocument(ctx, projectID, documentID, contentChanged, nil)
}

// PublishEditorDocumentChange publishes one editor_document event for an
// already-committed change. It re-reads the current snapshot under the
// per-document lock and falls back to change.Document if that read fails so
// other viewers never silently miss a change.
func (s *Handler) PublishEditorDocumentChange(ctx context.Context, change editordoc.Change) {
	if change.Document == nil {
		return
	}
	s.publishEditorDocument(ctx, change.Document.ProjectID, change.Document.ID, change.ContentChanged, change.Document)
}

func (s *Handler) publishEditorDocument(
	ctx context.Context,
	projectID, documentID string,
	contentChanged bool,
	fallback *editordoc.Document,
) {
	if s == nil || s.Events == nil || s.EditorDocuments == nil {
		return
	}
	documentID = strings.TrimSpace(documentID)
	if documentID == "" {
		return
	}
	unlock := s.documentPublishes.lock(documentID)
	defer unlock()

	publishCtx, cancel := s.publishContext(ctx)
	defer cancel()

	current, err := s.EditorDocuments.CurrentSnapshot(publishCtx, projectID, documentID)
	if err != nil {
		s.publishLogger().WarnContext(publishCtx, "editor document publish: read current snapshot failed",
			"project_id", projectID,
			"document_id", documentID,
			"err", err)
		if fallback == nil {
			return
		}
		current = fallback
	}
	event := s.editorDocumentEventDTO(publishCtx, current, contentChanged)
	if err := s.Events.Publish(publishCtx, wire.EventTopicEditorDocument,
		events.PublishKey{
			Project:        current.ProjectID,
			Facet:          current.ID,
			EntityRevision: uint64(max(current.Revision, 0)),
		},
		event); err != nil {
		s.publishLogger().WarnContext(publishCtx, "event publish failed",
			"method", "PublishEditorDocument",
			"topic", wire.EventTopicEditorDocument,
			"project_id", current.ProjectID,
			"document_id", current.ID,
			"err", err)
	}
}
