package instructions

import (
	"context"
	"database/sql"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/session/transcript"
	"github.com/lycaon/lycaon/pkg/api"
)

// WaitEnd is a wait's end as its message states it, with the finished sources
// whose report it carries.
type WaitEnd struct {
	Text  string
	Shows map[owedresults.Kind][]string
}

// SetWaitEnds installs the source of waits that ended without a resume turn
// of their own, such as a parked program the opening input interrupted.
func (m *Service) SetWaitEnds(ends func(ctx context.Context, sessionID string) []WaitEnd) {
	m.waitEnds = ends
}

// deliverWaitEnds opens the turn with the waits that ended for it, in the
// form a resume turn delivers them.
func (m *Service) deliverWaitEnds(ctx context.Context, id string) error {
	if m.waitEnds == nil {
		return nil
	}
	for _, end := range m.waitEnds(ctx, id) {
		msg := api.Message{
			ID: uuid.NewString(), Role: api.MessageRoleUser, Content: end.Text,
			Origin: api.MessageOriginHost, Authority: api.ContentAuthoritySystem, TrustTier: api.ContentTrustTierTrusted,
			Kind: api.MessageKindHostLoopWake, HostSignalID: string(anchor.LoopWake), CreatedAt: time.Now().UTC(),
		}
		transcript.StampUserVisibility(&msg)
		if err := m.appendShowing(ctx, id, msg, end.Shows); err != nil {
			return err
		}
	}
	return nil
}

// appendShowing records a message and closes what the session is owed for the
// sources whose report it carries, in one transaction.
func (m *Service) appendShowing(ctx context.Context, id string, msg api.Message, shows map[owedresults.Kind][]string) error {
	if len(shows) == 0 {
		return m.transcript.Append(ctx, id, msg)
	}
	return m.transcript.AppendWith(ctx, id, func(tx *sql.Tx) error {
		_, err := owedresults.CloseSourcesTx(ctx, tx, id, owedresults.ClosedByWait, msg.ID, shows)
		return err
	}, msg)
}
