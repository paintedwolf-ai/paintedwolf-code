package instructions

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/session/transcript"
	"github.com/lycaon/lycaon/pkg/api"
)

// SetWaitEnds installs the delivery driver for waits that ended without a
// resume turn of their own, removing each wait only after its message is saved.
func (m *Service) SetWaitEnds(ends func(ctx context.Context, sessionID string, deliver func(context.Context, string) error) error) {
	m.waitEnds = ends
}

// deliverWaitEnds opens the turn with the waits that ended for it, in the
// form a resume turn delivers them.
func (m *Service) deliverWaitEnds(ctx context.Context, id string) error {
	if m.waitEnds == nil {
		return nil
	}
	return m.waitEnds(ctx, id, func(ctx context.Context, text string) error {
		msg := api.Message{
			ID: uuid.NewString(), Role: api.MessageRoleUser, Content: text,
			Origin: api.MessageOriginHost, Authority: api.ContentAuthoritySystem, TrustTier: api.ContentTrustTierTrusted,
			Kind: api.MessageKindHostLoopWake, HostSignalID: string(anchor.LoopWake), CreatedAt: time.Now().UTC(),
		}
		transcript.StampUserVisibility(&msg)
		return m.transcript.Append(ctx, id, msg)
	})
}
