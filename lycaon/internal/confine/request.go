package confine

import (
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/pathrule"
	"github.com/lycaon/lycaon/internal/socketref"
)

// MaxSocketGrants is the hard cap on applied AF_UNIX literals per execution.
const MaxSocketGrants = 8

// maxSocketPathBytes is the per-path length bound for approved/resolved socket paths.
const maxSocketPathBytes = 1024

// EgressRequest is the host-derived network axis.
type EgressRequest uint8

const (
	// EgressDefault selects mediated proxy mode when the broker is healthy, else NetworkDeny.
	EgressDefault EgressRequest = iota
	// EgressDeny selects NetworkDeny (no public outbound).
	EgressDeny
	// EgressDirectIP permits IP networking and independent socket grants.
	EgressDirectIP
)

// SocketScope describes an exact socket at review or use.
type SocketScope string

const (
	SocketScopeRequested     SocketScope = "requested"
	SocketScopeCurrentAction SocketScope = "current_action"
	SocketScopeChat          SocketScope = "chat"
	SocketScopeDurable       SocketScope = "durable"
)

var socketScopesByAuthority = []SocketScope{SocketScopeRequested, SocketScopeCurrentAction, SocketScopeChat, SocketScopeDurable}

// Unknown scopes rank highest so a detection cannot miss them.
func (s SocketScope) BroaderThan(other SocketScope) bool {
	rank := func(scope SocketScope) int {
		if index := slices.Index(socketScopesByAuthority, scope); index >= 0 {
			return index
		}
		return len(socketScopesByAuthority)
	}
	return rank(s) > rank(other)
}

// ObservationState never reports an unknown scope as existing authority.
func (s SocketScope) ObservationState() string {
	if s == SocketScopeRequested {
		return "new"
	}
	if slices.Contains(socketScopesByAuthority, s) {
		return "existing"
	}
	return ""
}

// LedgerValue keeps durable grants under the ledger's project scope.
func (s SocketScope) LedgerValue() string {
	if s == SocketScopeDurable {
		return "project"
	}
	return string(s)
}

// SocketGrantDropReason is a stable machine reason a grant was not applied.
type SocketGrantDropReason string

const (
	SocketDropNotAbsolute   SocketGrantDropReason = "not_absolute"
	SocketDropInvalidUTF8   SocketGrantDropReason = "invalid_utf8"
	SocketDropNUL           SocketGrantDropReason = "nul"
	SocketDropTooLong       SocketGrantDropReason = "too_long"
	SocketDropResolveFailed SocketGrantDropReason = "resolve_failed"
	SocketDropRepointed     SocketGrantDropReason = "repointed"
	SocketDropNotSocket     SocketGrantDropReason = "not_socket"
)

// SocketGrantDrop records a grant that was refused or dropped at the choke point.
type SocketGrantDrop struct {
	Grant  SocketGrant
	Reason SocketGrantDropReason
}

// Request is the intentional boundary input for DefaultConfinement.
type Request struct {
	// OwnRootsOnly leaves out the standing cache and temporary folders, for a host check that needs
	// nothing but its Roots.
	OwnRootsOnly bool
	// ReadOnlyProject keeps the session-owned workspace distinct from project write authority.
	ReadOnlyProject bool
	ProcessControl  bool
	CredentialStore bool
	HostExecution   bool
	// ProjectID is an opaque write-root routing key.
	ProjectID string
	// Roots are attached jail identity (project trees and draft scratch).
	Roots []string
	// SessionScratchRoot is the session-owned scratch root for this execution.
	SessionScratchRoot string
	ActionWorkspace    ActionWorkspace `json:"-"`
	// SessionOutputRoot is a host-owned read capability, never a write root.
	SessionOutputRoot string
	// GrantedWriteRoots are reviewed write-root leases for this action. They
	// expand the write profile without becoming attached jail identity.
	GrantedWriteRoots []string
	// GrantedWriteFiles are reviewed ordinary literal file write grants.
	GrantedWriteFiles []string
	// GrantedReadRoots are reviewed tree read grants; unlike ReadRoots they do
	// not add a write denial over writable ancestors.
	GrantedReadRoots []string
	// GrantedReadFiles are reviewed ordinary literal file read grants.
	GrantedReadFiles []string
	ReadRoots        []string
	// ReadDenyPaths are host-resolved per-action exclusions.
	ReadDenyPaths []string
	// PersonalPlaces follow the person's settings and answers as they are at
	// launch, so an answer given since the review does not change what was reviewed.
	PersonalPlaces PersonalPlaces `json:"-"`
	// PathRules are the person's path rules, with what was approved in them.
	PathRules []pathrule.Rule `json:",omitempty"`
	// View is a host fact about the live views, not reviewed authority, so a view starting between
	// review and launch does not change what was reviewed.
	View         ViewBoundary `json:"-"`
	SocketGrants []SocketGrant
	// HostServices are sockets the host serves to this action.
	HostServices []HostService
	// ProtectedWriteGrants are exact protected-path write exceptions.
	ProtectedWriteGrants []ProtectedPathGrant
	// PolicyWriteGrants expire with this invocation and cover reviewed
	// agent-policy files or one loader tree.
	PolicyWriteGrants []ProtectedPathGrant
	// ProtectedReadGrants are exact protected-path read exceptions.
	ProtectedReadGrants []ProtectedPathGrant
	ControlPlanePermits []*ControlPlanePermit `json:"-"`
	Egress              EgressRequest
	// DirectIPDeclared narrows direct IP to declared transports.
	DirectIPDeclared []string
	// SocksProxyEnv injects the mediated TCP endpoint.
	SocksProxyEnv bool
	// LocalListen grants local listener authority without widening egress.
	LocalListen bool
	// LocalListenPorts narrows the listener grant; empty means any local port.
	LocalListenPorts []uint16
	// LoopbackConnect permits local outbound connections.
	LoopbackConnect bool
	// LoopbackConnectPorts optionally limits local destination ports.
	LoopbackConnectPorts []uint16
}

// ErrSocketGrantConflict is returned when two grants share an ApprovedPath but disagree
// on ResolvedPath after normalization.
var ErrSocketGrantConflict = errors.New("confine: conflicting socket grants for the same approved path")

// ErrSocketGrantCap is returned when more than MaxSocketGrants grants would apply.
var ErrSocketGrantCap = errors.New("confine: socket grant cap exceeded")

// preparedRequest is the choke-point result: sorted roots, validated applied grants, drops.
type preparedRequest struct {
	Roots []string
	// SessionScratchRoot is the session-owned scratch root for this execution.
	SessionScratchRoot string
	// Validate every granted write root at the confinement boundary.
	GrantedWriteRoots    []string
	GrantedWriteFiles    []string
	GrantedReadRoots     []string
	GrantedReadFiles     []string
	ReadRoots            []string
	ReadDenyPaths        []string
	View                 ViewBoundary
	SocketGrants         []SocketGrant
	HostServicePaths     []string
	Dropped              DroppedGrants
	ProtectedWrites      []ProtectedPathGrant
	PolicyWrites         []ProtectedPathGrant
	ProtectedReads       []ProtectedPathGrant
	Egress               EgressRequest
	DirectIPPermits      []DirectIPPermit
	LocalListen          bool
	LocalListenPorts     []uint16
	LoopbackConnect      bool
	LoopbackConnectPorts []uint16
}

// readOnlyScratchRoot checks the host-selected session directory. Within the
// state tree, canonicalization must retain the assigned name and scratch parent.
func readOnlyScratchRoot(path string) (string, error) {
	path = filepath.Clean(path)
	resolved := fspath.CanonicalPath(path)
	if !filepath.IsAbs(resolved) {
		return "", &WriteRootRefusalError{Path: path, Code: WriteRootCodeNotAbsolute}
	}
	state, err := configdir.Root()
	if err != nil {
		return "", err
	}
	canonicalState := fspath.CanonicalPath(state)
	expected := enginepaths.SessionScratchUnder(canonicalState, filepath.Base(path))
	// The root itself can have a platform alias. Compare the suffix below the
	// configured root before resolving the scratch parent or the session folder.
	for _, base := range []string{state, canonicalState} {
		if rel, e := filepath.Rel(base, path); e == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			if path != enginepaths.SessionScratchUnder(base, filepath.Base(path)) || resolved != expected {
				return "", &WriteRootRefusalError{Path: path, Code: WriteRootCodeControlPlane}
			}
			return resolved, nil
		}
	}
	// A non-state host workspace is subject to ordinary root validation. Do
	// not turn an external alias back into a protected session directory.
	if denied, code := AttachedWriteRootRefused(resolved); denied {
		return "", &WriteRootRefusalError{Path: path, Code: code}
	}
	if resolved != filepath.Join(fspath.CanonicalPath(filepath.Dir(path)), filepath.Base(path)) {
		return "", &WriteRootRefusalError{Path: path, Code: WriteRootCodeControlPlane}
	}
	return resolved, nil
}

func prepareRequest(req Request) (preparedRequest, error) {
	roots := normalizePathList(req.Roots)
	if err := ValidateAttachedWriteRoots(roots); err != nil {
		return preparedRequest{}, err
	}
	grantedWriteRoots := normalizePathList(req.GrantedWriteRoots)
	if err := ValidateGrantedWriteRoots(grantedWriteRoots, req.SessionScratchRoot); err != nil {
		return preparedRequest{}, err
	}
	grantedWriteFiles := normalizePathList(req.GrantedWriteFiles)
	if err := ValidateGrantedWriteRoots(grantedWriteFiles, req.SessionScratchRoot); err != nil {
		return preparedRequest{}, err
	}
	grantedReadRoots := normalizePathList(req.GrantedReadRoots)
	grantedReadFiles := normalizePathList(req.GrantedReadFiles)
	readRoots := normalizePathList(append(append([]string(nil), req.ReadRoots...), req.SessionOutputRoot))
	readDenyPaths := normalizePathList(req.ReadDenyPaths)
	serviceGrants, servicePaths := hostServiceAdmissions(req.HostServices)
	grants, err := normalizeSocketGrantList(append(append([]SocketGrant(nil), req.SocketGrants...), serviceGrants...))
	if err != nil {
		return preparedRequest{}, err
	}
	applied, dropped, err := validateSocketGrants(grants)
	if err != nil {
		return preparedRequest{}, err
	}
	protected, droppedProtected, err := validateProtectedPathGrants(
		normalizeProtectedPathGrants(req.ProtectedWriteGrants),
	)
	if err != nil {
		return preparedRequest{}, err
	}
	protectedReads, droppedReads, err := validateProtectedPathGrants(
		normalizeProtectedPathGrants(req.ProtectedReadGrants),
	)
	if err != nil {
		return preparedRequest{}, err
	}
	policyWrites, err := ValidatePolicyWriteGrants(req.PolicyWriteGrants, roots)
	if err != nil {
		return preparedRequest{}, err
	}
	// Only direct-IP requests consume transport declarations.
	var permits []DirectIPPermit
	if req.Egress == EgressDirectIP {
		permits, _ = ParseDirectIPPermits(req.DirectIPDeclared)
	}
	var sessionScratchRoot string
	if strings.TrimSpace(req.SessionScratchRoot) != "" {
		sessionScratchRoot = filepath.Clean(req.SessionScratchRoot)
		if req.ReadOnlyProject {
			var err error
			sessionScratchRoot, err = readOnlyScratchRoot(req.SessionScratchRoot)
			if err != nil {
				return preparedRequest{}, err
			}
		}
	}
	return preparedRequest{
		Roots:                roots,
		SessionScratchRoot:   sessionScratchRoot,
		GrantedWriteRoots:    grantedWriteRoots,
		GrantedWriteFiles:    grantedWriteFiles,
		GrantedReadRoots:     grantedReadRoots,
		GrantedReadFiles:     grantedReadFiles,
		ReadRoots:            readRoots,
		ReadDenyPaths:        readDenyPaths,
		View:                 req.View.normalized(),
		SocketGrants:         applied,
		HostServicePaths:     servicePaths,
		Dropped:              DroppedGrants{Sockets: dropped, ProtectedWrites: droppedProtected, ProtectedReads: droppedReads},
		ProtectedWrites:      protected,
		PolicyWrites:         policyWrites,
		ProtectedReads:       protectedReads,
		Egress:               req.Egress,
		DirectIPPermits:      permits,
		LocalListen:          req.LocalListen,
		LocalListenPorts:     normalizeListenPorts(req.LocalListenPorts),
		LoopbackConnect:      req.LoopbackConnect,
		LoopbackConnectPorts: normalizeListenPorts(req.LoopbackConnectPorts),
	}, nil
}

// normalizeListenPorts sorts, dedups, and drops zero ports.
func normalizeListenPorts(in []uint16) []uint16 {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[uint16]struct{}, len(in))
	out := make([]uint16, 0, len(in))
	for _, p := range in {
		if p == 0 {
			continue
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func normalizePathList(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, p := range in {
		if strings.TrimSpace(p) == "" {
			continue
		}
		if _, ok := seen[p]; ok {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

func normalizeSocketGrantList(in []SocketGrant) ([]SocketGrant, error) {
	if len(in) == 0 {
		return nil, nil
	}
	byApproved := map[string]SocketGrant{}
	order := make([]string, 0, len(in))
	for _, g := range in {
		approved := g.ApprovedPath
		resolved := g.ResolvedPath
		if strings.TrimSpace(approved) == "" && strings.TrimSpace(resolved) == "" {
			continue
		}
		if prev, ok := byApproved[approved]; ok {
			if prev.ResolvedPath != resolved || prev.Binding.Key() != g.Binding.Key() {
				return nil, fmt.Errorf("%w: %q", ErrSocketGrantConflict, approved)
			}
			continue
		}
		g.ApprovedPath, g.ResolvedPath = approved, resolved
		byApproved[approved] = g
		order = append(order, approved)
	}
	sort.Strings(order)
	out := make([]SocketGrant, 0, len(order))
	for _, approved := range order {
		out = append(out, byApproved[approved])
	}
	return out, nil
}

func validateSocketGrants(grants []SocketGrant) ([]SocketGrant, []SocketGrantDrop, error) {
	if len(grants) == 0 {
		return nil, nil, nil
	}
	applied := make([]SocketGrant, 0, len(grants))
	var dropped []SocketGrantDrop
	for _, g := range grants {
		if reason := socketPathSyntaxReason(g.ApprovedPath); reason != "" {
			dropped = append(dropped, SocketGrantDrop{Grant: g, Reason: reason})
			continue
		}
		if reason := socketPathSyntaxReason(g.ResolvedPath); reason != "" {
			dropped = append(dropped, SocketGrantDrop{Grant: g, Reason: reason})
			continue
		}
		now := fspath.CanonicalPath(g.ApprovedPath)
		if now == "" {
			dropped = append(dropped, SocketGrantDrop{Grant: g, Reason: SocketDropResolveFailed})
			continue
		}
		if now != g.ResolvedPath {
			dropped = append(dropped, SocketGrantDrop{Grant: g, Reason: SocketDropRepointed})
			continue
		}
		fi, err := os.Lstat(now)
		if err != nil || fi.Mode()&os.ModeSocket == 0 {
			dropped = append(dropped, SocketGrantDrop{Grant: g, Reason: SocketDropNotSocket})
			continue
		}
		if g.Binding.Mode() != socketref.KernelPathname && g.Binding.Mode() != socketref.RetainedObject {
			dropped = append(dropped, SocketGrantDrop{Grant: g, Reason: SocketDropRepointed})
			continue
		}
		if g.Binding.Mode() == socketref.RetainedObject {
			lease, err := g.Binding.Acquire()
			if err != nil {
				dropped = append(dropped, SocketGrantDrop{Grant: g, Reason: SocketDropRepointed})
				continue
			}
			lease.Close()
		}
		applied = append(applied, g)
	}
	if len(applied) > MaxSocketGrants {
		return nil, nil, fmt.Errorf("%w: %d > %d", ErrSocketGrantCap, len(applied), MaxSocketGrants)
	}
	return applied, dropped, nil
}

func socketPathSyntaxReason(p string) SocketGrantDropReason {
	if p == "" || !filepath.IsAbs(p) {
		return SocketDropNotAbsolute
	}
	if strings.ContainsRune(p, 0) {
		return SocketDropNUL
	}
	if !utf8.ValidString(p) {
		return SocketDropInvalidUTF8
	}
	if len(p) > maxSocketPathBytes {
		return SocketDropTooLong
	}
	return ""
}

// SocketPathsDigest is a redaction-safe digest of applied approved/resolved pairs.
func SocketPathsDigest(grants []SocketGrant) string {
	if len(grants) == 0 {
		return ""
	}
	parts := make([]string, 0, len(grants))
	for _, g := range grants {
		parts = append(parts, g.ApprovedPath+"\x00"+g.ResolvedPath+"\x00"+g.Binding.Key())
	}
	sort.Strings(parts)
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x01")))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}
