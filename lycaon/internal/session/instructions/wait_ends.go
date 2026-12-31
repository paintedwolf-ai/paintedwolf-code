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
	MessageID string
	Text      string
	Shows     map[owedresults.Kind][]string
}

// SetWaitEnds installs the source of waits that ended without a resume turn
// of their own, such as a parked program the opening input interrupted. The
// source keeps each one until show has stored its message.
func (m *Service) SetWaitEnds(deliver func(ctx context.Context, sessionID string, show func(WaitEnd) error) error) {
	m.waitEnds = deliver
}

// deliverWaitEnds opens the turn with the waits that ended for it, each in a
// message of its own, in the form a resume turn delivers them.
func (m *Service) deliverWaitEnds(ctx context.Context, id string) error {
	if m.waitEnds == nil {
		return nil
	}
	return m.waitEnds(ctx, id, func(end WaitEnd) error {
		msgID := end.MessageID
		if msgID == "" {
			msgID = uuid.NewString()
		}
		msg := api.Message{
			ID: msgID, Role: api.MessageRoleUser, Content: end.Text,
			Origin: api.MessageOriginHost, Authority: api.ContentAuthoritySystem, TrustTier: api.ContentTrustTierTrusted,
			Kind: api.MessageKindHostLoopWake, HostSignalID: string(anchor.LoopWake), CreatedAt: time.Now().UTC(),
		}
		transcript.StampUserVisibility(&msg)
		return m.appendShowing(ctx, id, msg, end.Shows)
	})
}

// appendShowing records a message and closes what the session is owed for the
// sources whose report it carries, in one transaction.
func (m *Service) appendShowing(ctx context.Context, id string, msg api.Message, shows map[owedresults.Kind][]string) error {
	if len(shows) == 0 {
		return m.transcript.AppendOnce(ctx, id, msg)
	}
	return m.transcript.AppendWith(ctx, id, func(tx *sql.Tx) error {
		_, err := owedresults.CloseSourcesTx(ctx, tx, id, owedresults.ClosedByWait, msg.ID, shows)
		return err
	}, msg)
}
