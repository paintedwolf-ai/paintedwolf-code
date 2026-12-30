package turnclock

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/session/promptstate"
	"github.com/lycaon/lycaon/internal/session/store"
	sessiontree "github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/pkg/api"
)

type Sessions interface {
	Get(ctx context.Context, id string) (*api.Session, error)
}

type Turns interface {
	LatestTurnClock(ctx context.Context, sessionID string) (store.TurnClock, bool, error)
	PutTurnClock(ctx context.Context, clock store.TurnClock) error
}

type Service struct {
	sessionStore Sessions
	turnStore    Turns
	locks        promptstate.MutexRegistry
	Publisher    *events.Publisher
}

func New(sessionStore Sessions, turnStore Turns) *Service {
	return &Service{sessionStore: sessionStore, turnStore: turnStore}
}

// Begin starts the root's clock for one execution and returns its stop
// func. A new root user turn resets the clock; continuations accrue to it. Only
// the reset and the idle/running edges publish and persist.
func (m *Service) Begin(ctx context.Context, sessionID string, newUserTurn bool) func() {
	if m == nil {
		return func() {}
	}
	root, err := sessiontree.RootOf(ctx, m.sessionStore, sessionID)
	if err != nil {
		return func() {}
	}
	opens := newUserTurn && root == sessionID
	if opens {
		progress.OpenTurn(root)
	} else {
		m.resumeTurnClock(ctx, root)
	}
	started := progress.TurnStarted(root)
	// This run succeeds the session's finished waits; the clock never paused
	// between them.
	progress.ReleaseSessionLeases(root, sessionID, true)
	if started || opens {
		m.recordTurnClock(ctx, root)
	}
	return func() {
		if progress.TurnFinished(root) {
			// Turns usually end by cancellation; the stop edge must still land.
			m.recordTurnClock(context.WithoutCancel(ctx), root)
		}
	}
}

// Lease applies one edge of a host-owed wait, keyed by its activity ID, to the
// root's clock. Only the opening edge can start the clock; the wait counts until
// the session begins a run or settles idle.
func (m *Service) Lease(ctx context.Context, sessionID, activityID string, active bool) {
	if m == nil || strings.TrimSpace(sessionID) == "" || strings.TrimSpace(activityID) == "" {
		return
	}
	root, err := sessiontree.RootOf(ctx, m.sessionStore, sessionID)
	if err != nil {
		return
	}
	if !active {
		progress.LeaseClosed(root, activityID)
		return
	}
	// A wait re-armed after a restart accrues onto the durable clock.
	m.resumeTurnClock(ctx, root)
	if progress.LeaseOpened(root, activityID, sessionID) {
		m.recordTurnClock(ctx, root)
	}
}

// SessionIdle releases every wait the settled session still holds; the clock
// never outlives the turn.
func (m *Service) SessionIdle(ctx context.Context, sessionID string) {
	if m == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	root, err := sessiontree.RootOf(ctx, m.sessionStore, sessionID)
	if err != nil {
		return
	}
	stopped, unclosed := progress.ReleaseSessionLeases(root, sessionID, false)
	if len(unclosed) > 0 {
		slog.WarnContext(ctx, "turn clock released waits that never published a done edge",
			"session_id", sessionID, "activity_ids", unclosed)
	}
	if stopped {
		m.recordTurnClock(context.WithoutCancel(ctx), root)
	}
}

// Anchor names the prompt that opened a root session's visible user
// turn once that message is in the transcript.
func (m *Service) Anchor(ctx context.Context, sessionID, openingMessageID string) {
	if m == nil || strings.TrimSpace(openingMessageID) == "" {
		return
	}
	root, err := sessiontree.RootOf(ctx, m.sessionStore, sessionID)
	if err != nil {
		return
	}
	if root != sessionID {
		return
	}
	progress.AnchorTurn(root, openingMessageID)
	m.recordTurnClock(ctx, root)
}

// Read returns a root session's visible user turn clock, restoring the
// durable clock when this process has not run the session.
func (m *Service) Read(ctx context.Context, root string) (api.TurnClock, error) {
	if err := m.restoreTurnClock(ctx, root); err != nil {
		return api.TurnClock{}, err
	}
	return progress.TurnClockWire(root, progress.Clock(root)), nil
}

// Wait pauses a session tree's work clock while one of its
// executions waits on a person's decision; the returned func resumes it.
func (m *Service) Wait(ctx context.Context, sessionID string) func() {
	if m == nil || strings.TrimSpace(sessionID) == "" {
		return func() {}
	}
	root, err := sessiontree.RootOf(ctx, m.sessionStore, sessionID)
	if err != nil {
		return func() {}
	}
	progress.WaitStarted(root)
	return func() { progress.WaitFinished(root) }
}

func (m *Service) recordTurnClock(ctx context.Context, root string) {
	m.publishTurnClock(ctx, root)
	m.persistTurnClock(ctx, root)
}

func (m *Service) publishTurnClock(ctx context.Context, root string) {
	if m == nil || m.Publisher == nil || root == "" {
		return
	}
	m.Publisher.PublishTurnClock(ctx, progress.TurnClockWire(root, progress.Clock(root)))
}

// persistTurnClock writes the root's current clock. Reading it under the lock
// keeps a stale snapshot from landing last.
func (m *Service) persistTurnClock(ctx context.Context, root string) {
	if m == nil || (m.sessionStore == nil || m.turnStore == nil) || root == "" {
		return
	}
	lock := m.locks.Acquire(root)
	lock.Lock()
	defer lock.Unlock()
	clock := progress.Clock(root)
	if clock.OpeningMessageID == "" {
		return
	}
	durable := store.TurnClock{
		SessionID:        root,
		OpeningMessageID: clock.OpeningMessageID,
		ActiveMs:         clock.ActiveMs,
		WorkMs:           clock.WorkMs,
		RunningAt:        optionalTime(clock.RunningAt),
		SettledAt:        optionalTime(clock.SettledAt),
	}
	if err := m.turnStore.PutTurnClock(ctx, durable); err != nil {
		slog.WarnContext(ctx, "persist turn clock", "session_id", root, "error", err)
	}
}

// resumeTurnClock restores the durable clock for a run about to accrue to it.
// The run goes ahead without it.
func (m *Service) resumeTurnClock(ctx context.Context, root string) {
	if err := m.restoreTurnClock(ctx, root); err != nil {
		slog.WarnContext(ctx, "restore turn clock", "session_id", root, "error", err)
	}
}

// restoreTurnClock seeds an unclocked root from its newest durable clock.
func (m *Service) restoreTurnClock(ctx context.Context, root string) error {
	if m == nil || (m.sessionStore == nil || m.turnStore == nil) || root == "" {
		return nil
	}
	if current := progress.Clock(root); current.OpeningMessageID != "" || current.Running() || current.ActiveMs > 0 {
		return nil
	}
	durable, ok, err := m.turnStore.LatestTurnClock(ctx, root)
	if err != nil || !ok {
		return err
	}
	restored := progress.TurnClock{
		OpeningMessageID: durable.OpeningMessageID,
		ActiveMs:         durable.ActiveMs,
		WorkMs:           durable.WorkMs,
	}
	if durable.SettledAt != nil {
		restored.SettledAt = *durable.SettledAt
	}
	progress.RestoreTurnClock(root, restored)
	return nil
}

func optionalTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}
