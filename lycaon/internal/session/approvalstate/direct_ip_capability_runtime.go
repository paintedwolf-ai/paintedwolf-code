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
// direct-IP chat grants and one-use permits.
type DirectIPCapabilityRuntime struct {
	mu    sync.RWMutex
	store hitl.CapabilityGrantStore
}

// DirectIPChatGrant is a projected view of a chat-scoped direct-IP grant.
type DirectIPChatGrant struct {
	ID                    string
	ActionDigest          string
	RequestDigest         string
	ConfinementDigest     string
	ChatConfinementDigest string
	DeclaredDestinations  []string
	CommandSummary        string
	CreatedAt             time.Time
	// ExpiresAt bounds the lease; nil means the chat's lifetime.
	ExpiresAt          *time.Time
	SourceCheckpointID string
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

// GrantChat records a direct-IP chat grant in the gate's store.
func (r *DirectIPCapabilityRuntime) GrantChat(chatSessionID string, lease hitl.DirectIPLease, grantID, checkpointID string, expiresAt *time.Time) bool {
	store := r.grantStore()
	if store == nil || strings.TrimSpace(grantID) == "" || strings.TrimSpace(chatSessionID) == "" {
		return false
	}
	if !lease.Complete() && strings.TrimSpace(lease.ChatConfinementDigest) == "" {
		return false
	}
	subj := &hitl.DirectIPSubject{Lease: hitl.DirectIPLease{
		ActionDigest:          strings.TrimSpace(lease.ActionDigest),
		RequestDigest:         strings.TrimSpace(lease.RequestDigest),
		ConfinementDigest:     strings.TrimSpace(lease.ConfinementDigest),
		ChatConfinementDigest: strings.TrimSpace(lease.ChatConfinementDigest),
		DeclaredDestinations:  append([]string(nil), lease.DeclaredDestinations...),
		CommandSummary:        strings.TrimSpace(lease.CommandSummary),
	}}
	pattern := subj.Pattern()
	grant := hitl.ApprovalGrant{
		ID:               strings.TrimSpace(grantID),
		Scope:            hitl.ApprovalGrantScopeChat,
		ChatSessionID:    strings.TrimSpace(chatSessionID),
		Predicate:        hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryDirectIP, Pattern: pattern, DirectIP: subj},
		Title:            "Allow direct network for this chat",
		Coverage:         "`" + pattern + "`, reaching the network unobserved",
		GrantedAt:        time.Now().UTC(),
		ExpiresAt:        cloneSocketExpiry(expiresAt),
		ExpiresWhen:      hitl.ExpiresWhenChatDeleted,
		ReaskWhen:        "the command, its declared destinations, or the confinement changes",
		Source:           "checkpoint",
		OwnerOperationID: strings.TrimSpace(checkpointID),
	}
	if expiresAt != nil {
		grant.Title = "Allow direct network for 1 day"
		grant.ExpiresWhen = hitl.ExpiresIn1DayOrChatDeleted
	}
	created, err := store.ApplyGrant(grant)
	return err == nil && created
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

// ListChatGrants projects chat direct-IP grants for one session.
func (r *DirectIPCapabilityRuntime) ListChatGrants(chatSessionID string) []DirectIPChatGrant {
	store := r.grantStore()
	if store == nil || strings.TrimSpace(chatSessionID) == "" {
		return nil
	}
	var out []DirectIPChatGrant
	for _, grant := range store.ListGrants(chatSessionID) {
		if grant.Scope != hitl.ApprovalGrantScopeChat || grant.Predicate.DirectIP == nil {
			continue
		}
		out = append(out, projectDirectIPChatGrant(grant))
	}
	return out
}

// ListAllChatGrants groups chat direct-IP grants by chat session.
func (r *DirectIPCapabilityRuntime) ListAllChatGrants() map[string][]DirectIPChatGrant {
	store := r.grantStore()
	if store == nil {
		return nil
	}
	out := map[string][]DirectIPChatGrant{}
	for _, grant := range store.ListGrants("") {
		if grant.Scope != hitl.ApprovalGrantScopeChat || grant.Predicate.DirectIP == nil || grant.ChatSessionID == "" {
			continue
		}
		out[grant.ChatSessionID] = append(out[grant.ChatSessionID], projectDirectIPChatGrant(grant))
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// FindByID locates a chat direct-IP grant by opaque id.
func (r *DirectIPCapabilityRuntime) FindByID(id string) (DirectIPChatGrant, string, bool) {
	store := r.grantStore()
	if store == nil {
		return DirectIPChatGrant{}, "", false
	}
	found, ok := store.FindGrantByID(id)
	if !ok || found.Scope != hitl.ApprovalGrantScopeChat || found.Predicate.DirectIP == nil {
		return DirectIPChatGrant{}, "", false
	}
	return projectDirectIPChatGrant(found), found.ChatSessionID, true
}

// RevokeByID removes one direct-IP chat grant by opaque id.
func (r *DirectIPCapabilityRuntime) RevokeByID(id string) (DirectIPChatGrant, bool) {
	return r.revokeByIDInstalledBy(id, "")
}

// RevokeByIDInstalledBy removes a direct-IP chat grant only when its installing checkpoint matches.
func (r *DirectIPCapabilityRuntime) RevokeByIDInstalledBy(id, checkpointID string) (DirectIPChatGrant, bool) {
	checkpointID = strings.TrimSpace(checkpointID)
	if checkpointID == "" {
		return DirectIPChatGrant{}, false
	}
	return r.revokeByIDInstalledBy(id, checkpointID)
}

func (r *DirectIPCapabilityRuntime) revokeByIDInstalledBy(id, checkpointID string) (DirectIPChatGrant, bool) {
	store := r.grantStore()
	if store == nil {
		return DirectIPChatGrant{}, false
	}
	found, ok := store.FindGrantByID(id)
	if !ok || found.Scope != hitl.ApprovalGrantScopeChat || found.Predicate.DirectIP == nil {
		return DirectIPChatGrant{}, false
	}
	if checkpointID != "" && found.OwnerOperationID != checkpointID {
		return DirectIPChatGrant{}, false
	}
	var revoked bool
	var err error
	if checkpointID == "" {
		revoked, err = store.RevokeGrant(id)
	} else {
		revoked, err = store.RevokeGrantInstalledBy(id, checkpointID)
	}
	if err != nil || !revoked {
		return DirectIPChatGrant{}, false
	}
	return projectDirectIPChatGrant(found), true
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
	store.RevokeOnceGrantByKey(hitl.DirectIPOncePermitKey(identity, strings.TrimSpace(actionDigest)))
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
	_, ok, err := store.ConsumeOnceGrant(hitl.DirectIPOncePermitKey(identity, actionDigest), func(grant hitl.ApprovalGrant) error {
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
	return store.HasOnceGrant(hitl.DirectIPOncePermitKey(identity, actionDigest))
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

func projectDirectIPChatGrant(grant hitl.ApprovalGrant) DirectIPChatGrant {
	var lease hitl.DirectIPLease
	if grant.Predicate.DirectIP != nil {
		lease = grant.Predicate.DirectIP.Lease
	}
	return DirectIPChatGrant{
		ID:                    grant.ID,
		ActionDigest:          lease.ActionDigest,
		RequestDigest:         lease.RequestDigest,
		ConfinementDigest:     lease.ConfinementDigest,
		ChatConfinementDigest: lease.ChatConfinementDigest,
		DeclaredDestinations:  append([]string(nil), lease.DeclaredDestinations...),
		CommandSummary:        lease.CommandSummary,
		CreatedAt:             grant.GrantedAt,
		ExpiresAt:             cloneSocketExpiry(grant.ExpiresAt),
		SourceCheckpointID:    grant.OwnerOperationID,
	}
}
