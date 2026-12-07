package approvalstate

import (
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/socketref"
)

// SocketCapabilityRuntime is a view over the gate's unified grant store for
// AF_UNIX chat grants and one-use permits.
type SocketCapabilityRuntime struct {
	mu    sync.RWMutex
	store hitl.CapabilityGrantStore
}

// SocketChatGrant is a projected view of a chat-scoped AF_UNIX grant.
type SocketChatGrant struct {
	ID           string
	ApprovedPath string
	ResolvedPath string
	Binding      socketref.Binding
	Unavailable  bool
	CreatedAt    time.Time
	// ExpiresAt bounds the grant; nil means the chat's lifetime.
	ExpiresAt          *time.Time
	SourceCheckpointID string
	SourceActionDigest string
}

var errSocketPermitMismatch = errors.New("session: socket permit mismatch")

// NewSocketCapabilityRuntime constructs a socket capability view over store,
// or an isolated in-memory gate store when store is omitted.
func NewSocketCapabilityRuntime(stores ...hitl.CapabilityGrantStore) *SocketCapabilityRuntime {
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
	return &SocketCapabilityRuntime{store: store}
}

// SetGrantStore attaches this view to the shared gate grant store.
func (r *SocketCapabilityRuntime) SetGrantStore(store hitl.CapabilityGrantStore) {
	if r == nil || store == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.store = store
}

func (r *SocketCapabilityRuntime) grantStore() hitl.CapabilityGrantStore {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.store
}

// AppliedGrants revalidates the chat's live socket grants for one execution boundary.
func (r *SocketCapabilityRuntime) AppliedGrants(rootSessionID string) []confine.SocketGrant {
	store := r.grantStore()
	if store == nil || strings.TrimSpace(rootSessionID) == "" {
		return nil
	}
	now := time.Now().UTC()
	seen := map[string]struct{}{}
	var out []confine.SocketGrant
	for _, grant := range store.ListGrants(rootSessionID) {
		if grant.Scope != hitl.ApprovalGrantScopeChat || !isSocketGrant(grant) || grant.Unavailable {
			continue
		}
		if grant.ExpiresAt != nil && !grant.ExpiresAt.After(now) {
			continue
		}
		for _, target := range grant.SocketTargets() {
			g := confine.SocketGrant{ApprovedPath: target.ApprovedPath, ResolvedPath: target.ResolvedPath, Binding: target.Binding}
			if err := confine.RevalidateSocketGrant(g); err != nil {
				if target.Binding.Mode() == socketref.RetainedObject {
					store.RetireSocketGrant(rootSessionID, grant.ID, target.Binding.Key())
				}
				continue
			}
			key := socketGrantPairKey(g)
			if _, exists := seen[key]; exists {
				continue
			}
			seen[key] = struct{}{}
			out = append(out, g)
		}
	}
	if len(out) == 0 {
		return nil
	}
	if len(out) > confine.MaxSocketGrants {
		out = out[len(out)-confine.MaxSocketGrants:]
	}
	return out
}

// ListChatGrants projects chat socket grants for one session, including unavailable intent.
func (r *SocketCapabilityRuntime) ListChatGrants(rootSessionID string) []SocketChatGrant {
	store := r.grantStore()
	if store == nil || strings.TrimSpace(rootSessionID) == "" {
		return nil
	}
	var out []SocketChatGrant
	for _, grant := range store.ListGrants(rootSessionID) {
		if grant.Scope != hitl.ApprovalGrantScopeChat || !isSocketGrant(grant) {
			continue
		}
		out = append(out, projectSocketChatGrants(grant)...)
	}
	return out
}

// ListAllChatGrants groups chat socket grants by root session.
func (r *SocketCapabilityRuntime) ListAllChatGrants() map[string][]SocketChatGrant {
	store := r.grantStore()
	if store == nil {
		return nil
	}
	out := map[string][]SocketChatGrant{}
	for _, grant := range store.ListGrants("") {
		if grant.Scope != hitl.ApprovalGrantScopeChat || !isSocketGrant(grant) || grant.ChatSessionID == "" {
			continue
		}
		out[grant.ChatSessionID] = append(out[grant.ChatSessionID], projectSocketChatGrants(grant)...)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// GrantChat records a chat-scoped socket grant in the gate's store.
func (r *SocketCapabilityRuntime) GrantChat(rootSessionID string, g confine.SocketGrant, grantID, checkpointID, actionDigest string, expiresAt *time.Time) bool {
	store := r.grantStore()
	if store == nil {
		return false
	}
	rootSessionID = strings.TrimSpace(rootSessionID)
	g = normalizeSocketGrant(g)
	grantID = strings.TrimSpace(grantID)
	if rootSessionID == "" || g.ApprovedPath == "" || g.ResolvedPath == "" || grantID == "" {
		return false
	}
	if confine.RevalidateSocketGrant(g) != nil {
		return false
	}
	target := hitl.ApprovalSocketTarget{ApprovedPath: g.ApprovedPath, ResolvedPath: g.ResolvedPath, Binding: g.Binding}
	targets := []hitl.ApprovalSocketTarget{target}
	if existing, ok := store.FindGrantByID(grantID); ok && existing.Scope == hitl.ApprovalGrantScopeChat && existing.ChatSessionID == rootSessionID && isSocketGrant(existing) {
		now := time.Now().UTC()
		if existing.ExpiresAt == nil || existing.ExpiresAt.After(now) {
			if !existing.Unavailable {
				if existing.Predicate.Socket != nil && existing.Predicate.Socket.Matches(g) {
					return false
				}
				targets = append(existing.SocketTargets(), target)
				_, _ = store.RevokeGrant(grantID)
			}
		}
	}
	subj := &hitl.SocketSubject{Targets: targets}
	grant := hitl.ApprovalGrant{
		ID:               grantID,
		Scope:            hitl.ApprovalGrantScopeChat,
		ChatSessionID:    rootSessionID,
		Predicate:        hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategorySocketPath, Pattern: subj.Pattern(), Socket: subj},
		Title:            "Allow local service for this chat",
		Coverage:         "connect to `" + g.ApprovedPath + "`",
		GrantedAt:        time.Now().UTC(),
		ExpiresAt:        cloneSocketExpiry(expiresAt),
		ExpiresWhen:      hitl.ExpiresWhenChatDeleted,
		ReaskWhen:        "the socket target, task, or confinement changes",
		ApprovedPath:     g.ApprovedPath,
		ResolvedPath:     g.ResolvedPath,
		Binding:          g.Binding,
		Source:           "checkpoint",
		OwnerOperationID: strings.TrimSpace(checkpointID),
	}
	if expiresAt != nil {
		grant.Title = "Allow local service for 1 day"
		grant.ExpiresWhen = hitl.ExpiresIn1DayOrChatDeleted
	}
	created, err := store.ApplyGrant(grant)
	return err == nil && created
}

// RestoreChatIntent restores saved socket intent without acquiring a live object lease.
func (r *SocketCapabilityRuntime) RestoreChatIntent(rootSessionID string, record SocketChatGrant) bool {
	store := r.grantStore()
	if store == nil {
		return false
	}
	if record.Binding.Mode() != socketref.RetainedObject && record.Binding.Mode() != socketref.KernelPathname && record.Binding.Mode() != socketref.NoRealization {
		return false
	}
	record.ID = strings.TrimSpace(record.ID)
	if record.ID == "" || record.ApprovedPath == "" || record.ResolvedPath == "" {
		return false
	}
	unavailable := record.Binding.Mode() != socketref.KernelPathname || socketref.Platform().Command != socketref.KernelPathname
	subj := &hitl.SocketSubject{Targets: []hitl.ApprovalSocketTarget{{
		ApprovedPath: record.ApprovedPath, ResolvedPath: record.ResolvedPath, Binding: record.Binding,
	}}}
	return store.RestoreUnavailableSocketGrant(hitl.ApprovalGrant{
		ID:               record.ID,
		Scope:            hitl.ApprovalGrantScopeChat,
		ChatSessionID:    strings.TrimSpace(rootSessionID),
		Predicate:        hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategorySocketPath, Pattern: subj.Pattern(), Socket: subj},
		Title:            "Allow local service for this chat",
		Coverage:         "connect to `" + record.ApprovedPath + "`",
		GrantedAt:        record.CreatedAt,
		ExpiresAt:        cloneSocketExpiry(record.ExpiresAt),
		ExpiresWhen:      hitl.ExpiresWhenChatDeleted,
		ReaskWhen:        "the socket target, task, or confinement changes",
		ApprovedPath:     record.ApprovedPath,
		ResolvedPath:     record.ResolvedPath,
		Binding:          record.Binding,
		Unavailable:      unavailable,
		Source:           "checkpoint",
		OwnerOperationID: strings.TrimSpace(record.SourceCheckpointID),
	})
}

// RevokeByID removes the chat socket grant by opaque id.
func (r *SocketCapabilityRuntime) RevokeByID(id string) (SocketChatGrant, bool) {
	return r.revokeByIDInstalledBy(id, "")
}

// RevokeByIDInstalledBy removes a chat socket grant only when its installing checkpoint matches.
func (r *SocketCapabilityRuntime) RevokeByIDInstalledBy(id, checkpointID string) (SocketChatGrant, bool) {
	checkpointID = strings.TrimSpace(checkpointID)
	if checkpointID == "" {
		return SocketChatGrant{}, false
	}
	return r.revokeByIDInstalledBy(id, checkpointID)
}

func (r *SocketCapabilityRuntime) revokeByIDInstalledBy(id, checkpointID string) (SocketChatGrant, bool) {
	store := r.grantStore()
	if store == nil {
		return SocketChatGrant{}, false
	}
	found, ok := store.FindGrantByID(id)
	if !ok || found.Scope != hitl.ApprovalGrantScopeChat || !isSocketGrant(found) {
		return SocketChatGrant{}, false
	}
	if checkpointID != "" && found.OwnerOperationID != checkpointID {
		return SocketChatGrant{}, false
	}
	var revoked bool
	var err error
	if checkpointID == "" {
		revoked, err = store.RevokeGrant(id)
	} else {
		revoked, err = store.RevokeGrantInstalledBy(id, checkpointID)
	}
	if err != nil || !revoked {
		return SocketChatGrant{}, false
	}
	projected := projectSocketChatGrants(found)
	if len(projected) == 0 {
		return SocketChatGrant{ID: found.ID}, true
	}
	return projected[0], true
}

// FindByID locates a chat socket grant by opaque id.
func (r *SocketCapabilityRuntime) FindByID(id string) (SocketChatGrant, string, bool) {
	store := r.grantStore()
	if store == nil {
		return SocketChatGrant{}, "", false
	}
	found, ok := store.FindGrantByID(id)
	if !ok || found.Scope != hitl.ApprovalGrantScopeChat || !isSocketGrant(found) {
		return SocketChatGrant{}, "", false
	}
	projected := projectSocketChatGrants(found)
	if len(projected) == 0 {
		return SocketChatGrant{ID: found.ID}, found.ChatSessionID, true
	}
	return projected[0], found.ChatSessionID, true
}

// IssuePermit mints an ephemeral scope=once socket grant in the gate store.
func (r *SocketCapabilityRuntime) IssuePermit(rootSessionID string, identity hitl.EffectPermitIdentity, actionDigest string, g confine.SocketGrant) {
	store := r.grantStore()
	if store == nil {
		return
	}
	g = normalizeSocketGrant(g)
	actionDigest = strings.TrimSpace(actionDigest)
	if g.ApprovedPath == "" || g.ResolvedPath == "" || !identity.Valid() || actionDigest == "" {
		return
	}
	delta := hitl.SocketOnceGrantDelta(rootSessionID, identity, actionDigest, []hitl.ApprovalSocketTarget{{
		ApprovedPath: g.ApprovedPath, ResolvedPath: g.ResolvedPath, Binding: g.Binding,
	}})
	_, _ = store.ApplyGrant(*delta.Grant)
}

// RevokePermit removes an unconsumed socket once-grant during approval rollback.
func (r *SocketCapabilityRuntime) RevokePermit(identity hitl.EffectPermitIdentity, actionDigest string, g confine.SocketGrant) {
	store := r.grantStore()
	if store == nil || !identity.Valid() {
		return
	}
	store.RevokeOnceGrantByKey(hitl.SocketOncePermitKey(identity, strings.TrimSpace(actionDigest), normalizeSocketGrant(g)))
}

// ConsumePermit atomically consumes a scope=once socket grant for the invocation.
func (r *SocketCapabilityRuntime) ConsumePermit(identity hitl.EffectPermitIdentity, actionDigest string, g confine.SocketGrant) (bool, error) {
	store := r.grantStore()
	if store == nil {
		return false, errSocketPermitMismatch
	}
	g = normalizeSocketGrant(g)
	actionDigest = strings.TrimSpace(actionDigest)
	if !identity.Valid() || actionDigest == "" || g.ApprovedPath == "" || g.ResolvedPath == "" {
		return false, errSocketPermitMismatch
	}
	wantKey := socketGrantPairKey(g)
	_, ok, err := store.ConsumeOnceGrant(hitl.SocketOncePermitKey(identity, actionDigest, g), func(grant hitl.ApprovalGrant) error {
		for _, t := range grant.SocketTargets() {
			if socketGrantPairKey(confine.SocketGrant{ApprovedPath: t.ApprovedPath, ResolvedPath: t.ResolvedPath, Binding: t.Binding}) == wantKey {
				return nil
			}
		}
		return errSocketPermitMismatch
	})
	return ok, err
}

// AuthorizedGrants returns the subset of requested grants covered by a chat grant
// or an unconsumed scope=once grant for this invocation.
func (r *SocketCapabilityRuntime) AuthorizedGrants(rootSessionID string, identity hitl.EffectPermitIdentity, actionDigest string, requested []confine.SocketGrant) []confine.SocketGrant {
	store := r.grantStore()
	if store == nil || !identity.Valid() || len(requested) == 0 {
		return nil
	}
	chatByPair := map[string]confine.SocketGrant{}
	for _, g := range r.AppliedGrants(rootSessionID) {
		chatByPair[socketGrantPairKey(g)] = g
	}
	out := make([]confine.SocketGrant, 0, len(requested))
	for _, req := range requested {
		req = normalizeSocketGrant(req)
		key := socketGrantPairKey(req)
		if tg, ok := chatByPair[key]; ok {
			out = append(out, tg)
			continue
		}
		if store.HasOnceGrant(hitl.SocketOncePermitKey(identity, strings.TrimSpace(actionDigest), req)) {
			out = append(out, req)
		}
	}
	return out
}

// ReleaseRun clears per-call socket once-grants; approved chat grants last for the chat.
func (r *SocketCapabilityRuntime) ReleaseRun(rootSessionID string) {
	if store := r.grantStore(); store != nil {
		store.ReleaseOnceCategory(rootSessionID, hitl.ApprovalGrantCategorySocketPath)
	}
}

// ForgetSession releases chat and once grants when the chat is disposed.
func (r *SocketCapabilityRuntime) ForgetSession(rootSessionID string) {
	if store := r.grantStore(); store != nil {
		store.ForgetSession(rootSessionID)
	}
}

// Close releases runtime socket leases on shutdown.
func (r *SocketCapabilityRuntime) Close() {
	if store := r.grantStore(); store != nil {
		store.Close()
	}
}

func isSocketGrant(grant hitl.ApprovalGrant) bool {
	return grant.Predicate.Category == hitl.ApprovalGrantCategorySocketPath ||
		grant.Predicate.Category == hitl.ApprovalGrantCategorySocketCapability ||
		grant.Predicate.Socket != nil
}

func projectSocketChatGrants(grant hitl.ApprovalGrant) []SocketChatGrant {
	targets := grant.SocketTargets()
	out := make([]SocketChatGrant, 0, len(targets))
	for _, t := range targets {
		out = append(out, SocketChatGrant{
			ID:                 grant.ID,
			ApprovedPath:       t.ApprovedPath,
			ResolvedPath:       t.ResolvedPath,
			Binding:            t.Binding,
			Unavailable:        grant.Unavailable,
			CreatedAt:          grant.GrantedAt,
			ExpiresAt:          cloneSocketExpiry(grant.ExpiresAt),
			SourceCheckpointID: grant.OwnerOperationID,
		})
	}
	return out
}

func cloneSocketExpiry(expiry *time.Time) *time.Time {
	if expiry == nil {
		return nil
	}
	value := *expiry
	return &value
}

func normalizeSocketGrant(g confine.SocketGrant) confine.SocketGrant {
	return confine.SocketGrant{
		ApprovedPath: strings.TrimSpace(g.ApprovedPath),
		ResolvedPath: strings.TrimSpace(g.ResolvedPath),
		Binding:      g.Binding,
	}
}

func socketGrantPairKey(g confine.SocketGrant) string {
	g = normalizeSocketGrant(g)
	return hitl.SocketTargetKey(g.ApprovedPath, g.ResolvedPath, g.Binding)
}
