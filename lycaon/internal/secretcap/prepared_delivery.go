package secretcap

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"sync"
)

// PreparedDelivery binds an outbound or local-sink effect to the capability
// and unlock state verified at its preparation boundary.
type PreparedDelivery struct {
	once       sync.Once
	resolution *Resolution
	ids        map[string]bool
	localOnly  bool
	unlockID   string
}

// Precheck verifies release and unlock authority without recording a use.
func (r *Resolution) Precheck(ctx context.Context, included func(string) bool) error {
	_, err := r.prepareDelivery(ctx, included, false)
	return err
}

func (r *Resolution) PrepareDelivery(ctx context.Context, included func(string) bool) (*PreparedDelivery, error) {
	return r.prepareDelivery(ctx, included, true)
}

func (r *Resolution) prepareDelivery(ctx context.Context, included func(string) bool, recordRefusal bool) (*PreparedDelivery, error) {
	if r == nil {
		return nil, nil
	}
	return r.prepareIDs(ctx, r.selectedIDs(included), recordRefusal, false)
}

func (r *Resolution) prepareIDs(ctx context.Context, selected map[string]bool, recordRefusal, localOnly bool) (*PreparedDelivery, error) {
	r.mu.Lock()
	unreleased, held := r.heldWithoutRelease(selected)
	var activeIDs []string
	for id := range selected {
		if !r.delivery[id].redacted {
			activeIDs = append(activeIDs, id)
		}
	}
	r.mu.Unlock()
	if len(unreleased) > 0 {
		if recordRefusal {
			r.recordIDs(ctx, DeliveryWithheld, selected, "", false)
		}
		return nil, &HeldUnreleasedError{Names: unreleased}
	}
	if r.service != nil && len(activeIDs) > 0 {
		sort.Strings(activeIDs)
		for _, id := range activeIDs {
			if err := r.service.checkCapabilityActive(ctx, id, r.access); err != nil {
				if recordRefusal {
					r.recordIDs(ctx, DeliveryWithheld, selected, "", false)
				}
				return nil, err
			}
		}
	}
	delivery := &PreparedDelivery{resolution: r, ids: selected, localOnly: localOnly}
	if held {
		unlock, open := r.unlocks.Active(r.access.ChatSessionID)
		if !open {
			if recordRefusal {
				r.recordIDs(ctx, DeliveryWithheld, selected, "", false)
			}
			return nil, ErrVaultLocked
		}
		delivery.unlockID = unlock.ID
	}
	return delivery, nil
}

func (s *Service) checkCapabilityActive(ctx context.Context, id string, access ResolveContext) error {
	if s == nil || s.repository.queries == nil {
		return nil
	}
	queryCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), secretHistoryTimeout)
	defer cancel()
	row, err := s.repository.queries.GetManagedSecret(queryCtx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if err := visible(row, access.ProjectID, access.ChatSessionID); err != nil {
		return err
	}
	if row.RevokedAt.Valid {
		return ErrRevoked
	}
	if agentUseEnded(row.AgentUseEndsAt, s.repository.now()) {
		return ErrAgentUseExpired
	}
	return nil
}

// Commit settles the prepared secrets as handed off and consumes the bound
// unlock. For a network transport that means the material left host custody,
// not that the recipient received it.
func (d *PreparedDelivery) Commit(ctx context.Context) {
	if d == nil {
		return
	}
	d.once.Do(func() {
		if d.unlockID != "" {
			d.resolution.mu.Lock()
			_, held := d.resolution.heldWithoutRelease(d.ids)
			d.resolution.mu.Unlock()
			if held {
				d.resolution.unlocks.UseIfCurrent(d.resolution.access.ChatSessionID, d.unlockID)
			}
		}
		d.resolution.recordIDs(ctx, DeliveryHandedOff, d.ids, d.unlockID, d.localOnly)
	})
}

// Unconfirmed retains the pending use when a released native target loses its acknowledgement.
// A later confirmed stage can still establish that the same capability was handed off.
func (d *PreparedDelivery) Unconfirmed() {
	if d == nil {
		return
	}
	d.once.Do(func() {
		r := d.resolution
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.delivery == nil {
			r.delivery = map[string]deliveryState{}
		}
		for id := range d.ids {
			state := r.delivery[id]
			state.unconfirmed = true
			r.delivery[id] = state
		}
	})
}
