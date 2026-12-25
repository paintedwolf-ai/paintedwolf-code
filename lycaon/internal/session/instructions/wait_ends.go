package instructions

import (
	"context"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/session/transcript"
	"github.com/lycaon/lycaon/pkg/api"
)

// SetWaitEnds installs the source of waits that ended without a resume turn
// of their own, such as a parked program the opening input interrupted. The
// source keeps each one until show has stored its message.
func (m *Service) SetWaitEnds(deliver func(ctx context.Context, sessionID string, show func(messageID, text string) error) error) {
	m.waitEnds = deliver
}

// deliverWaitEnds opens the turn with the waits that ended for it, each in a
// message of its own, in the form a resume turn delivers them.
func (m *Service) deliverWaitEnds(ctx context.Context, id string) error {
	if m.waitEnds == nil {
		return nil
	}
	return m.waitEnds(ctx, id, func(messageID, text string) error {
		msg := api.Message{
			ID: messageID, Role: api.MessageRoleUser, Content: text,
			Origin: api.MessageOriginHost, Authority: api.ContentAuthoritySystem, TrustTier: api.ContentTrustTierTrusted,
			Kind: api.MessageKindHostLoopWake, HostSignalID: string(anchor.LoopWake), CreatedAt: time.Now().UTC(),
		}
		transcript.StampUserVisibility(&msg)
		return m.transcript.AppendOnce(ctx, id, msg)
	})
}
