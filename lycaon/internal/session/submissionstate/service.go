package submissionstate

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/pkg/api"
)

type Sessions interface {
	Get(ctx context.Context, id string) (*api.Session, error)
}

type Transcript interface {
	LastTurnMessageContent(ctx context.Context, sessionID string) (string, error)
}

type Submissions interface {
	ListUnsettledUserPromptSubmissionIDs(ctx context.Context, sessionID string) ([]string, error)
}
type Queue interface{ AwaitsPerson(string, string) bool }
type Service struct {
	sessionStore    Sessions
	transcriptStore Transcript
	submissionStore Submissions
	queue           Queue
	publisher       *events.Publisher
	begun           begunSubmissions
	changed         func(ctx context.Context, sessionID string)
}

func New(sessionStore Sessions, transcriptStore Transcript, submissionStore Submissions, queue Queue) *Service {
	return &Service{sessionStore: sessionStore, transcriptStore: transcriptStore, submissionStore: submissionStore, queue: queue}
}
func (s *Service) SetPublisher(publisher *events.Publisher) { s.publisher = publisher }

// SetChanged sets what hears of each change that Publish reports.
func (s *Service) SetChanged(fn func(ctx context.Context, sessionID string)) { s.changed = fn }

func (s *Service) Started(submissionID string) bool { return s.begun.has(submissionID) }
func (s *Service) Forget(submissionID string)       { s.begun.forget(submissionID) }
func (s *Service) lastMessage(ctx context.Context, sessionID string) string {
	content, err := s.transcriptStore.LastTurnMessageContent(ctx, sessionID)
	if err != nil {
		return ""
	}
	return content
}
func (s *Dispatch) Began() bool { return s.began.Load() }

// StopsItself reports whether the prompt asked for the stop of its own session.
func (s *Dispatch) StopsItself() bool { return s.stopsItself.Load() }

// WithPrompt marks what the running prompt of sessionID asks for itself.
func WithPrompt(ctx context.Context, sessionID string) context.Context {
	return context.WithValue(ctx, askingSessionContextKey{}, sessionID)
}

// AsksForStop reports a stop that the session's own running prompt asked for.
// Such a stop can neither wait for that prompt nor close it: its runner does.
func AsksForStop(ctx context.Context, sessionID string) bool {
	if asking, _ := ctx.Value(askingSessionContextKey{}).(string); asking != sessionID {
		return false
	}
	if dispatch, ok := ctx.Value(submissionDispatchContextKey{}).(*Dispatch); ok {
		dispatch.stopsItself.Store(true)
	}
	return true
}

// PromptPending reports whether the session holds an admitted human prompt the
// host will run without further human action and whose turn has not begun.
func (m *Service) PromptPending(ctx context.Context, sessionID string) (bool, error) {
	if m == nil || (m.sessionStore == nil || m.transcriptStore == nil || m.submissionStore == nil) {
		return false, nil
	}
	unsettled, err := m.submissionStore.ListUnsettledUserPromptSubmissionIDs(ctx, sessionID)
	if err != nil {
		return false, err
	}
	return m.PromptPendingAmong(sessionID, unsettled), nil
}

// PromptPendingAmong decides from a session's queued and running human prompts.
// A prompt stops pending once its turn begins, or while it sits in a held draft.
func (m *Service) PromptPendingAmong(sessionID string, unsettled []string) bool {
	if m == nil {
		return false
	}
	for _, id := range unsettled {
		if m.begun.has(id) {
			continue
		}
		if m.queue != nil && m.queue.AwaitsPerson(sessionID, id) {
			continue
		}
		return true
	}
	return false
}

// SessionState reads the stored snapshot a session event carries.
func (m *Service) SessionState(ctx context.Context, sessionID string) (events.SessionState, error) {
	if m == nil || (m.sessionStore == nil || m.transcriptStore == nil || m.submissionStore == nil) {
		return events.SessionState{}, fmt.Errorf("session manager unavailable")
	}
	sess, err := m.sessionStore.Get(ctx, sessionID)
	if err != nil {
		return events.SessionState{}, err
	}
	pending, err := m.PromptPending(ctx, sessionID)
	if err != nil {
		return events.SessionState{}, err
	}
	return events.SessionState{Status: sess.Status, PromptPending: pending, Title: sess.Title}, nil
}

// Publish republishes the session after a pending-prompt change
// that no lifecycle edge reports. Status is read after the revision is stamped.
func (m *Service) Publish(ctx context.Context, sessionID string) {
	if m != nil && m.changed != nil {
		m.changed(ctx, sessionID)
	}
	if m == nil || m.publisher == nil || (m.sessionStore == nil || m.transcriptStore == nil || m.submissionStore == nil) {
		return
	}
	sess, err := m.sessionStore.Get(ctx, sessionID)
	if err != nil {
		return
	}
	preview := m.lastMessage(ctx, sessionID)
	m.publisher.PublishSession(ctx, strings.TrimSpace(sess.ProjectID), sessionID, "", preview)
}

// begunSubmissions holds claimed submissions whose turn has begun, until their
// receipts close.
type begunSubmissions struct {
	mu  sync.Mutex
	ids map[string]struct{}
}

func (b *begunSubmissions) add(ids []string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.ids == nil {
		b.ids = make(map[string]struct{})
	}
	for _, id := range ids {
		b.ids[id] = struct{}{}
	}
}

func (b *begunSubmissions) has(id string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	_, ok := b.ids[id]
	return ok
}

func (b *begunSubmissions) forget(id string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.ids, id)
}

// submissionDispatch is one run of claimed submissions. A host continuation
// inside the run begins their turn too.
type Dispatch struct {
	ids   []string
	owed  atomic.Bool
	began atomic.Bool
	// stopsItself is set by a stop that this prompt asked for.
	stopsItself atomic.Bool
}

// OweTurn marks a dispatch that stands for a wake, whose session waits for its
// turn. Every other sender has its answer from a run that fails.
func (s *Dispatch) OweTurn() { s.owed.Store(true) }

// TurnOwed reports whether the dispatch in ctx still owes a wake its turn.
func TurnOwed(ctx context.Context) bool {
	dispatch, ok := ctx.Value(submissionDispatchContextKey{}).(*Dispatch)
	return ok && dispatch.owed.Load()
}

// MarkTurnStored records that the store took a turn for the dispatch in ctx.
func MarkTurnStored(ctx context.Context) {
	if dispatch, ok := ctx.Value(submissionDispatchContextKey{}).(*Dispatch); ok {
		dispatch.owed.Store(false)
	}
}

type submissionDispatchContextKey struct{}
type askingSessionContextKey struct{}

func WithDispatch(ctx context.Context, ids ...string) (context.Context, *Dispatch) {
	dispatch := &Dispatch{ids: ids}
	return context.WithValue(ctx, submissionDispatchContextKey{}, dispatch), dispatch
}

// MarkTurnBegan records that the session went busy for the dispatch in ctx.
func (m *Service) MarkTurnBegan(ctx context.Context) {
	dispatch, ok := ctx.Value(submissionDispatchContextKey{}).(*Dispatch)
	if !ok || dispatch.began.Swap(true) {
		return
	}
	m.begun.add(dispatch.ids)
}
