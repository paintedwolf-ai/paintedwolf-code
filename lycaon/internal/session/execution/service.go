package execution

import (
	"context"
	"time"

	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/pkg/api"
)

type Sessions interface {
	Get(ctx context.Context, id string) (*api.Session, error)
	ListBusySessionIDs(ctx context.Context, limit int) ([]string, error)
	SetSessionStatus(ctx context.Context, id string, status api.SessionStatus) error
}

type Transcript interface {
	LastAssistantMessageContent(ctx context.Context, sessionID string) (string, error)
}

type Turns interface {
	BeginTurn(ctx context.Context, in store.TurnStart) (store.TurnExecution, error)
	ClearContinuationHandoff(ctx context.Context, sessionID string) error
	SettleTurn(ctx context.Context, turnID, attemptID string, status store.TurnStatus, finalOutputID, resultJSON, failure string) error
	SettleTurnWithHandoff(ctx context.Context, turnID, attemptID string, status store.TurnStatus, continuationHandoff bool, finalOutputID, resultJSON, failure string) error
	LatestCompletedTurnOutcome(ctx context.Context, sessionID string) (string, time.Time, error)
	LatestTurnHeadState(ctx context.Context, sessionID string) (store.TurnHeadState, error)
	LatestTurnStatus(ctx context.Context, sessionID string) (store.TurnStatus, error)
	RecoverTurns(ctx context.Context) ([]store.Turn, error)
	RecoverTurnsForSession(ctx context.Context, sessionID string) ([]store.Turn, error)
	SettleAbandonedTurnClocks(ctx context.Context) (int, error)
}

// Journal binds runtime turns to fenced durable attempts and terminal receipts.
type Journal struct {
	store       Turns
	turnFailure TurnFailureSink
	lifetime    *Lifetime
	gate        *lifecycle.State
}

func NewJournal(store Turns) *Journal { return &Journal{store: store} }

// SetStopAuthority wires the live turn lifetime and stop gate so settlement
// never records a host continuation handoff when a person stop intervened.
func (m *Journal) SetStopAuthority(lifetime *Lifetime, gate *lifecycle.State) {
	if m == nil {
		return
	}
	m.lifetime = lifetime
	m.gate = gate
}
