package settings

import (
	"errors"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/socketref"
)

type socketGrantLease struct {
	lease     *socketref.Lease
	expiresAt *time.Time
}

var errApprovalStoreClosed = errors.New("approval store is closed")

// prepareSocketOwners acquires only authority already owned by this store or
// explicitly being installed. Loading a config file never takes this route.
func (s *ApprovalStore) prepareSocketOwners(cfg ApprovalConfig, incoming []*socketref.Lease) map[string]socketGrantLease {
	allowed := make(map[string]bool)
	s.mu.RLock()
	for _, owner := range s.socketLeases {
		allowed[owner.lease.Binding().Key()] = true
	}
	s.mu.RUnlock()
	for _, owner := range incoming {
		if owner != nil {
			allowed[owner.Binding().Key()] = true
		}
	}
	next := make(map[string]socketGrantLease)
	for _, grant := range cfg.Grants {
		if grant.Category != ApprovalCategorySocketPath || grant.Binding.Mode() != socketref.RetainedObject || !allowed[grant.Binding.Key()] {
			continue
		}
		g := confine.SocketGrant{ApprovedPath: grant.ApprovedPath, ResolvedPath: grant.ResolvedPath, Binding: grant.Binding}
		if confine.RevalidateSocketGrant(g) != nil {
			continue
		}
		lease, err := grant.Binding.Acquire()
		if err == nil {
			next[grant.ID] = socketGrantLease{lease: lease, expiresAt: copySocketExpiry(grant.ExpiresAt)}
		}
	}
	return next
}

func closeSocketOwners(owners map[string]socketGrantLease) {
	for _, owner := range owners {
		owner.lease.Close()
	}
}

// scheduleExpiryLocked is called with mu held after a grant or owner changes.
// It arms one timer for the first socket owner or local-port grant to end.
func (s *ApprovalStore) scheduleExpiryLocked() {
	if s.expiry != nil {
		s.expiry.Stop()
		s.expiry = nil
	}
	if s.closed {
		return
	}
	var deadline time.Time
	consider := func(end *time.Time) {
		if end != nil && (deadline.IsZero() || end.Before(deadline)) {
			deadline = *end
		}
	}
	for _, owner := range s.socketLeases {
		consider(owner.expiresAt)
	}
	if s.global != nil {
		for _, grant := range s.global.Grants {
			if grant.LocalPort != nil && grant.ExpiresAt != nil && grant.ExpiresAt.After(s.expiredThrough) {
				consider(grant.ExpiresAt)
			}
		}
	}
	if !deadline.IsZero() {
		s.expiry = time.AfterFunc(time.Until(deadline), func() { s.expire(time.Now()) })
	}
}

func (s *ApprovalStore) expire(now time.Time) {
	s.mu.Lock()
	s.expiredThrough = now
	s.mu.Unlock()
	s.expireSocketOwners(now)
	s.portGrantsEnded.Announce()
}

func (s *ApprovalStore) expireSocketOwners(now time.Time) {
	s.mu.Lock()
	var expired []*socketref.Lease
	for id, owner := range s.socketLeases {
		if owner.expiresAt != nil && !owner.expiresAt.After(now) {
			expired = append(expired, owner.lease)
			delete(s.socketLeases, id)
		}
	}
	s.scheduleExpiryLocked()
	s.mu.Unlock()
	for _, lease := range expired {
		lease.Close()
	}
}

// Close releases live capabilities while leaving every saved grant unchanged.
func (s *ApprovalStore) Close() {
	if s == nil {
		return
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	s.mu.Lock()
	s.closed = true
	owners := s.socketLeases
	s.socketLeases = nil
	if s.expiry != nil {
		s.expiry.Stop()
		s.expiry = nil
	}
	s.mu.Unlock()
	closeSocketOwners(owners)
}

func copySocketExpiry(expiry *time.Time) *time.Time {
	if expiry == nil {
		return nil
	}
	value := *expiry
	return &value
}

func (s *ApprovalStore) retireSocketOwners(stale map[string]string) {
	if len(stale) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, key := range stale {
		if owner, ok := s.socketLeases[id]; ok && owner.lease.Binding().Key() == key {
			delete(s.socketLeases, id)
			owner.lease.Close()
		}
	}
	s.scheduleExpiryLocked()
}
