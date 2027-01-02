package submissionstate

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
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
	leftOpen        leftOpenReceipts
	changed         func(ctx context.Context, sessionID string)
}

func New(sessionStore Sessions, transcriptStore Transcript, submissionStore Submissions, queue Queue) *Service {
	return &Service{sessionStore: sessionStore, transcriptStore: transcriptStore, submissionStore: submissionStore, queue: queue}
}
func (s *Service) SetPublisher(publisher *events.Publisher) { s.publisher = publisher }

// SetChanged sets what hears of each change that Publish or Ended reports.
func (s *Service) SetChanged(fn func(ctx context.Context, sessionID string)) { s.changed = fn }

// Ended reports the end of a human prompt after its turn: its receipt closed or
// was left open. The turn's end came earlier and has its own session event.
func (s *Service) Ended(ctx context.Context, sessionID string) {
	if s.changed != nil {
		s.changed(ctx, sessionID)
	}
}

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
	unsettled, err := m.unsettled(ctx, sessionID)
	return m.PromptPendingAmong(sessionID, unsettled), err
}

// PromptOpen reports whether the session holds an admitted human prompt that the
// host will still run or has not closed. It stays open through its turn and after
// it until its receipt closes: until then a restart runs it again. A receipt that
// was left open is closed first; the error says that it cannot be.
func (m *Service) PromptOpen(ctx context.Context, sessionID string) (bool, error) {
	if m != nil {
		if err := m.leftOpen.closeAll(ctx, sessionID); err != nil {
			return true, err
		}
	}
	unsettled, err := m.unsettled(ctx, sessionID)
	return slices.ContainsFunc(unsettled, func(id string) bool { return !m.awaitsPerson(sessionID, id) }), err
}

func (m *Service) unsettled(ctx context.Context, sessionID string) ([]string, error) {
	if m == nil || (m.sessionStore == nil || m.transcriptStore == nil || m.submissionStore == nil) {
		return nil, nil
	}
	return m.submissionStore.ListUnsettledUserPromptSubmissionIDs(ctx, sessionID)
}

// awaitsPerson reports a prompt in a held draft.
func (m *Service) awaitsPerson(sessionID, id string) bool {
	return m.queue != nil && m.queue.AwaitsPerson(sessionID, id)
}

// PromptPendingAmong decides from a session's queued and running human prompts.
// A prompt stops pending once its turn begins, or while it sits in a held draft.
func (m *Service) PromptPendingAmong(sessionID string, unsettled []string) bool {
	if m == nil {
		return false
	}
	return slices.ContainsFunc(unsettled, func(id string) bool {
		return !m.begun.has(id) && !m.awaitsPerson(sessionID, id)
	})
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

// LeaveOpen keeps how to close the receipt of a prompt that has ended, for the
// next question that depends on it.
func (m *Service) LeaveOpen(sessionID, submissionID string, again func(context.Context) error) {
	m.leftOpen.add(sessionID, submissionID, again)
}

// ForgetSession drops what a deleted session left open.
func (m *Service) ForgetSession(sessionID string) {
	m.leftOpen.mu.Lock()
	defer m.leftOpen.mu.Unlock()
	delete(m.leftOpen.sessions, sessionID)
}

type leftOpenReceipts struct {
	mu       sync.Mutex
	sessions map[string]map[string]func(context.Context) error
}

func (l *leftOpenReceipts) add(sessionID, submissionID string, again func(context.Context) error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.sessions == nil {
		l.sessions = make(map[string]map[string]func(context.Context) error)
	}
	if l.sessions[sessionID] == nil {
		l.sessions[sessionID] = make(map[string]func(context.Context) error)
	}
	l.sessions[sessionID][submissionID] = again
}

func (l *leftOpenReceipts) closeAll(ctx context.Context, sessionID string) error {
	l.mu.Lock()
	left := maps.Clone(l.sessions[sessionID])
	l.mu.Unlock()
	var errs []error
	for id, again := range left {
		if err := again(ctx); err != nil {
			errs = append(errs, err)
			continue
		}
		l.mu.Lock()
		delete(l.sessions[sessionID], id)
		if len(l.sessions[sessionID]) == 0 {
			delete(l.sessions, sessionID)
		}
		l.mu.Unlock()
	}
	return errors.Join(errs...)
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
