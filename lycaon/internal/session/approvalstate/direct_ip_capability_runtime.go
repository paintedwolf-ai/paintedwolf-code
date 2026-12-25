package approvalstate

import (
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/settings"
)

// DirectIPCapabilityRuntime is a view over the gate's unified grant store for
// direct-IP enforcement checks and one-use permits.
type DirectIPCapabilityRuntime struct {
	mu    sync.RWMutex
	store hitl.CapabilityGrantStore
}

var errDirectIPPermitMismatch = errors.New("session: direct IP permit mismatch")

// NewDirectIPCapabilityRuntime constructs a direct-IP capability view over store,
// or an isolated in-memory gate store when store is omitted.
func NewDirectIPCapabilityRuntime(stores ...hitl.CapabilityGrantStore) *DirectIPCapabilityRuntime {
	var store hitl.CapabilityGrantStore
	for _, s := range stores {
		if s != nil {
			store = s
			break
		}
	}
	if store == nil {
		store = settings.NewMemoryCapabilityGrantStore()
	}
	return &DirectIPCapabilityRuntime{store: store}
}

// SetGrantStore attaches this view to the shared gate grant store.
func (r *DirectIPCapabilityRuntime) SetGrantStore(store hitl.CapabilityGrantStore) {
	if r == nil || store == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.store = store
}

func (r *DirectIPCapabilityRuntime) grantStore() hitl.CapabilityGrantStore {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.store
}

// LeaseCovers reports whether a live chat grant authorizes this direct-IP lease.
func (r *DirectIPCapabilityRuntime) LeaseCovers(chatSessionID string, lease hitl.DirectIPLease) bool {
	store := r.grantStore()
	if store == nil || strings.TrimSpace(chatSessionID) == "" {
		return false
	}
	if !lease.Complete() && strings.TrimSpace(lease.ChatConfinementDigest) == "" {
		return false
	}
	now := time.Now().UTC()
	for _, grant := range store.ListGrants(chatSessionID) {
		if grant.Scope != hitl.ApprovalGrantScopeChat || grant.Predicate.DirectIP == nil {
			continue
		}
		if grant.ExpiresAt != nil && !grant.ExpiresAt.After(now) {
			continue
		}
		if grant.Predicate.DirectIP.Matches(lease) {
			return true
		}
	}
	return false
}

// IssuePermit mints an ephemeral scope=once direct-IP grant in the gate store.
func (r *DirectIPCapabilityRuntime) IssuePermit(identity hitl.EffectPermitIdentity, actionDigest, requestDigest, confinementDigest string) {
	store := r.grantStore()
	if store == nil {
		return
	}
	actionDigest = strings.TrimSpace(actionDigest)
	requestDigest = strings.TrimSpace(requestDigest)
	confinementDigest = strings.TrimSpace(confinementDigest)
	if !identity.Valid() || actionDigest == "" || requestDigest == "" || confinementDigest == "" {
		return
	}
	delta := hitl.DirectIPOnceGrantDelta(identity, hitl.DirectIPLease{
		ActionDigest:      actionDigest,
		RequestDigest:     requestDigest,
		ConfinementDigest: confinementDigest,
	})
	_, _ = store.ApplyGrant(*delta.Grant)
}

// RevokePermit removes an unconsumed direct-IP once-grant during approval rollback.
func (r *DirectIPCapabilityRuntime) RevokePermit(identity hitl.EffectPermitIdentity, actionDigest string) {
	store := r.grantStore()
	if store == nil || !identity.Valid() {
		return
	}
	if key, err := hitl.DirectIPOncePermitKey(identity, strings.TrimSpace(actionDigest)); err == nil {
		store.RevokeOnceGrantByKey(key.String())
	}
}

// ConsumePermit atomically consumes a scope=once direct-IP grant for the invocation.
func (r *DirectIPCapabilityRuntime) ConsumePermit(identity hitl.EffectPermitIdentity, actionDigest, requestDigest, confinementDigest string) (bool, error) {
	store := r.grantStore()
	if store == nil {
		return false, errDirectIPPermitMismatch
	}
	actionDigest = strings.TrimSpace(actionDigest)
	requestDigest = strings.TrimSpace(requestDigest)
	confinementDigest = strings.TrimSpace(confinementDigest)
	if !identity.Valid() || actionDigest == "" || requestDigest == "" || confinementDigest == "" {
		return false, errDirectIPPermitMismatch
	}
	permitKey, err := hitl.DirectIPOncePermitKey(identity, actionDigest)
	if err != nil {
		return false, errDirectIPPermitMismatch
	}
	_, ok, err := store.ConsumeOnceGrant(permitKey.String(), func(grant hitl.ApprovalGrant) error {
		if grant.Permit == nil ||
			grant.Permit.RequestDigest != requestDigest ||
			grant.Permit.ConfinementDigest != confinementDigest {
			return errDirectIPPermitMismatch
		}
		return nil
	})
	return ok, err
}

// Authorized reports whether an unconsumed scope=once direct-IP grant exists for this invocation.
func (r *DirectIPCapabilityRuntime) Authorized(identity hitl.EffectPermitIdentity, actionDigest string) bool {
	store := r.grantStore()
	if store == nil {
		return false
	}
	actionDigest = strings.TrimSpace(actionDigest)
	if !identity.Valid() || actionDigest == "" {
		return false
	}
	permitKey, err := hitl.DirectIPOncePermitKey(identity, actionDigest)
	if err != nil {
		return false
	}
	return store.HasOnceGrant(permitKey.String())
}

// ReleaseRun clears per-call direct-IP once-grants; approved chat grants last for the chat.
func (r *DirectIPCapabilityRuntime) ReleaseRun(rootSessionID string) {
	if store := r.grantStore(); store != nil {
		store.ReleaseOnceCategory(rootSessionID, hitl.ApprovalGrantCategoryDirectIP)
	}
}

// ForgetSession releases chat and once grants when the chat is disposed.
func (r *DirectIPCapabilityRuntime) ForgetSession(rootSessionID string) {
	if store := r.grantStore(); store != nil {
		store.ForgetSession(rootSessionID)
	}
}
