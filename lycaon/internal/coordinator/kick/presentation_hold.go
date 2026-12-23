package kick

import (
	"context"
	"database/sql"
	"strings"
)

// PresentationClaims takes back the presentation claims that wakes and kicks
// carry when they end.
type PresentationClaims interface {
	// Release reports a claim that ended undelivered, to be delivered again.
	// It must not block.
	Release()
	// Retire closes a claim whose fact the session no longer needs: it already
	// has the fact, or the turn it waited for was stopped or withdrawn.
	Retire(sessionID string, claim PresentationClaim)
	// SettleTx closes a claim delivered under receiptID, with the caller's
	// record of that delivery.
	SettleTx(ctx context.Context, tx *sql.Tx, sessionID string, claim PresentationClaim, receiptID string) error
}

// SetPresentationClaims installs the claims' keeper.
func (k *KickEngine) SetPresentationClaims(claims PresentationClaims) {
	if k != nil {
		k.claims.Store(&claims)
	}
}

func (k *KickEngine) presentationClaims() PresentationClaims {
	if claims := k.claims.Load(); claims != nil {
		return *claims
	}
	return nil
}

// ReleasePresentation reports a delivered claim whose record failed.
func (k *KickEngine) ReleasePresentation() {
	if claims := k.presentationClaims(); claims != nil {
		claims.Release()
	}
}

func (k *KickEngine) retire(sessionID string, withdrawn []kickQueueItem) {
	claims := k.presentationClaims()
	if claims == nil {
		return
	}
	for _, item := range withdrawn {
		if claim := item.meta.presentationClaim; claim.ArbitrationID != "" {
			claims.Retire(sessionID, claim)
		}
	}
}

// HoldsPresentation reports whether a kick queued for the session still
// carries the arbitration's claim towards its next turn.
func (k *KickEngine) HoldsPresentation(sessionID, arbitrationID string) bool {
	if k == nil || strings.TrimSpace(arbitrationID) == "" {
		return false
	}
	value, ok := k.kickQueues.Load(strings.TrimSpace(sessionID))
	if !ok {
		return false
	}
	q := value.(*sessionKickQueue)
	q.mu.Lock()
	defer q.mu.Unlock()
	holds := func(item kickQueueItem) bool {
		return !item.undelivered && item.meta.presentationClaim.ArbitrationID == arbitrationID
	}
	if q.staged != nil && holds(*q.staged) {
		return true
	}
	for _, item := range q.items {
		if holds(item) {
			return true
		}
	}
	return false
}

// DeliveryFailed records that no turn could take the session's queued kicks.
// They stay for its next turn, but no longer hold their claims.
func (k *KickEngine) DeliveryFailed(sessionID string) {
	if k == nil {
		return
	}
	value, ok := k.kickQueues.Load(strings.TrimSpace(sessionID))
	if !ok {
		return
	}
	q := value.(*sessionKickQueue)
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.staged != nil {
		failed := *q.staged
		failed.undelivered = true
		q.staged = &failed
		q.releaseLocked(failed)
	}
	for i := range q.items {
		q.items[i].undelivered = true
		q.releaseLocked(q.items[i])
	}
}

func (q *sessionKickQueue) releaseLocked(item kickQueueItem) {
	if item.meta.presentationClaim.ArbitrationID != "" && q.released != nil {
		q.released()
	}
}

// mergeLocked folds a kick into the queued one that already carries its
// guidance. A later claim on the same presentation fences the queued one, so
// the queued kick takes it over; a claim on another presentation is released.
func (q *sessionKickQueue) mergeLocked(queued *kickQueueItem, item kickQueueItem) {
	next, held := item.meta.presentationClaim, queued.meta.presentationClaim
	switch {
	case next.ArbitrationID == "":
	case held.ArbitrationID == "" || held.ArbitrationID == next.ArbitrationID:
		if next.ClaimGeneration > held.ClaimGeneration {
			queued.meta.presentationClaim = next
			queued.undelivered = false
		}
	default:
		q.releaseLocked(item)
	}
}
