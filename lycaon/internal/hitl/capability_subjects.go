package hitl

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hostscope"
	"github.com/lycaon/lycaon/internal/identitykey"
	"github.com/lycaon/lycaon/internal/socketref"
	"github.com/lycaon/lycaon/pkg/pathglob"
)

// SocketSubject is the canonical AF_UNIX socket grant subject, preserving
// retained-object bindings without widening to containing directories.
type SocketSubject struct {
	Targets []ApprovalSocketTarget `json:"targets,omitempty" yaml:"targets,omitempty"`
}

// SocketTargetKey returns the canonical identity key for one socket target.
func SocketTargetKey(approvedPath, resolvedPath string, binding socketref.Binding) string {
	return strings.TrimSpace(approvedPath) + "\x00" + strings.TrimSpace(resolvedPath) + "\x00" + binding.Key()
}

// Valid reports whether the subject names at least one well-formed socket target.
func (s SocketSubject) Valid() bool {
	if len(s.Targets) == 0 {
		return false
	}
	for _, target := range s.Targets {
		if strings.TrimSpace(target.ApprovedPath) == "" || strings.TrimSpace(target.ResolvedPath) == "" {
			return false
		}
		if err := target.Binding.ValidateShape(); err != nil {
			return false
		}
	}
	return true
}

// Key returns the canonical, order-independent identity key for this socket subject.
func (s SocketSubject) Key() string {
	if len(s.Targets) == 0 {
		return ""
	}
	keys := make([]string, 0, len(s.Targets))
	for _, t := range s.Targets {
		keys = append(keys, SocketTargetKey(t.ApprovedPath, t.ResolvedPath, t.Binding))
	}
	sort.Strings(keys)
	return strings.Join(keys, "\x01")
}

// Matches reports whether target is explicitly covered by this socket subject.
func (s SocketSubject) Matches(target confine.SocketGrant) bool {
	want := SocketTargetKey(target.ApprovedPath, target.ResolvedPath, target.Binding)
	if want == "\x00\x00" {
		return false
	}
	for _, entry := range s.Targets {
		if SocketTargetKey(entry.ApprovedPath, entry.ResolvedPath, entry.Binding) == want {
			return true
		}
	}
	return false
}

// Pattern returns a human-readable pattern for display and listing.
func (s SocketSubject) Pattern() string {
	if len(s.Targets) == 0 {
		return ""
	}
	if len(s.Targets) == 1 {
		return strings.TrimSpace(s.Targets[0].ApprovedPath)
	}
	paths := make([]string, 0, len(s.Targets))
	for _, t := range s.Targets {
		if p := strings.TrimSpace(t.ApprovedPath); p != "" {
			paths = append(paths, p)
		}
	}
	sort.Strings(paths)
	return strings.Join(paths, ", ")
}

// Clone returns a heap copy of s, or nil when s is nil.
func (s *SocketSubject) Clone() *SocketSubject {
	if s == nil {
		return nil
	}
	cp := &SocketSubject{Targets: make([]ApprovalSocketTarget, len(s.Targets))}
	copy(cp.Targets, s.Targets)
	return cp
}

// DirectIPSubject is the canonical direct-network grant subject keyed by DirectIPLease.
type DirectIPSubject struct {
	Lease DirectIPLease `json:"lease" yaml:"lease"`
}

// Valid reports whether the subject carries either a complete lease or a chat confinement key.
func (d DirectIPSubject) Valid() bool {
	return d.Lease.Complete() || strings.TrimSpace(d.Lease.ChatConfinementDigest) != ""
}

// Key returns the canonical identity key for this direct-IP subject.
func (d DirectIPSubject) Key() string {
	if chat := strings.TrimSpace(d.Lease.ChatConfinementDigest); chat != "" {
		return "chat:" + chat
	}
	key, err := d.Lease.IdentityKey()
	if err != nil {
		return ""
	}
	return key.String()
}

// Matches reports whether this subject authorizes the requested direct-IP lease.
func (d DirectIPSubject) Matches(lease DirectIPLease) bool {
	if !lease.Complete() && strings.TrimSpace(lease.ChatConfinementDigest) == "" {
		return false
	}
	if chatKey := strings.TrimSpace(lease.ChatConfinementDigest); chatKey != "" &&
		strings.TrimSpace(d.Lease.ChatConfinementDigest) == chatKey {
		return true
	}
	if exactKey, err := lease.IdentityKey(); err == nil {
		if selfKey, selfErr := d.Lease.IdentityKey(); selfErr == nil && selfKey == exactKey {
			return true
		}
	}
	return false
}

// Pattern returns a display pattern for this direct-IP subject.
func (d DirectIPSubject) Pattern() string {
	if summary := strings.TrimSpace(d.Lease.CommandSummary); summary != "" {
		return summary
	}
	if chat := strings.TrimSpace(d.Lease.ChatConfinementDigest); chat != "" {
		return chat
	}
	return strings.TrimSpace(d.Lease.ActionDigest)
}

// Clone returns a heap copy of d, or nil when d is nil.
func (d *DirectIPSubject) Clone() *DirectIPSubject {
	if d == nil {
		return nil
	}
	cp := *d
	cp.Lease.DeclaredDestinations = append([]string(nil), d.Lease.DeclaredDestinations...)
	return &cp
}

// Valid reports whether the control-plane subject carries a complete binding.
func (c ApprovalControlPlaneAccess) Valid() bool {
	return c.Binding.ReviewComplete()
}

// Key returns the canonical identity key for this control-plane subject.
func (c ApprovalControlPlaneAccess) Key() string {
	return strings.Join([]string{
		strings.TrimSpace(c.ProjectID),
		strconv.FormatBool(c.NativeRead),
		string(c.Binding.Access),
		c.Binding.Path,
	}, "\x00")
}

// Matches reports whether this control-plane subject matches the invocation and binding.
func (c ApprovalControlPlaneAccess) Matches(identity confine.ControlPlaneInvocation, binding confine.ControlPlaneAccessBinding) bool {
	return c.ProjectID == identity.ProjectID &&
		c.NativeRead == identity.NativeRead &&
		c.Binding == binding
}

// Clone returns a heap copy of c, or nil when c is nil.
func (c *ApprovalControlPlaneAccess) Clone() *ApprovalControlPlaneAccess {
	if c == nil {
		return nil
	}
	cp := *c
	return &cp
}

// HostSubject is the canonical outbound destination grant subject.
// Port == 0 covers readable HTTP/HTTPS requests; Port > 0 binds opaque tunnels to that port.
type HostSubject struct {
	Pattern string `json:"pattern" yaml:"pattern"`
	Port    int    `json:"port,omitempty" yaml:"port,omitempty"`
}

// HostSubjectFromPattern parses a host or host:port tunnel pattern into a HostSubject.
func HostSubjectFromPattern(raw string) HostSubject {
	site, port := hostscope.SplitTunnelPattern(raw)
	return HostSubject{
		Pattern: strings.ToLower(strings.TrimSpace(site)),
		Port:    int(port),
	}
}

// Valid reports whether the host pattern is non-empty and the port is in range.
func (h HostSubject) Valid() bool {
	return strings.TrimSpace(h.Pattern) != "" && h.Port >= 0 && h.Port <= 65535
}

// Key returns the canonical destination key for this host subject.
func (h HostSubject) Key() string {
	p := strings.ToLower(strings.TrimSpace(h.Pattern))
	if p == "" {
		return ""
	}
	if h.Port > 0 {
		return fmt.Sprintf("%s:%d", p, h.Port)
	}
	return p
}

// Matches reports whether this host subject covers the given destination host, port, and tunnel mode.
func (h HostSubject) Matches(host string, port int, opaque bool) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "" || !h.Valid() {
		return false
	}
	if opaque {
		return h.Port != 0 && h.Port == port && matchHostSubjectPattern(h.Pattern, host)
	}
	if h.Port != 0 {
		return false
	}
	return matchHostSubjectPattern(h.Pattern, host)
}

// Clone returns a heap copy of h, or nil when h is nil.
func (h *HostSubject) Clone() *HostSubject {
	if h == nil {
		return nil
	}
	cp := *h
	return &cp
}

func matchHostSubjectPattern(pattern, host string) bool {
	pattern = strings.ToLower(strings.TrimSpace(pattern))
	switch pattern {
	case "":
		return false
	case "*":
		return true
	case host:
		return true
	}
	if suffix, ok := strings.CutPrefix(pattern, "*."); ok {
		return host == suffix || strings.HasSuffix(host, "."+suffix)
	}
	if suffix, ok := strings.CutPrefix(pattern, "."); ok {
		return host == suffix || strings.HasSuffix(host, "."+suffix)
	}
	return pathglob.Match(pattern, host)
}

// SocketOncePermitKey returns the one-use store key for a socket permit grant.
func SocketOncePermitKey(identity EffectPermitIdentity, actionDigest string, target confine.SocketGrant) (identitykey.Key, error) {
	key, err := identity.Key(actionDigest, target.ApprovedPath, target.ResolvedPath)
	if err != nil {
		return "", err
	}
	return key.With(target.Binding.Key()), nil
}

// DirectIPOncePermitKey returns the one-use store key for a direct-IP permit grant.
func DirectIPOncePermitKey(identity EffectPermitIdentity, actionDigest string) (identitykey.Key, error) {
	return identity.Key(actionDigest)
}

// ControlPlaneOncePermitKey returns the one-use store key for a control-plane permit grant.
func ControlPlaneOncePermitKey(identity confine.ControlPlaneInvocation, actionDigest string) (identitykey.Key, error) {
	key, err := identitykey.Of(identity.SessionID, identity.ToolCallID, actionDigest)
	if err != nil {
		return "", err
	}
	return key.With(identity.ProjectID, identity.ExecutionID, strconv.FormatBool(identity.NativeRead)), nil
}

// OnceGrantID derives a deterministic opaque id for a scope=once grant.
func OnceGrantID(category ApprovalGrantCategory, key identitykey.Key) string {
	if key == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("once\x00" + string(category) + "\x00" + key.String()))
	return "grant_once_" + hex.EncodeToString(sum[:8])
}

// SocketOnceGrantDelta builds the canonical scope=once grant delta for a socket permit.
func SocketOnceGrantDelta(chatSessionID string, identity EffectPermitIdentity, actionDigest string, targets []ApprovalSocketTarget) ApprovalAuthorityDelta {
	subj := &SocketSubject{Targets: append([]ApprovalSocketTarget(nil), targets...)}
	var key identitykey.Key
	if base, err := identity.Key(actionDigest); err == nil {
		key = base.With(subj.Key())
	}
	grant := ApprovalGrant{
		ID:            OnceGrantID(ApprovalGrantCategorySocketPath, key),
		Scope:         ApprovalGrantScopeOnce,
		ChatSessionID: strings.TrimSpace(chatSessionID),
		Predicate: ApprovalGrantPredicate{
			Category: ApprovalGrantCategorySocketPath,
			Pattern:  subj.Pattern(),
			Socket:   subj,
		},
		Permit: &PermitBinding{
			Identity:     identity,
			ActionDigest: strings.TrimSpace(actionDigest),
		},
	}
	if len(targets) == 1 {
		grant.ApprovedPath = targets[0].ApprovedPath
		grant.ResolvedPath = targets[0].ResolvedPath
		grant.Binding = targets[0].Binding
	}
	return ApprovalAuthorityDelta{Kind: AuthorityGrant, Grant: &grant}
}

// DirectIPOnceGrantDelta builds the canonical scope=once grant delta for a direct-IP permit.
func DirectIPOnceGrantDelta(identity EffectPermitIdentity, lease DirectIPLease) ApprovalAuthorityDelta {
	subj := &DirectIPSubject{Lease: lease}
	subj.Lease.DeclaredDestinations = append([]string(nil), lease.DeclaredDestinations...)
	var key identitykey.Key
	if k, err := DirectIPOncePermitKey(identity, lease.ActionDigest); err == nil {
		key = k
	}
	grant := ApprovalGrant{
		ID:    OnceGrantID(ApprovalGrantCategoryDirectIP, key),
		Scope: ApprovalGrantScopeOnce,
		Predicate: ApprovalGrantPredicate{
			Category: ApprovalGrantCategoryDirectIP,
			Pattern:  subj.Pattern(),
			DirectIP: subj,
		},
		Permit: &PermitBinding{
			Identity:          identity,
			ActionDigest:      strings.TrimSpace(lease.ActionDigest),
			RequestDigest:     strings.TrimSpace(lease.RequestDigest),
			ConfinementDigest: strings.TrimSpace(lease.ConfinementDigest),
		},
	}
	return ApprovalAuthorityDelta{Kind: AuthorityGrant, Grant: &grant}
}

// ControlPlaneOnceGrantDelta builds the canonical scope=once grant delta for a control-plane permit.
func ControlPlaneOnceGrantDelta(identity confine.ControlPlaneInvocation, actionDigest string, binding confine.ControlPlaneAccessBinding) ApprovalAuthorityDelta {
	cp := &ApprovalControlPlaneAccess{
		ProjectID:  identity.ProjectID,
		NativeRead: identity.NativeRead,
		Binding:    binding,
	}
	var key identitykey.Key
	if k, err := ControlPlaneOncePermitKey(identity, actionDigest); err == nil {
		key = k
	}
	grant := ApprovalGrant{
		ID:        OnceGrantID(ApprovalGrantCategoryControlPlane, key),
		Scope:     ApprovalGrantScopeOnce,
		ProjectID: identity.ProjectID,
		Predicate: ApprovalGrantPredicate{
			Category:     ApprovalGrantCategoryControlPlane,
			Pattern:      binding.Path,
			ControlPlane: cp,
		},
		Permit: &PermitBinding{
			Identity: EffectPermitIdentity{
				SessionID:   identity.SessionID,
				ToolCallID:  identity.ToolCallID,
				ExecutionID: identity.ExecutionID,
			},
			ActionDigest: strings.TrimSpace(actionDigest),
		},
	}
	return ApprovalAuthorityDelta{Kind: AuthorityGrant, Grant: &grant}
}
