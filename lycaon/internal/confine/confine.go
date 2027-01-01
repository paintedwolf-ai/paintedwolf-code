// Package confine applies per-process filesystem and network boundaries.
package confine

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/helperprocess"
	"github.com/lycaon/lycaon/internal/lineage"
	"github.com/lycaon/lycaon/internal/pathrule"
	"github.com/lycaon/lycaon/internal/socketref"
)

// helperFlag marks the confined re-exec path.
const helperFlag = helperprocess.ConfineExec

// helperProfileFD receives the inherited profile stream.
const (
	profileFDFlag   = "--profile-fd"
	helperProfileFD = 3
	// lineageFDFlag names the descendant marker the helper moves into place
	// before exec.
	lineageFDFlag   = "--lineage-fd"
	helperLineageFD = 4
	// refusalFDFlag names the pipe a supervising helper reports refused
	// calls on, one JSON line each.
	refusalFDFlag   = "--refusal-fd"
	helperRefusalFD = 5
	// settleFDFlag names the pipe a supervising helper reports the count of
	// live processes ended when the launch settled.
	settleFDFlag   = "--settle-fd"
	helperSettleFD = 6
)

// NetworkMode is the egress policy for a confined command.
type NetworkMode int

const (
	// NetworkDeny permits no public TCP/IP outbound. LoopbackConnect may add localhost.
	NetworkDeny NetworkMode = iota
	// NetworkProxyOnly permits authenticated mediated egress.
	NetworkProxyOnly
	// NetworkDirectIP permits IP egress plus exact socket grants.
	NetworkDirectIP
)

// Name is the closed observation token OAR publishes as paintedwolf.network_mode.
func (m NetworkMode) Name() string {
	switch m {
	case NetworkDeny:
		return "deny"
	case NetworkProxyOnly:
		return "proxy_only"
	case NetworkDirectIP:
		return "direct_ip"
	default:
		return ""
	}
}

// EgressOffCause distinguishes reasons for a denied network boundary.
type EgressOffCause int

const (
	// EgressOffUnknown carries no observed cause.
	EgressOffUnknown EgressOffCause = iota
	// EgressOffOverride is an explicit network deny.
	EgressOffOverride
	// EgressOffBrowser denies public TCP/IP; localhost remains available.
	EgressOffBrowser
)

type Boundary struct {
	ProcessControl  bool
	CredentialStore bool
	HostExecution   bool
	Applied         bool
	Network         NetworkMode
	// EgressOff is why Network is NetworkDeny. Meaningless for any other mode.
	EgressOff EgressOffCause
	// SocksProxyEnv records mediated non-HTTP routing.
	SocksProxyEnv bool
	// WriteRoots are the resolved write capabilities.
	WriteRoots []string
	// LocalListen records whether the profile carried local listener authority.
	LocalListen bool
	// LoopbackConnect records whether the profile can connect to local TCP/UDP services.
	LoopbackConnect bool
	// Filesystem is the rule list the profile rendered, for host verdicts.
	Filesystem FilesystemRules
}

// RouteSupport is one observation of the process boundary and its local routes.
type RouteSupport struct {
	ProcessSandbox   bool
	UnixSocketGrants bool
	UnixDatagrams    bool
	DirectIP         bool
}

// BoundaryOf projects applied confinement into a boundary fact.
func BoundaryOf(c *Confinement) Boundary {
	if c != nil && c.HostExecution {
		return Boundary{HostExecution: true, Network: NetworkDirectIP}
	}
	if c == nil {
		return Boundary{}
	}
	writeRoots, err := c.writeRoots()
	if err != nil {
		return Boundary{}
	}
	filesystem, err := filesystemRules(*c)
	if err != nil {
		return Boundary{}
	}
	return Boundary{
		ProcessControl:  c.ProcessControl,
		CredentialStore: c.CredentialStore,
		Filesystem:      filesystem,
		Applied:         true, Network: c.Network, EgressOff: c.EgressOff,
		SocksProxyEnv:   c.SocksProxyEnv && c.Network == NetworkProxyOnly && c.SocksProxyAddr != "",
		WriteRoots:      writeRoots,
		LocalListen:     c.Network == NetworkDirectIP || c.Browser || c.LocalListen,
		LoopbackConnect: c.Network == NetworkDirectIP || c.LoopbackConnect,
	}
}

// GrantedPathSet holds reviewed ordinary path grants beyond directory write roots.
type GrantedPathSet struct {
	WriteFiles []string
	ReadRoots  []string
	ReadFiles  []string
}

// Confinement describes the box for one command.
type Confinement struct {
	actionBinding
	ProcessControl bool
	// CredentialStore grants reading the installed OS credential stores.
	CredentialStore bool
	HostExecution   bool
	// ProjectID routes project-scoped grants.
	ProjectID string
	// Roots are attached write locations.
	Roots []string
	// GrantedWriteRoots are per-action reviewed write-root leases.
	GrantedWriteRoots []string
	// GrantedPaths holds ordinary literal write/read grants and tree read grants.
	GrantedPaths GrantedPathSet
	Workspaces   WorkspaceRoots
	// ReadRoots are read-only carve-outs.
	ReadRoots []string
	// ReadDenyPaths are per-action read exclusions.
	ReadDenyPaths []string
	// PathRules are the person's path rules that hold for this action.
	PathRules []pathrule.Rule
	// View is what this command's mounted worker view keeps out of its reach.
	View ViewBoundary
	// EgressOff records the observed deny cause.
	EgressOff EgressOffCause
	// SocketGrants are exact AF_UNIX connect literals validated at the choke point.
	SocketGrants []SocketGrant
	// HostServicePaths are host-served sockets admitted by exact path.
	HostServicePaths []string
	// DroppedSocketGrants records rejected socket grants.
	DroppedSocketGrants []SocketGrantDrop
	// ProtectedWriteGrants are approved protected-path write transactions.
	ProtectedWriteGrants []ProtectedPathGrant
	PolicyWriteGrants    []ProtectedPathGrant
	// DroppedProtectedWriteGrants records rejected write grants.
	DroppedProtectedWriteGrants []ProtectedPathDrop
	// ProtectedReadGrants are approved protected-path read transactions.
	ProtectedReadGrants []ProtectedPathGrant
	// DroppedProtectedReadGrants records rejected read grants.
	DroppedProtectedReadGrants []ProtectedPathDrop
	ControlPlanePermits        []*ControlPlanePermit
	controlPlaneAccess         []ControlPlaneAccessBinding
	// Network is the egress policy.
	Network NetworkMode
	// ProxyAddr is the action lease's HTTP endpoint.
	ProxyAddr string
	// SocksProxyAddr is the action lease's authenticated TCP endpoint.
	SocksProxyAddr string
	// LineageID names the descendants this action answers for. It attributes
	// mediated connections and never appears in a child environment.
	LineageID string
	// SocksProxyEnv enables mediated non-HTTP TCP routing.
	SocksProxyEnv bool
	// DirectIPPermits narrows direct IP by transport and port.
	DirectIPPermits []DirectIPPermit
	// LocalListen grants bind and accept independently of outbound authority.
	LocalListen bool
	// LocalListenPorts limits LocalListen to these ports; empty permits any local port.
	LocalListenPorts []uint16
	// LoopbackConnect permits local outbound connections without changing external egress.
	LoopbackConnect bool
	// LoopbackConnectPorts optionally limits local destination ports.
	LoopbackConnectPorts []uint16
	// Browser permits local listeners independently of LocalListen.
	Browser bool
	// Process sets resource limits, signal dispositions and starting terminal
	// context for the target.
	Process ProcessAttributes
}

type actionBinding struct {
	// OwnSockets are Unix sockets served by live processes of the requesting chat
	// whose folder is covered by session scratch or a current write grant. They
	// are populated by the macOS adapter during BindAction and kept separate from
	// SocketGrants so MaxSocketGrants counts only reviewed grants.
	OwnSockets []OwnSocket
	// socketEndpoints are compiled from retained action authority, never input.
	socketEndpoints map[string]string
	// lineage is the live descendant handle; BindAction opens it.
	lineage *lineage.Lineage
	// sessionSocketOwner binds a launch's private socket custody to the chat.
	sessionSocketOwner sessionSocketOwner
	// refusalTag names the bound action in every deny rule, so the kernel's
	// refusal reports reach its lease. BindAction mints it.
	refusalTag string
}

type sessionSocketOwner struct {
	projectID string
	chatID    string
}

// OwnSocket is a Unix socket served by a live process under the requesting
// chat's launch marks, reachable by reference without review.
type OwnSocket struct {
	Path    string
	Binding socketref.Binding
}

// DefaultConfinement builds the boundary for a valid rooted request.
func DefaultConfinement(req Request) (*Confinement, bool) {
	return ConfinementFor(req, "launch")
}

// ConfinementFor prepares the shared boundary and attributes preparation failures.
func ConfinementFor(req Request, caller string) (*Confinement, bool) {
	if req.HostExecution {
		if len(req.ControlPlanePermits) != 0 {
			return nil, false
		}
		return &Confinement{HostExecution: true, Network: NetworkDirectIP, Roots: append([]string(nil), req.Roots...), PathRules: slices.Clone(req.PathRules)}, true
	}
	prepared, err := prepareRequest(req)
	if err != nil {
		logConfinementPrepareError(caller, req, err)
		return nil, false
	}
	scratchOnly := req.ReadOnlyProject && prepared.SessionScratchRoot != ""
	if !confinementRequired() || !Available() || (len(prepared.Roots) == 0 && req.ActionWorkspace.Path() == "" && !scratchOnly) {
		return nil, false
	}
	c := &Confinement{
		ProcessControl:    req.ProcessControl,
		CredentialStore:   req.CredentialStore,
		ProjectID:         req.ProjectID,
		Roots:             prepared.Roots,
		GrantedWriteRoots: append([]string(nil), prepared.GrantedWriteRoots...),
		GrantedPaths: GrantedPathSet{
			WriteFiles: append([]string(nil), prepared.GrantedWriteFiles...),
			ReadRoots:  append([]string(nil), prepared.GrantedReadRoots...),
			ReadFiles:  append([]string(nil), prepared.GrantedReadFiles...),
		},
		Workspaces:                  WorkspaceRoots{SessionScratch: prepared.SessionScratchRoot, SessionOutput: req.SessionOutputRoot, Action: req.ActionWorkspace, OwnRootsOnly: req.OwnRootsOnly},
		ReadRoots:                   prepared.ReadRoots,
		ReadDenyPaths:               prepared.ReadDenyPaths,
		PathRules:                   slices.Clone(req.PathRules),
		View:                        prepared.View,
		SocketGrants:                prepared.SocketGrants,
		HostServicePaths:            prepared.HostServicePaths,
		DroppedSocketGrants:         prepared.Dropped,
		ProtectedWriteGrants:        prepared.ProtectedWrites,
		PolicyWriteGrants:           prepared.PolicyWrites,
		DroppedProtectedWriteGrants: prepared.DroppedProtected,
		ProtectedReadGrants:         prepared.ProtectedReads,
		DroppedProtectedReadGrants:  prepared.DroppedProtectedReads,
		ControlPlanePermits:         slices.Clone(req.ControlPlanePermits),
		LocalListen:                 prepared.LocalListen,
		LocalListenPorts:            prepared.LocalListenPorts,
		LoopbackConnect:             prepared.LoopbackConnect,
		LoopbackConnectPorts:        prepared.LoopbackConnectPorts,
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv("LYCAON_SANDBOX_NETWORK"))) {
	case "deny", "block", "none":
		c.Network = NetworkDeny
		c.EgressOff = EgressOffOverride
		return c, true
	}
	if prepared.Egress == EgressDeny {
		c.Network = NetworkDeny
		c.EgressOff = EgressOffOverride
		return c, true
	}
	if prepared.Egress == EgressDirectIP {
		c.Network = NetworkDirectIP
		c.DirectIPPermits = prepared.DirectIPPermits
		return c, true
	}
	c.Network = NetworkProxyOnly
	c.SocksProxyEnv = req.SocksProxyEnv
	return c, true
}

// BrowserConfinement permits local connections within the requested port scope.
// Public TCP/IP is denied; an empty port list permits every local port.
func BrowserConfinement(req Request) (*Confinement, bool) {
	c, ok := DefaultConfinement(req)
	if !ok || c == nil {
		return nil, false
	}
	out := *c
	out.Network = NetworkDeny
	out.EgressOff = EgressOffBrowser
	out.ProxyAddr = ""
	out.SocksProxyAddr = ""
	out.SocksProxyEnv = false
	out.Browser = true
	// Browser confinement permits only local network reach.
	out.LoopbackConnect = true
	return &out, true
}

// ErrNestedHelper rejects wrapping from a process that is already the confine helper.
var ErrNestedHelper = errors.New("confine: this process is already applying a sandbox profile")

// validateProfileInputs settles the grants every platform's rendering reads.
func validateProfileInputs(c Confinement) (Confinement, error) {
	if c.HostExecution {
		return c, fmt.Errorf("host execution has no sandbox profile")
	}
	if len(c.controlPlaneAccess) > 0 {
		scope := c.controlPlaneAccessScope()
		for _, grant := range c.controlPlaneAccess {
			if err := grant.Validate(scope); err != nil {
				return c, err
			}
		}
	}
	policy, err := ValidatePolicyWriteGrants(c.PolicyWriteGrants, c.Roots)
	if err != nil {
		return c, err
	}
	c.PolicyWriteGrants = policy
	normalized, err := normalizeSocketGrantList(c.SocketGrants)
	if err != nil {
		return c, err
	}
	applied, dropped, err := validateSocketGrants(normalized)
	if err != nil {
		return c, err
	}
	c.SocketGrants = applied
	c.DroppedSocketGrants = append(append([]SocketGrantDrop(nil), c.DroppedSocketGrants...), dropped...)
	return c, nil
}

func renderSeatbeltProfile(c Confinement, sockets socketref.Adapter) (string, error) {
	if sockets.CommandEndpoint {
		if err := validateSocketRealization(c.SocketGrants, socketref.RetainedObject); err != nil {
			return "", err
		}
		if err := c.SocketError(); err != nil {
			return "", err
		}
		for _, grant := range c.SocketGrants {
			if c.socketEndpoints[socketEndpointKey(grant.Binding, "unix")] == "" || c.socketEndpoints[socketEndpointKey(grant.Binding, "unixgram")] == "" {
				return "", &SocketResolveError{Code: SocketResolveChanged, Path: grant.ApprovedPath, Err: socketref.ErrUnbound}
			}
		}
		for _, own := range c.OwnSockets {
			if own.Binding.Mode() != socketref.RetainedObject || c.socketEndpoints[socketEndpointKey(own.Binding, "unix")] == "" || c.socketEndpoints[socketEndpointKey(own.Binding, "unixgram")] == "" {
				return "", &SocketResolveError{Code: SocketResolveChanged, Path: own.Path, Err: socketref.ErrUnbound}
			}
		}
	} else if err := validateSocketRealization(c.SocketGrants, socketref.KernelPathname); err != nil {
		return "", err
	}
	var b strings.Builder
	deny := denyReport(c.refusalTag, "")
	denyDir := denyReport(c.refusalTag, " "+refusalDirectoryMarker)
	b.WriteString("(version 1)\n")
	b.WriteString("(deny default" + deny + ")\n")
	writeProcessAllows(&b, c.ProcessControl)
	if c.Browser {
		writeBrowserAllows(&b)
	}
	if err := writeFilesystemRules(&b, c, deny, denyDir); err != nil {
		return "", err
	}
	if err := writeNetworkRules(&b, c); err != nil {
		return "", err
	}
	writeViewListenerDenials(&b, c.View, deny)
	writeHostCapabilityDenials(&b, deny)
	return b.String(), nil
}

// denyReport is the modifier a deny rule carries so the kernel's report of
// what it refused names the action (and optional marker); empty when unbound.
func denyReport(tag, suffix string) string {
	if tag == "" {
		return ""
	}
	return " (with message " + sbplString(refusalTagPrefix+tag+suffix) + ")"
}

func writeProcessAllows(b *strings.Builder, processControl bool) {
	b.WriteString("(allow process-fork)\n")
	b.WriteString("(allow process-exec*)\n")
	// Child signaling stays within the same boundary.
	if processControl {
		b.WriteString("(allow signal)\n")
	} else {
		b.WriteString("(allow signal (target same-sandbox))\n")
	}
	b.WriteString("(allow sysctl-read)\n")
	// Where macOS gates statfs and volume-space attributes, denial rounds the
	// values and reports a refusal for every program that asks.
	b.WriteString("(allow system-info (info-type \"vfs.disk-space\"))\n")
	b.WriteString("(allow mach-lookup)\n")
	b.WriteString("(allow ipc-posix-shm)\n")
	b.WriteString("(allow ipc-sysv-shm ipc-sysv-sem)\n")
	// Programs control the terminals they hold and may allocate more;
	// addTerminalRules decides which they can open.
	b.WriteString("(allow file-ioctl)\n")
	b.WriteString("(allow pseudo-tty)\n")
}

func writeBrowserAllows(b *strings.Builder) {
	b.WriteString("(allow process*)\n")
	b.WriteString("(allow process-info-pidinfo)\n")
	b.WriteString("(allow sysctl*)\n")
	b.WriteString("(allow mach*)\n")
	b.WriteString("(allow iokit*)\n")
	b.WriteString("(allow ipc*)\n")
	b.WriteString("(allow system-socket)\n")
	b.WriteString("(allow user-preference-read)\n")
	b.WriteString("(allow distributed-notification-post)\n")
	b.WriteString("(allow dynamic-code-generation)\n")
	b.WriteString("(allow hid-control)\n")
	b.WriteString("(allow file-map-executable)\n")
	b.WriteString("(allow file-clone)\n")
	b.WriteString("(allow nvram-get)\n")
	b.WriteString("(allow appleevent-send)\n")
	b.WriteString("(allow device-microphone)\n")
	b.WriteString("(allow device-camera)\n")
}

func writeFilesystemRules(b *strings.Builder, c Confinement, deny, denyDir string) error {
	rules, err := filesystemRules(c)
	if err != nil {
		return err
	}
	// The path rules follow every allow. An allow for one exact operation
	// outranks a deny for all writes, so the deny names those operations too.
	for _, rule := range rules.pathRules {
		expression := rule.compiled.Expression()
		reads := []fsMatch{{regex: expression, except: rule.compiled.Approved(pathrule.Read), exceptEntries: rule.compiled.ApprovedEntries(pathrule.Read), layer: rule.layer(AccessRead)}}
		writes := []fsMatch{{regex: expression, except: rule.compiled.Approved(pathrule.Write), exceptEntries: rule.compiled.ApprovedEntries(pathrule.Write), layer: rule.layer(AccessWrite)}}
		rules.add(fsRule{op: opRead, matches: reads})
		rules.add(fsRule{op: opStart, matches: reads})
		for _, op := range []fsOperation{opWrite, opWriteData, opUnlink} {
			rules.add(fsRule{op: op, matches: writes})
		}
		rules.add(fsRule{op: opUnlink, matches: literalMatches(rule.compiled.Folders(), rule.layer(AccessWrite))})
	}
	if err := rules.checkStringLengths(); err != nil {
		return err
	}
	rules.render(b, deny, denyDir)
	return nil
}

// filesystemRules builds the ordered filesystem policy for a confinement.
// Later rules override earlier decisions.
func filesystemRules(c Confinement) (FilesystemRules, error) {
	rules := FilesystemRules{roots: slices.Clone(c.Roots)}
	var err error
	if rules.pathRules, err = holdPathRules(c.PathRules); err != nil {
		return rules, err
	}
	writeRoots, err := c.writeRoots()
	if err != nil {
		return rules, err
	}
	// The read floor protects control-plane and key material.
	if err := requireReadFloorResolvable(); err != nil {
		return rules, err
	}
	rules.add(fsRule{op: opRead, allow: true, everywhere: true})
	deny := readDenyMatches(c)
	if len(deny) > 0 {
		// Denying file-read* blocks metadata probes too; frameworks such as
		// macOS Security stat a store before opening it and exit without a
		// kernel refusal report when stat succeeds on an unreadable file.
		rules.add(fsRule{op: opRead, matches: deny})
		allow := workspaceReadAllowBacks(c)
		allow = append(allow, resolveEach(c.ReadRoots)...)
		allow = append(allow, ordinaryGrantedReadRoots(c)...)
		allow = append(allow, c.privateWorkRoots()...)
		addManagedReadRoots(&rules, deny, allow)
		// An approved read or protected write grant also lifts the read denials beneath it (D6).
		var subtrees, literals []string
		for _, g := range c.ProtectedReadGrants {
			if g.Subtree {
				subtrees = append(subtrees, g.ResolvedPath)
			} else {
				literals = append(literals, g.ResolvedPath)
			}
		}
		for _, g := range c.ProtectedWriteGrants {
			if g.Subtree {
				subtrees = append(subtrees, g.ResolvedPath)
			} else {
				literals = append(literals, g.ResolvedPath)
			}
		}
		if reopenedFiles := reopenedOrdinaryReadFiles(deny, c.GrantedPaths.ReadFiles); len(reopenedFiles) > 0 {
			literals = append(literals, reopenedFiles...)
		}
		rules.add(fsRule{op: opRead, allow: true, matches: append(subpathMatches(subtrees, ""), literalMatches(literals, "")...)})
		allow = append(allow, subtrees...)
		if c.CredentialStore {
			stores := installedKeyMaterial().OSStores
			storeRoots, keychains := credentialStoreReadRoots(stores), darwinLoginKeychainLiterals(stores)
			rules.add(fsRule{op: opRead, allow: true, matches: append(subpathMatches(storeRoots, ""), literalMatches(keychains, "")...)})
			allow = mergeSortedStrings(allow, storeRoots)
			literals = mergeSortedStrings(literals, keychains)
		}
		// Ancestor metadata permits traversal into allowed descendants.
		if len(allow) > 0 || len(literals) > 0 {
			ancestors := traversalAncestors(matchPaths(deny), append(append([]string(nil), allow...), literals...))
			if c.CredentialStore {
				ancestors = mergeSortedStrings(ancestors, darwinLoginKeychainMetadataDirs(installedKeyMaterial().OSStores))
			}
			rules.add(fsRule{op: opReadMetadata, allow: true, matches: literalMatches(ancestors, "")})
		}
	}
	addControlPlaneReadFloor(&rules, c)
	// Device sinks complement ordinary write roots.
	sinks := subpathMatches(writeRoots, "")
	sinks = append(sinks,
		fsMatch{literal: "/dev/null"},
		fsMatch{subpath: "/dev/fd"},
		fsMatch{literal: "/dev/tty"},
		fsMatch{literal: "/dev/ptmx"},
		fsMatch{literal: "/dev/dtracehelper"},
	)
	rules.add(fsRule{op: opWrite, allow: true, matches: sinks})
	rules.closeTemporaryCacheOverlap(c, writeRoots)

	specs, err := HardDenyWriteSpecs(c)
	if err != nil {
		return rules, err
	}
	rules.add(denySpecRule(specs, FloorBaseline, FloorProtected))
	rules.add(fsRule{op: opWrite, allow: true, matches: subpathMatches(resolveEach(c.GrantedWriteRoots), "")})
	rules.add(fsRule{op: opWrite, allow: true, matches: literalMatches(grantedWriteFileSpellings(c.GrantedPaths.WriteFiles), "")})
	rules.add(fsRule{op: opWrite, allow: true, matches: subpathMatches(workspaceAllowBacks(c), "")})
	// The view floor precedes the protected floors, so reopening a worker's own roots never lifts them.
	addViewStorageFloor(&rules, c.View)
	rules.add(denySpecRule(specs, FloorProtected))
	rules.add(protectedGrantRule(c.ProtectedWriteGrants))
	rules.add(denySpecRule(specs, FloorAgentPolicy))
	rules.add(protectedGrantRule(c.PolicyWriteGrants))
	addPolicyLookups(&rules, agentPolicyLookups(c.Roots, writeRoots), c.PolicyWriteGrants)
	rules.add(denySpecRule(specs, FloorControlPlane))
	// Raw disk devices stay unwritable under every grant.
	rules.add(fsRule{op: opWrite, matches: []fsMatch{
		{regex: "^/dev/disk", layer: FloorControlPlane},
		{regex: "^/dev/rdisk", layer: FloorControlPlane},
	}})
	addTerminalRules(&rules, c.Process.Terminal)
	if err := addSSHKnownHostsAccess(&rules, c); err != nil {
		return rules, err
	}
	closeViewStorage(&rules, c.View)
	addControlPlaneAccess(&rules, c)
	// An ordinary directory grant must not move a control-plane parent.
	pins := controlPlaneAncestorPins(writeRoots, controlPlaneReadDenyRootsResolved())
	rules.add(fsRule{op: opUnlink, matches: literalMatches(pins, FloorControlPlane)})
	if err := rules.checkStringLengths(); err != nil {
		return rules, err
	}
	err = rules.compilePatterns()
	return rules, err
}

// readDenyMatches lists the read floor with the layer each entry protects.
func readDenyMatches(c Confinement) []fsMatch {
	var out []fsMatch
	if !secretReadDenyDisabled() {
		out = append(out, subpathMatches(resolveEach(controlPlaneReadDenyRoots()), FloorReadControlPlane)...)
		for _, e := range filepath.SplitList(strings.TrimSpace(os.Getenv("LYCAON_SANDBOX_DENY_READ"))) {
			if strings.TrimSpace(e) != "" {
				out = append(out, subpathMatches(resolveEach([]string{e}), FloorReadConfigured)...)
			}
		}
	}
	stores := installedKeyMaterial().OSStores
	for _, p := range KeyMaterialReadDenyPaths() {
		layer := FloorReadKeyMaterial
		if !c.CredentialStore && stores.denies(p) {
			layer = FloorReadCredentialStore
		}
		out = append(out, subpathMatches([]string{p}, layer)...)
	}
	return append(out, subpathMatches(resolveEach(c.ReadDenyPaths), FloorReadConfigured)...)
}

func matchPaths(matches []fsMatch) []string {
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		out = append(out, m.subpath)
	}
	return out
}

func denySpecRule(specs []HardDenyWriteSpec, layers ...FloorLayer) fsRule {
	rule := fsRule{op: opWrite}
	for _, spec := range specs {
		if !slices.Contains(layers, spec.Layer) {
			continue
		}
		rule.matches = append(rule.matches, fsMatch{
			literal: spec.Literal, regex: spec.Regex, subpath: spec.Subpath,
			except: spec.ExceptSubpaths, layer: spec.Layer,
		})
	}
	return rule
}

// workspaceAllowBacks re-allows validated control-plane workspaces.
func workspaceAllowBacks(c Confinement) []string {
	dir, err := configdir.Root()
	if err != nil || strings.TrimSpace(dir) == "" {
		return nil
	}
	controls := []string{fspath.CanonicalPath(dir)}
	for _, folder := range placementFolders(dir) {
		controls = append(controls, fspath.CanonicalPath(folder.Path))
	}
	var backs []string
	candidates := append(append([]string(nil), c.Roots...), c.GrantedWriteRoots...)
	candidates = append(candidates, c.privateWorkRoots()...)
	for _, r := range candidates {
		if r = strings.TrimSpace(r); r == "" {
			continue
		}
		p := fspath.CanonicalPath(r)
		for _, control := range controls {
			if pathUnderTree(p, control) {
				backs = append(backs, p)
				break
			}
		}
	}
	sort.Strings(backs)
	return backs
}

func pathUnderTree(path, tree string) bool {
	return strings.HasPrefix(path, tree+string(filepath.Separator))
}

// protectedGrantRule emits approved protected-path write exceptions.
func protectedGrantRule(grants []ProtectedPathGrant) fsRule {
	rule := fsRule{op: opWrite, allow: true}
	for _, g := range grants {
		if g.Subtree {
			rule.matches = append(rule.matches, fsMatch{subpath: g.ResolvedPath})
		} else {
			rule.matches = append(rule.matches, fsMatch{literal: g.ResolvedPath})
		}
	}
	return rule
}

// addPolicyLookups keeps what a program prepared elsewhere from becoming
// project configuration. No grant answers these denials: the content is
// approved where the loaders read it.
func addPolicyLookups(rules *FilesystemRules, lookups policyLookups, grants []ProtectedPathGrant) {
	matches := subpathMatches(lookups.links, FloorAgentPolicy)
	for _, folder := range lookups.folders {
		m := fsMatch{literal: folder, layer: FloorAgentPolicy}
		for _, g := range grants {
			m.newFolder = m.newFolder || PathAtOrUnder(g.ResolvedPath, folder)
		}
		matches = append(matches, m)
	}
	rules.add(fsRule{op: opCreate, matches: matches})
}

func writeHostCapabilityDenials(b *strings.Builder, deny string) {
	b.WriteString("(deny mach-lookup\n")
	b.WriteString("  (global-name \"com.apple.system.powerd\")\n")
	b.WriteString("  (global-name \"com.apple.PowerManagement.control\")\n")
	if deny != "" {
		b.WriteString("  " + strings.TrimSpace(deny) + "\n")
	}
	b.WriteString(")\n")
	// A process that could detach its own view would lose the only path to its work.
	b.WriteString("(deny file-mount" + deny + ")\n")
	b.WriteString("(deny file-unmount" + deny + ")\n")
}

// pathUnder reports whether path is root or lies beneath it, with the remainder
// after root.
func pathUnder(path, root string) (string, bool) {
	if path == root {
		return "", true
	}
	if strings.HasPrefix(path, root+"/") {
		return strings.TrimPrefix(path, root), true
	}
	return "", false
}

// sbplString renders a Scheme string literal for SBPL, escaping backslashes,
// quotes, control characters, and Seatbelt ${ variable prefixes.
func sbplString(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	s = strings.ReplaceAll(s, "\n", `\n`)
	s = strings.ReplaceAll(s, "\r", `\r`)
	s = strings.ReplaceAll(s, "\t", `\t`)
	// Seatbelt parses ${...} inside filter strings as variable references,
	// rejecting malformed names and failing to match literal paths for valid
	// names such as ${HOME}. Emitting \\${ yields \${ after Scheme string
	// decoding, which Seatbelt treats as literal ${.
	s = strings.ReplaceAll(s, "${", `\\${`)
	return `"` + s + `"`
}

// IsHelperInvocation reports whether argv requests helper dispatch.
func IsHelperInvocation(argv []string) bool {
	return len(argv) >= 2 && argv[1] == helperFlag
}
