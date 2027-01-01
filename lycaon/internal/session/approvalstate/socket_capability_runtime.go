package approvalstate

import (
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/socketref"
)

// SocketCapabilityRuntime is a view over the gate's unified grant store for
// AF_UNIX enforcement checks and one-use permits.
type SocketCapabilityRuntime struct {
	mu    sync.RWMutex
	store hitl.CapabilityGrantStore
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

// ReplacedSockets names the requested paths that the chat was allowed to use
// while another socket stood there. An answer whose time ran out names none.
func (r *SocketCapabilityRuntime) ReplacedSockets(rootSessionID string, requested []confine.SocketGrant) []string {
	store := r.grantStore()
	if store == nil || strings.TrimSpace(rootSessionID) == "" {
		return nil
	}
	now := time.Now().UTC()
	replaced := map[string]bool{}
	for _, grant := range store.ListGrants(rootSessionID) {
		if grant.Scope != hitl.ApprovalGrantScopeChat || !isSocketGrant(grant) || (grant.ExpiresAt != nil && !grant.ExpiresAt.After(now)) {
			continue
		}
		for _, target := range grant.SocketTargets() {
			for _, want := range requested {
				if target.ApprovedPath == want.ApprovedPath && target.Binding.Mode() == socketref.RetainedObject && !target.Binding.SameObject(want.Binding) {
					replaced[want.ApprovedPath] = true
				}
			}
		}
	}
	return slices.Sorted(maps.Keys(replaced))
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
	permitKey, err := hitl.SocketOncePermitKey(identity, actionDigest, g)
	if err != nil {
		return false, errSocketPermitMismatch
	}
	wantKey := socketGrantPairKey(g)
	_, ok, err := store.ConsumeOnceGrant(permitKey.String(), func(grant hitl.ApprovalGrant) error {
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
		if permitKey, err := hitl.SocketOncePermitKey(identity, strings.TrimSpace(actionDigest), req); err == nil && store.HasOnceGrant(permitKey.String()) {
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
