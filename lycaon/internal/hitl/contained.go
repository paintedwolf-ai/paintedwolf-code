package hitl

import (
	"crypto/sha256"
	"encoding/base64"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/pathrule"
)

// Egress labels on Contained — locked vocabulary.
const (
	ContainedEgressDeny     = "deny"
	ContainedEgressProxy    = "proxy"
	ContainedEgressDirectIP = "direct_ip"
)

const (
	BoundaryPermitUnixSocket    = "local_service.unix_socket"
	BoundaryPermitDirectIP      = "network.direct_ip"
	BoundaryPermitLoopback      = "network.loopback_connect"
	BoundaryPermitDeclaredHosts = "network.declared_hosts"
)

// BoundaryPermit identifies approved authority without exposing it.
type BoundaryPermit struct {
	Kind   string
	Digest string
	Count  int
}

// Contained is the applied per-action confinement fact.
type Contained struct {
	ProcessControl  bool
	CredentialStore bool
	HostExecution   bool
	// UnheldPathRules are the path rules that a program outside the sandbox can
	// pass without an answer, as the person wrote them.
	UnheldPathRules []string
	// FSJailed reports whether the write jail is active.
	FSJailed bool
	// Egress is empty when FSJailed is false.
	Egress string
	// Roots identify attached project and draft trees.
	Roots []string
	// WriteRoots lists writable subprocess directories.
	WriteRoots []string
	// ReadRoots are read-only capabilities from the applied boundary.
	ReadRoots []string
	// SocketPathsDigest identifies applied AF_UNIX grants.
	SocketPathsDigest string
	// SocketCount is the number of applied socket grants.
	SocketCount int
	// DirectIP is true when the action's confinement selects NetworkDirectIP.
	DirectIP bool
	// LoopbackAccess reports direct localhost authority.
	LoopbackAccess bool
	// LoopbackPortsDigest identifies a narrowed local destination-port grant.
	LoopbackPortsDigest string
	// DeclaredHostsDigest identifies host-derived destinations.
	DeclaredHostsDigest string
	// DeclaredHostCount is the number of hosts behind DeclaredHostsDigest.
	DeclaredHostCount int
	BoundaryPermits   []BoundaryPermit
}

// WithDialedSockets states sockets the host dials itself. They are authority
// whether or not a process boundary applies, so they never depend on one.
func (c Contained) WithDialedSockets(grants []confine.SocketGrant) Contained {
	if len(grants) == 0 || c.SocketCount > 0 {
		return c
	}
	c.SocketPathsDigest = confine.SocketPathsDigest(grants)
	c.SocketCount = len(grants)
	c.BoundaryPermits = append(append([]BoundaryPermit(nil), c.BoundaryPermits...), BoundaryPermit{
		Kind: BoundaryPermitUnixSocket, Digest: c.SocketPathsDigest, Count: c.SocketCount,
	})
	return c
}

// Active reports whether OS confine will contain this action.
func (c Contained) Active() bool {
	return c.FSJailed
}

// ActionConfineInputs describes one process boundary.
type ActionConfineInputs struct {
	ReadOnlyProject bool
	ProcessControl  bool
	CredentialStore bool
	HostExecution   bool
	ProjectID       string
	// Roots are host-derived write-jail roots.
	Roots []string
	// SessionScratchRoot is the session-owned scratch root.
	SessionScratchRoot string
	SessionOutputRoot  string
	// OverlayWriteRoots contains chat-scoped write grants.
	OverlayWriteRoots []string
	// PathGrants contains active session and project path grants from the gate.
	PathGrants []pathgrant.Path
	// ApprovedAccess is what the person approved for this call alone.
	ApprovedAccess []pathgrant.Path
	// PersonalPlaces are the person's own folders that are closed to programs.
	PersonalPlaces confine.PersonalPlaces
	// PathRules are the path rules that hold for the action.
	PathRules           []pathrule.Rule
	PolicyWriteGrants   []confine.ProtectedPathGrant
	ControlPlanePermits []*confine.ControlPlanePermit
	// OverlayReadPaths contains chat-scoped protected read grants.
	OverlayReadPaths []string
	// ReadDenyPaths are host-selected read exclusions.
	ReadDenyPaths []string
	// View is what the action's mounted worker view keeps out of its reach.
	View confine.ViewBoundary
	// ReadRoots are host-selected allow-backs below denied ancestors.
	ReadRoots        []string
	SocketGrants     []confine.SocketGrant
	SocksProxyEnv    bool
	DirectIP         bool
	DirectIPDeclared []string
	// LocalListen grants local listener authority; the egress mode is unchanged.
	LocalListen          bool
	LocalListenPorts     []uint16
	LoopbackConnect      bool
	LoopbackConnectPorts []uint16
}

// ActionConfineRequest builds the request shared by approval and execution.
func ActionConfineRequest(in ActionConfineInputs) confine.Request {
	overlayRoots, protected := confine.SplitChatOverlay(in.OverlayWriteRoots)
	reads := make([]confine.ProtectedPathGrant, 0, len(in.OverlayReadPaths))
	for _, p := range in.OverlayReadPaths {
		reads = append(reads, confine.NewProtectedPathGrant(p))
	}
	req := confine.Request{
		ReadOnlyProject: in.ReadOnlyProject,
		ProcessControl:  in.ProcessControl, CredentialStore: in.CredentialStore, HostExecution: in.HostExecution,
		ProjectID:            in.ProjectID,
		Roots:                append([]string(nil), in.Roots...),
		SessionScratchRoot:   in.SessionScratchRoot,
		SessionOutputRoot:    in.SessionOutputRoot,
		GrantedWriteRoots:    overlayRoots,
		SocketGrants:         append([]confine.SocketGrant(nil), in.SocketGrants...),
		ProtectedWriteGrants: protected,
		PolicyWriteGrants:    append([]confine.ProtectedPathGrant(nil), in.PolicyWriteGrants...),
		ControlPlanePermits:  append([]*confine.ControlPlanePermit(nil), in.ControlPlanePermits...),
		ProtectedReadGrants:  reads,
		ReadDenyPaths:        append([]string(nil), in.ReadDenyPaths...),
		View:                 in.View,
		ReadRoots:            append([]string(nil), in.ReadRoots...),
		SocksProxyEnv:        in.SocksProxyEnv,
		DirectIPDeclared:     append([]string(nil), in.DirectIPDeclared...),
		LocalListen:          in.LocalListen,
		LocalListenPorts:     append([]uint16(nil), in.LocalListenPorts...),
		LoopbackConnect:      in.LoopbackConnect,
		LoopbackConnectPorts: append([]uint16(nil), in.LoopbackConnectPorts...),
		PersonalPlaces:       in.PersonalPlaces,
		PathRules:            openedPathRules(in),
	}
	if in.DirectIP {
		req.Egress = confine.EgressDirectIP
		// Direct IP strips mediation env; SOCKS injection would be a no-op at best.
		req.SocksProxyEnv = false
	} else {
		req.DirectIPDeclared = nil
	}
	if !in.LocalListen {
		req.LocalListenPorts = nil
	}
	if !in.LoopbackConnect {
		req.LoopbackConnectPorts = nil
	}
	applyPathGrantsToRequest(&req, slices.Concat(in.PathGrants, in.ApprovedAccess))
	return req
}

// openedPathRules are the path rules with what the person approved in them. A
// standing grant opens the rules that its card named, and an approval of this
// call any that hold.
func openedPathRules(in ActionConfineInputs) []pathrule.Rule {
	if len(in.PathRules) == 0 {
		return nil
	}
	approved := slices.Clone(in.ApprovedAccess)
	// The overlay repeats standing grants, without the rules that they name.
	approve := func(grant pathgrant.Path) {
		place := pathgrant.Canonical(grant.Path)
		if !slices.ContainsFunc(in.PathGrants, func(standing pathgrant.Path) bool {
			return standing.Access == grant.Access && pathgrant.Canonical(standing.Path) == place
		}) {
			approved = append(approved, grant)
		}
	}
	for _, root := range in.OverlayWriteRoots {
		approve(pathgrant.Path{Path: root, Access: pathgrant.AccessWrite, Tree: true})
	}
	for _, path := range in.OverlayReadPaths {
		approve(pathgrant.Path{Path: path, Access: pathgrant.AccessRead})
	}
	rules := slices.Clone(in.PathRules)
	for n, grant := range slices.Concat(in.PathGrants, approved) {
		standing := n < len(in.PathGrants)
		place := pathgrant.Canonical(grant.Path)
		if place == "" {
			continue
		}
		// An approval of a folder alone is not one for the files in it, and
		// without the folder's own names it opens nothing of use.
		if info, err := os.Stat(place); !grant.Tree && err == nil && info.IsDir() {
			continue
		}
		access := pathrule.Read
		if grant.Access == pathgrant.AccessWrite {
			access = pathrule.Write
		}
		for i := range rules {
			if standing && !grant.Answers([]string{rules[i].Key()}) {
				continue
			}
			if grant.Tree {
				rules[i] = rules[i].Open(place, access)
			} else {
				rules[i] = rules[i].OpenEntry(place, access)
			}
		}
	}
	return rules
}

func applyPathGrantsToRequest(req *confine.Request, grants []pathgrant.Path) {
	for _, g := range grants {
		p := pathgrant.Canonical(g.Path)
		if p == "" || !filepath.IsAbs(p) {
			continue
		}
		if g.Access == pathgrant.AccessWrite {
			if confine.ControlPlaneWriteDenied(p) {
				continue
			}
			if confine.ClassifyBlockedWrite(p).Kind != confine.WriteSubjectOrdinary {
				pg := confine.NewProtectedPathGrantWithScope(p, g.Tree)
				req.ProtectedWriteGrants = append(req.ProtectedWriteGrants, pg)
				req.ProtectedReadGrants = append(req.ProtectedReadGrants, pg)
				continue
			}
			if g.Tree {
				req.GrantedWriteRoots = append(req.GrantedWriteRoots, p)
				req.GrantedReadRoots = append(req.GrantedReadRoots, p)
			} else {
				req.GrantedWriteFiles = append(req.GrantedWriteFiles, p)
				req.GrantedReadFiles = append(req.GrantedReadFiles, p)
			}
			continue
		}
		if g.Access == pathgrant.AccessRead {
			if confine.ControlPlaneReadDenied(p) {
				continue
			}
			if confine.ClassifyBlockedWrite(p).Kind != confine.WriteSubjectOrdinary {
				req.ProtectedReadGrants = append(req.ProtectedReadGrants, confine.NewProtectedPathGrantWithScope(p, g.Tree))
				continue
			}
			if g.Tree {
				req.GrantedReadRoots = append(req.GrantedReadRoots, p)
			} else {
				req.GrantedReadFiles = append(req.GrantedReadFiles, p)
			}
		}
	}
}

// ContainedForAction projects the action's one confine.Request onto Contained.
func ContainedForAction(in ActionConfineInputs) Contained {
	return ContainedForRequest(ActionConfineRequest(in))
}

// ContainedForRequest derives the gate fact from applied confinement.
func ContainedForRequest(req confine.Request) Contained {
	c, ok := confine.ConfinementFor(req, "policy")
	contained := ContainedFromConfinement(c, ok)
	if c == nil && confine.RequireApplied(false) == nil {
		// The sandbox is switched off, so the program starts without one.
		contained.UnheldPathRules = pathrule.Unheld(req.PathRules)
	}
	return contained
}

// ContainedFromConfinement reuses an existing confinement result.
func ContainedFromConfinement(c *confine.Confinement, ok bool) Contained {
	if c != nil && c.HostExecution {
		return Contained{HostExecution: true, UnheldPathRules: pathrule.Unheld(c.PathRules), Roots: append([]string(nil), c.Roots...), BoundaryPermits: []BoundaryPermit{{Kind: "execution.host", Digest: "enabled", Count: 1}}}
	}
	if !ok || c == nil {
		return Contained{}
	}
	writeRoots, err := confine.WriteRootsForBoundary(c.Roots, c.GrantedWriteRoots, c.Workspaces.SessionScratch)
	if err != nil {
		return Contained{}
	}
	contained := Contained{
		ProcessControl:    c.ProcessControl,
		CredentialStore:   c.CredentialStore,
		FSJailed:          true,
		Egress:            ContainedEgressLabel(c.Network),
		Roots:             append([]string(nil), c.Roots...),
		WriteRoots:        writeRoots,
		ReadRoots:         mergeContainedReadRoots(c.ReadRoots, c.GrantedPaths.ReadRoots),
		SocketPathsDigest: confine.SocketPathsDigest(c.SocketGrants),
		SocketCount:       len(c.SocketGrants),
		DirectIP:          c.Network == confine.NetworkDirectIP,
		LoopbackAccess:    c.Network == confine.NetworkDirectIP || c.LoopbackConnect,
	}
	if c.LoopbackConnect && c.Network != confine.NetworkDirectIP {
		contained.LoopbackPortsDigest = portSetDigest(c.LoopbackConnectPorts)
		contained.BoundaryPermits = append(contained.BoundaryPermits, BoundaryPermit{
			Kind: BoundaryPermitLoopback, Digest: contained.LoopbackPortsDigest, Count: 1,
		})
	}
	if c.ProcessControl {
		contained.BoundaryPermits = append(contained.BoundaryPermits, BoundaryPermit{Kind: "process.signal", Digest: "enabled", Count: 1})
	}
	if c.CredentialStore {
		contained.BoundaryPermits = append(contained.BoundaryPermits, BoundaryPermit{Kind: "credential_store.read", Digest: "enabled", Count: 1})
	}
	if contained.SocketCount > 0 {
		contained.BoundaryPermits = append(contained.BoundaryPermits, BoundaryPermit{
			Kind: BoundaryPermitUnixSocket, Digest: contained.SocketPathsDigest, Count: contained.SocketCount,
		})
	}
	if contained.DirectIP {
		// The digest distinguishes narrowed direct-IP authority.
		permit := BoundaryPermit{Kind: BoundaryPermitDirectIP, Digest: "enabled", Count: 1}
		if len(c.DirectIPPermits) > 0 {
			permit.Digest = confine.DirectIPPermitsDigest(c.DirectIPPermits)
			permit.Count = len(c.DirectIPPermits)
		}
		contained.BoundaryPermits = append(contained.BoundaryPermits, permit)
	}
	return contained
}

// EffectiveBoundaryPermits projects current substrate-specific facts when a
// caller has not supplied an explicit generalized permit list.
func (c Contained) EffectiveBoundaryPermits() []BoundaryPermit {
	if len(c.BoundaryPermits) > 0 {
		return append([]BoundaryPermit(nil), c.BoundaryPermits...)
	}
	var permits []BoundaryPermit
	if c.ProcessControl {
		permits = append(permits, BoundaryPermit{Kind: "process.signal", Digest: "enabled", Count: 1})
	}
	if c.CredentialStore {
		permits = append(permits, BoundaryPermit{Kind: "credential_store.read", Digest: "enabled", Count: 1})
	}
	if c.HostExecution {
		permits = append(permits, BoundaryPermit{Kind: "execution.host", Digest: "enabled", Count: 1})
	}
	if c.SocketCount > 0 && strings.TrimSpace(c.SocketPathsDigest) != "" {
		permits = append(permits, BoundaryPermit{
			Kind: BoundaryPermitUnixSocket, Digest: c.SocketPathsDigest, Count: c.SocketCount,
		})
	}
	if c.DirectIP {
		permits = append(permits, BoundaryPermit{
			Kind: BoundaryPermitDirectIP, Digest: "enabled", Count: 1,
		})
	}
	if c.LoopbackAccess && !c.DirectIP {
		digest := strings.TrimSpace(c.LoopbackPortsDigest)
		if digest == "" {
			digest = "any"
		}
		permits = append(permits, BoundaryPermit{Kind: BoundaryPermitLoopback, Digest: digest, Count: 1})
	}
	if c.DeclaredHostCount > 0 && strings.TrimSpace(c.DeclaredHostsDigest) != "" {
		permits = append(permits, BoundaryPermit{
			Kind: BoundaryPermitDeclaredHosts, Digest: c.DeclaredHostsDigest, Count: c.DeclaredHostCount,
		})
	}
	return permits
}

func mergeContainedReadRoots(readRoots, grantedReadRoots []string) []string {
	if len(grantedReadRoots) == 0 {
		return append([]string(nil), readRoots...)
	}
	seen := make(map[string]struct{}, len(readRoots)+len(grantedReadRoots))
	out := make([]string, 0, len(readRoots)+len(grantedReadRoots))
	for _, r := range readRoots {
		if _, ok := seen[r]; ok {
			continue
		}
		seen[r] = struct{}{}
		out = append(out, r)
	}
	for _, r := range grantedReadRoots {
		if _, ok := seen[r]; ok {
			continue
		}
		seen[r] = struct{}{}
		out = append(out, r)
	}
	return out
}

func portSetDigest(ports []uint16) string {
	if len(ports) == 0 {
		return "any"
	}
	values := append([]uint16(nil), ports...)
	sort.Slice(values, func(i, j int) bool { return values[i] < values[j] })
	parts := make([]string, 0, len(values))
	for _, port := range values {
		parts = append(parts, strconv.Itoa(int(port)))
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, ",")))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// ContainedEgressLabel maps a confine.NetworkMode onto Contained.Egress.
func ContainedEgressLabel(mode confine.NetworkMode) string {
	switch mode {
	case confine.NetworkDeny:
		return ContainedEgressDeny
	case confine.NetworkProxyOnly:
		return ContainedEgressProxy
	case confine.NetworkDirectIP:
		return ContainedEgressDirectIP
	default:
		return ContainedEgressDeny
	}
}
