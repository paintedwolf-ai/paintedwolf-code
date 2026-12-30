package settings

import (
	"errors"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/socketref"
)

// NewMemoryCapabilityGrantStore constructs an in-memory RuleApprovalGate
// implementing hitl.CapabilityGrantStore for isolated runtime views and tests.
func NewMemoryCapabilityGrantStore() hitl.CapabilityGrantStore {
	return &RuleApprovalGate{grants: newSessionGrants()}
}

type onceGrantSlot struct {
	grant              hitl.ApprovalGrant
	rootSessionID      string
	sessionID          string
	socketLease        *socketref.Lease
	controlPlanePermit *confine.ControlPlanePermit
}

func (s *onceGrantSlot) close() {
	if s == nil {
		return
	}
	if s.socketLease != nil {
		s.socketLease.Close()
		s.socketLease = nil
	}
	if s.controlPlanePermit != nil {
		s.controlPlanePermit.Revoke()
		s.controlPlanePermit = nil
	}
}

func (s *sessionGrants) putOnce(grant hitl.ApprovalGrant) (bool, error) {
	if grant.Scope != hitl.ApprovalGrantScopeOnce || grant.Permit == nil || !grant.Permit.Valid() {
		return false, errors.New("once grant requires a valid permit binding")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false, nil
	}
	copied := copySecretGrant(grant)
	rootSession := strings.TrimSpace(copied.ChatSessionID)
	identity := copied.Permit.Identity
	actionDigest := strings.TrimSpace(copied.Permit.ActionDigest)
	switch copied.Predicate.Category {
	case hitl.ApprovalGrantCategorySocketPath, hitl.ApprovalGrantCategorySocketCapability:
		targets := copied.SocketTargets()
		if len(targets) == 0 {
			return false, errors.New("socket once grant requires at least one target")
		}
		type preparedSocketOnce struct {
			key  string
			slot *onceGrantSlot
		}
		prepared := make([]preparedSocketOnce, 0, len(targets))
		closePrepared := func() {
			for _, item := range prepared {
				item.slot.close()
			}
		}
		for _, target := range targets {
			sg := confine.SocketGrant{
				ApprovedPath: strings.TrimSpace(target.ApprovedPath),
				ResolvedPath: strings.TrimSpace(target.ResolvedPath),
				Binding:      target.Binding,
			}
			if sg.ApprovedPath == "" || sg.ResolvedPath == "" {
				closePrepared()
				return false, errors.New("socket once grant target is incomplete")
			}
			var lease *socketref.Lease
			if sg.Binding.Mode() == socketref.RetainedObject {
				var err error
				lease, err = sg.Binding.Acquire()
				if err != nil {
					closePrepared()
					return false, err
				}
			}
			key, err := hitl.SocketOncePermitKey(identity, actionDigest, sg)
			if err != nil {
				if lease != nil {
					lease.Close()
				}
				closePrepared()
				return false, err
			}
			slotGrant := copySecretGrant(copied)
			slotGrant.ApprovedPath = sg.ApprovedPath
			slotGrant.ResolvedPath = sg.ResolvedPath
			slotGrant.Binding = sg.Binding
			slotGrant.Predicate.Socket = &hitl.SocketSubject{Targets: []hitl.ApprovalSocketTarget{{
				ApprovedPath: sg.ApprovedPath, ResolvedPath: sg.ResolvedPath, Binding: sg.Binding,
			}}}
			prepared = append(prepared, preparedSocketOnce{
				key: key.String(),
				slot: &onceGrantSlot{
					grant:         slotGrant,
					rootSessionID: rootSession,
					sessionID:     strings.TrimSpace(identity.SessionID),
					socketLease:   lease,
				},
			})
		}
		for _, item := range prepared {
			for _, evicted := range s.once.Store(item.key, item.slot) {
				evicted.close()
			}
		}
		return len(prepared) > 0, nil
	case hitl.ApprovalGrantCategoryDirectIP:
		reqDigest := strings.TrimSpace(copied.Permit.RequestDigest)
		confDigest := strings.TrimSpace(copied.Permit.ConfinementDigest)
		if reqDigest == "" || confDigest == "" {
			return false, errors.New("direct-IP once grant requires request and confinement digests")
		}
		key, err := hitl.DirectIPOncePermitKey(identity, actionDigest)
		if err != nil {
			return false, err
		}
		for _, evicted := range s.once.Store(key.String(), &onceGrantSlot{
			grant:         copied,
			rootSessionID: rootSession,
			sessionID:     strings.TrimSpace(identity.SessionID),
		}) {
			evicted.close()
		}
		return true, nil
	case hitl.ApprovalGrantCategoryControlPlane:
		cp := copied.Predicate.ControlPlane
		if cp == nil || !cp.Valid() {
			return false, errors.New("control-plane once grant requires a reviewed binding")
		}
		cpIdentity := confine.ControlPlaneInvocation{
			ProjectID:   cp.ProjectID,
			SessionID:   identity.SessionID,
			ToolCallID:  identity.ToolCallID,
			ExecutionID: identity.ExecutionID,
			NativeRead:  cp.NativeRead,
		}
		key, err := hitl.ControlPlaneOncePermitKey(cpIdentity, actionDigest)
		if err != nil {
			return false, err
		}
		if current, ok := s.once.Load(key.String()); ok && current != nil {
			if current.grant.OwnerOperationID == copied.OwnerOperationID &&
				current.grant.Predicate.ControlPlane != nil &&
				current.grant.Predicate.ControlPlane.Binding == cp.Binding {
				return false, nil
			}
			return false, errors.New("another control-plane review already names this action")
		}
		permit, err := confine.NewControlPlanePermit(cp.Binding, cpIdentity)
		if err != nil {
			return false, err
		}
		for _, evicted := range s.once.Store(key.String(), &onceGrantSlot{
			grant:              copied,
			rootSessionID:      rootSession,
			sessionID:          strings.TrimSpace(identity.SessionID),
			controlPlanePermit: permit,
		}) {
			evicted.close()
		}
		return true, nil
	default:
		return false, errors.New("unsupported once grant category")
	}
}

func (s *sessionGrants) hasOnce(key string) bool {
	if key == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	slot, ok := s.once.Load(key)
	return ok && slot != nil
}

func (s *sessionGrants) consumeOnce(key string, check func(hitl.ApprovalGrant) error) (hitl.ApprovalGrant, bool, error) {
	if key == "" {
		return hitl.ApprovalGrant{}, false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	slot, ok := s.once.LoadAndDelete(key)
	if !ok || slot == nil {
		return hitl.ApprovalGrant{}, false, nil
	}
	defer slot.close()
	if check != nil {
		if err := check(slot.grant); err != nil {
			return hitl.ApprovalGrant{}, false, err
		}
	}
	return copySecretGrant(slot.grant), true, nil
}

func (s *sessionGrants) revokeOnceByKey(key string) bool {
	if key == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	slot, ok := s.once.LoadAndDelete(key)
	if !ok || slot == nil {
		return false
	}
	slot.close()
	return true
}

func (s *sessionGrants) revokeOnceByID(id, operationID string) bool {
	if id == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	removed := false
	for key, slot := range s.once.Snapshot() {
		if slot == nil || slot.grant.ID != id {
			continue
		}
		if operationID != "" && slot.grant.OwnerOperationID != operationID {
			continue
		}
		s.once.Delete(key)
		slot.close()
		removed = true
	}
	return removed
}

func (s *sessionGrants) controlPlanePermit(identity confine.ControlPlaneInvocation, binding confine.ControlPlaneAccessBinding, actionDigest string) *confine.ControlPlanePermit {
	key, err := hitl.ControlPlaneOncePermitKey(identity, actionDigest)
	if err != nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	slot, ok := s.once.Load(key.String())
	if !ok || slot == nil || slot.grant.Predicate.ControlPlane == nil {
		return nil
	}
	if slot.grant.Predicate.ControlPlane.Binding != binding {
		return nil
	}
	return slot.controlPlanePermit
}

func (s *sessionGrants) releaseOnce(sessionID string, category hitl.ApprovalGrantCategory) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.releaseOnceLocked(sessionID, category)
}

func (s *sessionGrants) releaseOnceLocked(sessionID string, category hitl.ApprovalGrantCategory) {
	for key, slot := range s.once.Snapshot() {
		if slot == nil {
			continue
		}
		if slot.sessionID != sessionID && slot.rootSessionID != sessionID {
			continue
		}
		if category != "" && slot.grant.Predicate.Category != category {
			continue
		}
		s.once.Delete(key)
		slot.close()
	}
}

func (s *sessionGrants) findByID(id string) (hitl.ApprovalGrant, bool) {
	if id == "" {
		return hitl.ApprovalGrant{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sessionID, ok := s.byID[id]
	if !ok {
		return hitl.ApprovalGrant{}, false
	}
	set, ok := s.bySession.Load(sessionID)
	if !ok {
		return hitl.ApprovalGrant{}, false
	}
	grant, exists := set[id]
	if !exists {
		return hitl.ApprovalGrant{}, false
	}
	return copySecretGrant(grant), true
}

func (s *sessionGrants) restoreUnavailableSocketGrant(grant hitl.ApprovalGrant) bool {
	sessionID := strings.TrimSpace(grant.ChatSessionID)
	grant.ID = strings.TrimSpace(grant.ID)
	if sessionID == "" || grant.ID == "" {
		return false
	}
	targets := grant.SocketTargets()
	if len(targets) == 0 {
		return false
	}
	for _, t := range targets {
		if err := t.Binding.ValidateShape(); err != nil {
			return false
		}
		if strings.TrimSpace(t.ApprovedPath) == "" || strings.TrimSpace(t.ResolvedPath) == "" {
			return false
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	set, ok := s.bySession.Load(sessionID)
	if !ok || set == nil {
		set = map[string]hitl.ApprovalGrant{}
	}
	if _, exists := set[grant.ID]; exists {
		return false
	}
	grant.ChatSessionID = sessionID
	grant.Scope = hitl.ApprovalGrantScopeChat
	set[grant.ID] = copySecretGrant(grant)
	s.bySession.Store(sessionID, set)
	if s.byID == nil {
		s.byID = map[string]string{}
	}
	s.byID[grant.ID] = sessionID
	return true
}

func (s *sessionGrants) retireSocketGrant(sessionID, grantID, bindingKey string) {
	sessionID = strings.TrimSpace(sessionID)
	grantID = strings.TrimSpace(grantID)
	if sessionID == "" || grantID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	set, ok := s.bySession.Load(sessionID)
	if !ok {
		return
	}
	grant, exists := set[grantID]
	if !exists {
		return
	}
	matched := false
	for _, t := range grant.SocketTargets() {
		if t.Binding.Key() == bindingKey {
			matched = true
			break
		}
	}
	if !matched {
		return
	}
	s.closeSocketLeasesLocked(grantID)
	grant.Unavailable = true
	set[grantID] = grant
	s.bySession.Store(sessionID, set)
	s.scheduleExpiryLocked()
}

func (s *sessionGrants) closeSocketLeasesLocked(grantID string) {
	if s.socketLeases == nil {
		return
	}
	for _, lease := range s.socketLeases[grantID] {
		lease.Close()
	}
	delete(s.socketLeases, grantID)
}

// scheduleExpiryLocked arms one timer for the first grant whose end the store
// must act on: a socket lease to release or a local port to announce.
func (s *sessionGrants) scheduleExpiryLocked() {
	if s.expiry != nil {
		s.expiry.Stop()
		s.expiry = nil
	}
	var next time.Time
	for id, sessionID := range s.byID {
		set, _ := s.bySession.Load(sessionID)
		grant, exists := set[id]
		_, leased := s.socketLeases[id]
		if !exists || grant.ExpiresAt == nil || !leased && grant.Predicate.LocalPort == nil {
			continue
		}
		if next.IsZero() || grant.ExpiresAt.Before(next) {
			next = *grant.ExpiresAt
		}
	}
	if !next.IsZero() {
		s.expiry = time.AfterFunc(time.Until(next), func() { s.expire(time.Now()) })
	}
}

func (s *sessionGrants) expire(now time.Time) {
	s.dropExpiredLocalPorts(now)
	s.expireSocketLeases(now)
	s.portGrantsEnded.Announce()
}

func (s *sessionGrants) dropExpiredLocalPorts(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, sessionID := range s.byID {
		set, _ := s.bySession.Load(sessionID)
		grant, exists := set[id]
		if exists && grant.Predicate.LocalPort != nil && grant.ExpiresAt != nil && !grant.ExpiresAt.After(now) {
			delete(set, id)
			delete(s.byID, id)
		}
	}
}

func (s *sessionGrants) expireSocketLeases(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	for id := range s.socketLeases {
		sessionID, ok := s.byID[id]
		if !ok {
			s.closeSocketLeasesLocked(id)
			continue
		}
		set, ok := s.bySession.Load(sessionID)
		if !ok {
			s.closeSocketLeasesLocked(id)
			continue
		}
		grant, exists := set[id]
		if !exists || (grant.ExpiresAt != nil && !grant.ExpiresAt.After(now)) {
			s.closeSocketLeasesLocked(id)
			if exists {
				grant.Unavailable = true
				set[id] = grant
				s.bySession.Store(sessionID, set)
			}
		}
	}
	s.scheduleExpiryLocked()
}

func (s *sessionGrants) close() {
	defer s.portGrantsEnded.Announce()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	if s.expiry != nil {
		s.expiry.Stop()
		s.expiry = nil
	}
	for id := range s.socketLeases {
		s.closeSocketLeasesLocked(id)
	}
	for sessionID := range s.bySession.Snapshot() {
		s.bySession.Delete(sessionID)
	}
	s.byID = nil
	for _, slot := range s.once.Snapshot() {
		slot.close()
	}
	s.once.Clear()
}

// AcquireSocketLeasesLocked handles socket lease acquisition and stale-owner retirement
// when putting a chat socket grant. Returns (leases, ok).
func (s *sessionGrants) acquireChatSocketLeasesLocked(sessionID string, set map[string]hitl.ApprovalGrant, grant hitl.ApprovalGrant) ([]*socketref.Lease, bool) {
	targets := grant.SocketTargets()
	if len(targets) == 0 || grant.Unavailable {
		return nil, true
	}
	leases := make([]*socketref.Lease, 0, len(targets))
	closeAll := func() {
		for _, l := range leases {
			l.Close()
		}
	}
	for _, target := range targets {
		if target.Binding.Mode() == socketref.RetainedObject {
			lease, err := target.Binding.Acquire()
			if err != nil {
				closeAll()
				return nil, false
			}
			leases = append(leases, lease)
		}
	}
	// Retire any prior chat socket grant on the same approved path with a different retained-object binding.
	newByPath := make(map[string]string, len(targets))
	for _, t := range targets {
		if t.Binding.Mode() == socketref.RetainedObject {
			newByPath[strings.TrimSpace(t.ApprovedPath)] = hitl.SocketTargetKey(t.ApprovedPath, t.ResolvedPath, t.Binding)
		}
	}
	if len(newByPath) > 0 {
		for priorID, prior := range set {
			if priorID == grant.ID {
				continue
			}
			for _, pt := range prior.SocketTargets() {
				if pt.Binding.Mode() != socketref.RetainedObject {
					continue
				}
				wantKey, samePath := newByPath[strings.TrimSpace(pt.ApprovedPath)]
				if samePath && hitl.SocketTargetKey(pt.ApprovedPath, pt.ResolvedPath, pt.Binding) != wantKey {
					s.closeSocketLeasesLocked(priorID)
					prior.Unavailable = true
					set[priorID] = prior
					break
				}
			}
		}
	}
	_ = sessionID
	return leases, true
}
