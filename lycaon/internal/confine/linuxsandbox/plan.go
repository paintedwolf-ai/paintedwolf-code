// Package linuxsandbox applies one command's boundary plan inside Linux
// namespaces with Landlock and seccomp, attests the kernel facts before the
// target runs, and relays signals and exit status for it.
package linuxsandbox

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/linuxbus"
)

// PlanVersion is the plan shape this helper reads.
const PlanVersion = 3

// Plan is the typed boundary the helper applies. The host renders it from the
// same policy inputs as the macOS profile; the helper never widens it.
type Plan struct {
	Version int `json:"version"`
	// Probe exits after attestation instead of running the target.
	Probe bool `json:"probe,omitempty"`
	// ProcessControl records the approved capability. Inside a PID namespace
	// it grants nothing beyond the namespace's own reach.
	ProcessControl bool       `json:"process_control,omitempty"`
	Attest         Attest     `json:"attest"`
	Filesystem     Filesystem `json:"filesystem"`
	Network        Network    `json:"network"`
}

// Attest carries the facts attestation compares against.
type Attest struct {
	// HostNamespaces are the engine's namespace identities by kind. The helper
	// must find every one of them different before it runs the target.
	HostNamespaces map[string]string `json:"host_namespaces"`
	// Omit names one step the helper leaves unapplied so attestation can be
	// exercised. Only tests set it; the helper refuses to run the target.
	Omit string `json:"omit,omitempty"`
}

// Namespace kinds attestation compares, named as /proc/self/ns lists them.
const (
	NamespaceUser  = "user"
	NamespaceMount = "mnt"
	NamespacePID   = "pid"
	NamespaceNet   = "net"
	NamespaceIPC   = "ipc"
)

// Steps Attest.Omit may name.
const (
	OmitLandlock = "landlock"
	OmitSeccomp  = "seccomp"
)

// Filesystem is the mount and Landlock expression of the filesystem rules.
// Landlock grants are positive; mounts express the denials inside them.
type Filesystem struct {
	// WriteRoots are directories the process may read and change.
	WriteRoots []string `json:"write_roots"`
	// WriteFiles are exact files the process may read and change.
	WriteFiles []string `json:"write_files"`
	// ControlPlaneWriteFiles are exact file writes that cannot move or link the entry.
	ControlPlaneWriteFiles []string `json:"control_plane_write_files,omitempty"`
	// WriteOnlyFiles excludes reads when only the write was reviewed.
	WriteOnlyFiles []string `json:"write_only_files,omitempty"`
	// ReadOnly are paths below a write grant the process may read but not change.
	ReadOnly []string `json:"read_only"`
	// Hidden are paths replaced by an empty read-only placeholder.
	Hidden []string `json:"hidden"`
	// Restored re-exposes real paths below a hidden or read-only ancestor. The
	// Landlock rules decide what the process may do there.
	Restored []string `json:"restored"`
	// ReadOnlyNames are basenames protected at any depth below a directory,
	// including entries created after launch.
	ReadOnlyNames []NamedFloor `json:"read_only_names,omitempty"`
	// PinnedAncestors hold directory entries against unlink and rename.
	PinnedAncestors []string `json:"pinned_ancestors,omitempty"`
}

// Network modes, matching the confinement's network mode names.
const (
	NetworkDeny      = "deny"
	NetworkProxyOnly = "proxy_only"
	NetworkDirectIP  = "direct_ip"
)

// Network is the egress expression. Every mode runs in a network namespace
// holding one loopback interface. ProxyOnly adds the mediated endpoints there,
// served from the host by the outer helper. The supervisor admits the other
// grants call by call: loopback connects, listeners, direct IP, and exact
// Unix-socket paths reach the host only through sockets it creates or
// connects itself. Datagrams never leave the namespace on a socket the
// process holds: the outer helper relays them to the host's loopback services
// and carries them to other hosts through a gateway interface, deciding each
// datagram itself.
type Network struct {
	SessionSocketRoot    string           `json:"session_socket_root,omitempty"`
	ReviewedSocketRoots  []string         `json:"reviewed_socket_roots,omitempty"`
	Mode                 string           `json:"mode"`
	LoopbackConnect      bool             `json:"loopback_connect,omitempty"`
	LoopbackConnectPorts []uint16         `json:"loopback_connect_ports,omitempty"`
	Listen               bool             `json:"listen,omitempty"`
	ListenPorts          []uint16         `json:"listen_ports,omitempty"`
	ProxyAddr            string           `json:"proxy_addr,omitempty"`
	SocksProxyAddr       string           `json:"socks_proxy_addr,omitempty"`
	DirectIPPermits      []DirectIPPermit `json:"direct_ip_permits,omitempty"`
	// SocketGrants connect through retained descriptors owned by the outer helper.
	SocketGrants         []SocketGrant                  `json:"socket_grants,omitempty"`
	CredentialReadPolicy *linuxbus.CredentialReadPolicy `json:"credential_read_policy,omitempty"`
	// Resolvers are the host's resolvers, in order, that direct IP reaches
	// names through.
	Resolvers []string `json:"resolvers,omitempty"`
	Browser   bool     `json:"browser,omitempty"`
}

// SocketReferenceFD is the first inherited destination descriptor. The earlier
// slots carry the profile, lineage marker, refusal report and inner control.
const SocketReferenceFD = 7

// SocketGrant associates an approved selector with its retained destination.
type SocketGrant struct {
	Path           string `json:"path"`
	FD             int    `json:"fd"`
	CredentialRead bool   `json:"credential_read,omitempty"`
	// Delegated is set when the retained object is a delegated service's
	// endpoint socket, however the grant named it.
	Delegated DelegatedService `json:"delegated,omitempty"`
}

// DirectIPPermit narrows direct IP by transport and port.
type DirectIPPermit struct {
	Protocol string `json:"protocol"`
	Port     uint16 `json:"port"`
}

// DatagramGateway reports whether datagrams may leave for other hosts, which
// they do only through the gateway the outer helper serves.
func (n Network) DatagramGateway() bool {
	if n.Mode != NetworkDirectIP {
		return false
	}
	if len(n.DirectIPPermits) == 0 {
		return true
	}
	for _, p := range n.DirectIPPermits {
		if p.Protocol == "udp" {
			return true
		}
	}
	return false
}

// LoopbackDatagrams reports whether datagrams may reach the host's loopback
// services, which they do through relays the outer helper serves.
func (n Network) LoopbackDatagrams() bool {
	return n.Mode == NetworkDirectIP || n.LoopbackConnect
}

// Unsupported is a plan this helper cannot express. The launch fails closed
// and names what it could not apply.
type Unsupported struct {
	Code   string
	Detail string
}

// Codes an Unsupported refusal carries.
const (
	UnsupportedPlanVersion    = "plan_version"
	UnsupportedNetworkMode    = "network_mode"
	UnsupportedNetworkGrant   = "network_grant"
	UnsupportedFilesystemRule = "filesystem_rule"
)

func (u *Unsupported) Error() string {
	if u.Detail == "" {
		return "linux sandbox cannot express this boundary: " + u.Code
	}
	return "linux sandbox cannot express this boundary: " + u.Code + ": " + u.Detail
}

// RawPath carries a filesystem path or name across a JSON boundary as raw
// bytes (base64) so non-UTF-8 bytes survive unchanged instead of turning into
// U+FFFD.
type RawPath string

func (p RawPath) MarshalJSON() ([]byte, error) {
	return json.Marshal([]byte(p))
}

func (p *RawPath) UnmarshalJSON(data []byte) error {
	var b []byte
	if err := json.Unmarshal(data, &b); err != nil {
		return err
	}
	*p = RawPath(b)
	return nil
}

// RawPaths converts path strings into their byte-preserving wire form.
func RawPaths(in []string) []RawPath {
	if len(in) == 0 {
		return nil
	}
	out := make([]RawPath, len(in))
	for i, s := range in {
		out[i] = RawPath(s)
	}
	return out
}

// PlainPaths converts byte-preserving wire paths back into strings.
func PlainPaths(in []RawPath) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, len(in))
	for i, p := range in {
		out[i] = string(p)
	}
	return out
}

type planWire struct {
	Version        int            `json:"version"`
	Probe          bool           `json:"probe,omitempty"`
	ProcessControl bool           `json:"process_control,omitempty"`
	Attest         Attest         `json:"attest"`
	Filesystem     filesystemWire `json:"filesystem"`
	Network        networkWire    `json:"network"`
}

type filesystemWire struct {
	WriteRoots             []RawPath        `json:"write_roots"`
	WriteFiles             []RawPath        `json:"write_files"`
	ControlPlaneWriteFiles []RawPath        `json:"control_plane_write_files,omitempty"`
	WriteOnlyFiles         []RawPath        `json:"write_only_files,omitempty"`
	ReadOnly               []RawPath        `json:"read_only"`
	Hidden                 []RawPath        `json:"hidden"`
	Restored               []RawPath        `json:"restored"`
	ReadOnlyNames          []namedFloorWire `json:"read_only_names,omitempty"`
	PinnedAncestors        []RawPath        `json:"pinned_ancestors,omitempty"`
}

type namedFloorWire struct {
	Below RawPath `json:"below"`
	Name  RawPath `json:"name"`
}

type networkWire struct {
	SessionSocketRoot    RawPath                        `json:"session_socket_root,omitempty"`
	ReviewedSocketRoots  []RawPath                      `json:"reviewed_socket_roots,omitempty"`
	Mode                 string                         `json:"mode"`
	LoopbackConnect      bool                           `json:"loopback_connect,omitempty"`
	LoopbackConnectPorts []uint16                       `json:"loopback_connect_ports,omitempty"`
	Listen               bool                           `json:"listen,omitempty"`
	ListenPorts          []uint16                       `json:"listen_ports,omitempty"`
	ProxyAddr            string                         `json:"proxy_addr,omitempty"`
	SocksProxyAddr       string                         `json:"socks_proxy_addr,omitempty"`
	DirectIPPermits      []DirectIPPermit               `json:"direct_ip_permits,omitempty"`
	SocketGrants         []socketGrantWire              `json:"socket_grants,omitempty"`
	CredentialReadPolicy *linuxbus.CredentialReadPolicy `json:"credential_read_policy,omitempty"`
	Resolvers            []string                       `json:"resolvers,omitempty"`
	Browser              bool                           `json:"browser,omitempty"`
}

type socketGrantWire struct {
	Path           RawPath          `json:"path"`
	FD             int              `json:"fd"`
	CredentialRead bool             `json:"credential_read,omitempty"`
	Delegated      DelegatedService `json:"delegated,omitempty"`
}

// Encode renders the plan for the inherited pipe.
func (p Plan) Encode() ([]byte, error) {
	p.Filesystem = p.Filesystem.sorted()
	var named []namedFloorWire
	if len(p.Filesystem.ReadOnlyNames) > 0 {
		named = make([]namedFloorWire, len(p.Filesystem.ReadOnlyNames))
		for i, n := range p.Filesystem.ReadOnlyNames {
			named[i] = namedFloorWire{Below: RawPath(n.Below), Name: RawPath(n.Name)}
		}
	}
	var grants []socketGrantWire
	if len(p.Network.SocketGrants) > 0 {
		grants = make([]socketGrantWire, len(p.Network.SocketGrants))
		for i, g := range p.Network.SocketGrants {
			grants[i] = socketGrantWire{
				Path:           RawPath(g.Path),
				FD:             g.FD,
				CredentialRead: g.CredentialRead,
				Delegated:      g.Delegated,
			}
		}
	}
	w := planWire{
		Version:        p.Version,
		Probe:          p.Probe,
		ProcessControl: p.ProcessControl,
		Attest:         p.Attest,
		Filesystem: filesystemWire{
			WriteRoots:             RawPaths(p.Filesystem.WriteRoots),
			WriteFiles:             RawPaths(p.Filesystem.WriteFiles),
			ControlPlaneWriteFiles: RawPaths(p.Filesystem.ControlPlaneWriteFiles),
			WriteOnlyFiles:         RawPaths(p.Filesystem.WriteOnlyFiles),
			ReadOnly:               RawPaths(p.Filesystem.ReadOnly),
			Hidden:                 RawPaths(p.Filesystem.Hidden),
			Restored:               RawPaths(p.Filesystem.Restored),
			ReadOnlyNames:          named,
			PinnedAncestors:        RawPaths(p.Filesystem.PinnedAncestors),
		},
		Network: networkWire{
			SessionSocketRoot:    RawPath(p.Network.SessionSocketRoot),
			ReviewedSocketRoots:  RawPaths(p.Network.ReviewedSocketRoots),
			Mode:                 p.Network.Mode,
			LoopbackConnect:      p.Network.LoopbackConnect,
			LoopbackConnectPorts: p.Network.LoopbackConnectPorts,
			Listen:               p.Network.Listen,
			ListenPorts:          p.Network.ListenPorts,
			ProxyAddr:            p.Network.ProxyAddr,
			SocksProxyAddr:       p.Network.SocksProxyAddr,
			DirectIPPermits:      p.Network.DirectIPPermits,
			SocketGrants:         grants,
			CredentialReadPolicy: p.Network.CredentialReadPolicy,
			Resolvers:            p.Network.Resolvers,
			Browser:              p.Network.Browser,
		},
	}
	return json.Marshal(w)
}

// DecodePlan reads a plan the host rendered and checks its version.
func DecodePlan(raw []byte) (Plan, error) {
	var w planWire
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&w); err != nil {
		return Plan{}, fmt.Errorf("decode boundary plan: %w", err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return Plan{}, fmt.Errorf("boundary plan must contain one object")
	}
	if w.Version != PlanVersion {
		return Plan{}, &Unsupported{Code: UnsupportedPlanVersion, Detail: fmt.Sprintf("version %d, helper reads %d", w.Version, PlanVersion)}
	}
	var named []NamedFloor
	if len(w.Filesystem.ReadOnlyNames) > 0 {
		named = make([]NamedFloor, len(w.Filesystem.ReadOnlyNames))
		for i, n := range w.Filesystem.ReadOnlyNames {
			named[i] = NamedFloor{Below: string(n.Below), Name: string(n.Name)}
		}
	}
	var grants []SocketGrant
	if len(w.Network.SocketGrants) > 0 {
		grants = make([]SocketGrant, len(w.Network.SocketGrants))
		for i, g := range w.Network.SocketGrants {
			grants[i] = SocketGrant{
				Path:           string(g.Path),
				FD:             g.FD,
				CredentialRead: g.CredentialRead,
				Delegated:      g.Delegated,
			}
		}
	}
	return Plan{
		Version:        w.Version,
		Probe:          w.Probe,
		ProcessControl: w.ProcessControl,
		Attest:         w.Attest,
		Filesystem: Filesystem{
			WriteRoots:             PlainPaths(w.Filesystem.WriteRoots),
			WriteFiles:             PlainPaths(w.Filesystem.WriteFiles),
			ControlPlaneWriteFiles: PlainPaths(w.Filesystem.ControlPlaneWriteFiles),
			WriteOnlyFiles:         PlainPaths(w.Filesystem.WriteOnlyFiles),
			ReadOnly:               PlainPaths(w.Filesystem.ReadOnly),
			Hidden:                 PlainPaths(w.Filesystem.Hidden),
			Restored:               PlainPaths(w.Filesystem.Restored),
			ReadOnlyNames:          named,
			PinnedAncestors:        PlainPaths(w.Filesystem.PinnedAncestors),
		},
		Network: Network{
			SessionSocketRoot:    string(w.Network.SessionSocketRoot),
			ReviewedSocketRoots:  PlainPaths(w.Network.ReviewedSocketRoots),
			Mode:                 w.Network.Mode,
			LoopbackConnect:      w.Network.LoopbackConnect,
			LoopbackConnectPorts: w.Network.LoopbackConnectPorts,
			Listen:               w.Network.Listen,
			ListenPorts:          w.Network.ListenPorts,
			ProxyAddr:            w.Network.ProxyAddr,
			SocksProxyAddr:       w.Network.SocksProxyAddr,
			DirectIPPermits:      w.Network.DirectIPPermits,
			SocketGrants:         grants,
			CredentialReadPolicy: w.Network.CredentialReadPolicy,
			Resolvers:            w.Network.Resolvers,
			Browser:              w.Network.Browser,
		},
	}, nil
}

// Validate reports the first part of the plan this helper cannot express.
func (p Plan) Validate() error {
	if p.Version != PlanVersion {
		return &Unsupported{Code: UnsupportedPlanVersion, Detail: fmt.Sprintf("version %d, helper reads %d", p.Version, PlanVersion)}
	}
	n := p.Network
	switch n.Mode {
	case NetworkDeny:
	case NetworkProxyOnly:
		if n.ProxyAddr == "" && n.SocksProxyAddr == "" {
			return &Unsupported{Code: UnsupportedNetworkGrant, Detail: "proxy_only without a mediated endpoint"}
		}
	case NetworkDirectIP:
		for _, permit := range n.DirectIPPermits {
			if permit.Protocol != "tcp" && permit.Protocol != "udp" {
				return &Unsupported{Code: UnsupportedNetworkGrant, Detail: "direct_ip " + permit.Protocol + " permit"}
			}
		}
	default:
		return &Unsupported{Code: UnsupportedNetworkMode, Detail: n.Mode}
	}
	for _, named := range p.Filesystem.ReadOnlyNames {
		if !filepath.IsAbs(named.Below) || named.Name == "" || strings.ContainsRune(named.Name, '/') {
			return &Unsupported{Code: UnsupportedFilesystemRule, Detail: "protected name " + named.Name + " below " + named.Below}
		}
	}
	for _, path := range p.Filesystem.ControlPlaneWriteFiles {
		if !filepath.IsAbs(path) || filepath.Clean(path) != path || !slices.Contains(p.Filesystem.WriteFiles, path) {
			return &Unsupported{Code: UnsupportedFilesystemRule, Detail: "invalid exact control-plane write"}
		}
	}
	for _, path := range p.Filesystem.WriteOnlyFiles {
		if !slices.Contains(p.Filesystem.ControlPlaneWriteFiles, path) {
			return &Unsupported{Code: UnsupportedFilesystemRule, Detail: "invalid write-only control-plane entry"}
		}
	}
	for _, pin := range p.Filesystem.PinnedAncestors {
		if !filepath.IsAbs(pin) || pin != filepath.Clean(pin) || pin == "/" || strings.ContainsRune(pin, 0) {
			return &Unsupported{Code: UnsupportedFilesystemRule, Detail: "invalid pinned ancestor"}
		}
	}
	if root := n.SessionSocketRoot; root != "" && (!filepath.IsAbs(root) || filepath.Clean(root) != root || root == "/" || strings.ContainsRune(root, 0)) {
		return &Unsupported{Code: UnsupportedNetworkGrant, Detail: "invalid session socket root"}
	}
	seenSocketRoots := map[string]bool{n.SessionSocketRoot: true}
	for _, root := range n.ReviewedSocketRoots {
		if n.SessionSocketRoot == "" || !filepath.IsAbs(root) || filepath.Clean(root) != root || root == "/" ||
			strings.ContainsRune(root, 0) || seenSocketRoots[root] || !slices.Contains(p.Filesystem.WriteRoots, root) {
			return &Unsupported{Code: UnsupportedNetworkGrant, Detail: "reviewed socket directory needs session custody and write authority"}
		}
		seenSocketRoots[root] = true
	}
	if len(n.SocketGrants) > 8 {
		return &Unsupported{Code: UnsupportedNetworkGrant, Detail: "too many socket references"}
	}
	seenSockets := make(map[string]bool)
	seenFDs := make(map[int]bool)
	credentialRead := false
	for _, grant := range n.SocketGrants {
		if !filepath.IsAbs(grant.Path) || strings.ContainsRune(grant.Path, 0) || grant.FD < SocketReferenceFD || grant.FD >= SocketReferenceFD+8 || seenSockets[grant.Path] || seenFDs[grant.FD] || (n.SessionSocketRoot != "" && grant.FD == SocketReferenceFD+len(n.SocketGrants)) {
			return &Unsupported{Code: UnsupportedNetworkGrant, Detail: "invalid or repeated socket reference"}
		}
		if grant.Delegated != "" && grant.Delegated != DelegatedNixDaemon {
			return &Unsupported{Code: UnsupportedNetworkGrant, Detail: "unknown delegated service " + string(grant.Delegated)}
		}
		if grant.CredentialRead {
			if grant.Delegated != "" {
				return &Unsupported{Code: UnsupportedNetworkGrant, Detail: "credential read cannot delegate host authority"}
			}
			credentialRead = true
		}
		seenSockets[grant.Path], seenFDs[grant.FD] = true, true
	}
	if credentialRead != (n.CredentialReadPolicy != nil) {
		return &Unsupported{Code: UnsupportedNetworkGrant, Detail: "credential read requires its frozen policy"}
	}
	if n.CredentialReadPolicy != nil {
		if err := n.CredentialReadPolicy.Validate(); err != nil {
			return &Unsupported{Code: UnsupportedNetworkGrant, Detail: err.Error()}
		}
	}
	return nil
}

// sorted orders every list so plans compare and apply deterministically.
func (f Filesystem) sorted() Filesystem {
	for _, list := range []*[]string{&f.WriteRoots, &f.WriteFiles, &f.ControlPlaneWriteFiles, &f.WriteOnlyFiles, &f.ReadOnly, &f.Hidden, &f.Restored, &f.PinnedAncestors} {
		*list = dedupeSorted(*list)
	}
	sort.Slice(f.ReadOnlyNames, func(i, j int) bool {
		a, b := f.ReadOnlyNames[i], f.ReadOnlyNames[j]
		return a.Below < b.Below || (a.Below == b.Below && a.Name < b.Name)
	})
	return f
}

func dedupeSorted(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	seen := map[string]bool{}
	for _, s := range in {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}
