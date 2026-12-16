package assembly

import (
	"context"
	"strings"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/pkg/api"
)

// WatchDeliveryRecorder reserves undelivered watch matches before a request
// computes resource presence, commits them after a successful response, and
// releases them if rendering or turn execution aborts before commit.
type WatchDeliveryRecorder interface {
	PrepareWatches(ctx context.Context, sess *api.Session, destination inject.WatchDestination) (inject.WatchDelivery, error)
	CommitWatches(ctx context.Context, sessionID string, delivery inject.WatchDelivery) error
	ReleaseWatches(ctx context.Context, sessionID string, delivery inject.WatchDelivery) error
	HasActionableWatches(ctx context.Context, sess *api.Session) (bool, error)
}

func (e *turnContextAssembler) prepareWatchDelivery(ctx context.Context, sess *api.Session, turn *TurnAssemblyScratch) error {
	recorder := e.deps.Deliveries.Watches
	if recorder == nil || sess == nil || turn == nil || turn.PromptTurnSeq <= 0 {
		return nil
	}
	destination, err := inject.WatchDestinationFor(ctx)
	if err != nil {
		return err
	}
	if destination.Key == "" {
		destination = turn.PendingWatches.Destination
	}
	if destination.Key == "" {
		destination.Key = "render:" + uuid.NewString()
	}
	delivery, err := recorder.PrepareWatches(ctx, sess, destination)
	if err != nil {
		return err
	}
	turn.PendingWatches = delivery
	return nil
}

func (e *turnContextAssembler) watchDeliveryInject(turn *TurnAssemblyScratch) (api.Message, bool) {
	if turn == nil || strings.TrimSpace(turn.PendingWatches.Block) == "" {
		return api.Message{}, false
	}
	return api.Message{
		Role:      api.MessageRoleSystem,
		Content:   strings.TrimSpace(turn.PendingWatches.Block),
		Origin:    api.MessageOriginHost,
		Authority: api.ContentAuthorityNone,
		TrustTier: api.ContentTrustTierTrusted,
	}, true
}
