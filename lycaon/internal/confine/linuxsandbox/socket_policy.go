package linuxsandbox

import (
	"net/netip"
	"path/filepath"
	"slices"
	"strings"
)

// SocketOp is a socket syscall the supervisor decides and performs.
type SocketOp string

const (
	OpConnect SocketOp = "connect"
	OpBind    SocketOp = "bind"
	OpListen  SocketOp = "listen"
)

// SocketRequest is what the supervisor read about one notified syscall: the
// socket as it was when the supervisor took its own descriptor for it, and
// the address from the supervisor's own copy. A Unix pathname only selects an
// approved retained destination; it is never replayed for the kernel connect.
type SocketRequest struct {
	Op SocketOp
	// Unix is a path-socket address, already resolved to its real path.
	Unix string
	// Abstract marks an abstract or unnamed Unix-domain address.
	Abstract bool
	// IP is an internet address; zero when the call named none.
	IP netip.AddrPort
	// Stream is true for SOCK_STREAM.
	Stream bool
	// Seqpacket is true for SOCK_SEQPACKET pathname connections.
	Seqpacket bool
	// HostSocket reports that the socket lives in the host's network namespace
	// because the supervisor put it there.
	HostSocket bool
	// HostListener reports a host socket the supervisor created for a granted
	// listener.
	HostListener bool
	// SandboxListener reports that a socket inside the sandbox listens on the
	// destination port.
	SandboxListener bool
}

// Action is what the supervisor does with a notified syscall.
type Action int

const (
	// Refuse answers EACCES without running the call.
	Refuse Action = iota
	// Perform runs the call on the supervisor's descriptor for the target's
	// socket with the supervisor's copy of the address.
	Perform
	// HostSocket runs the call on a fresh socket in the host's namespace and,
	// when it succeeds, puts that socket in place of the target's. Only stream
	// sockets go there, connected or listening, so none can be pointed at a
	// new destination afterwards.
	HostSocket
	SessionSocket
)

// Decision is the supervisor's verdict and, when the operation will not reach
// its destination, the refusal to report.
type Decision struct {
	Action Action
	// SocketFD is the retained destination for an admitted pathname connect.
	SocketFD int
	// Bind is the host address a granted listener binds.
	Bind netip.AddrPort
	// Relay asks for a relay inside the sandbox to the host's loopback service
	// at the destination before a datagram connect is performed.
	Relay bool
	// Expose is the host loopback address a granted datagram listener is
	// relayed from; it is bound before the sandbox's bind is performed.
	Expose netip.AddrPort
	// Refusal is set when the operation will not reach its destination.
	Refusal *Refusal
}

// Refusal is one refused operation as the supervisor reports it, in
// the vocabulary the macOS kernel uses for the same operation.
type Refusal struct {
	Operation string `json:"operation,omitempty"`
	Target    string `json:"target,omitempty"`
	Process   string `json:"process,omitempty"`
	// CreatesDirectory identifies a refused mkdir syscall.
	CreatesDirectory bool `json:"creates_directory,omitempty"`
	// Unexamined marks a call the supervisor refused because it could not
	// read it; what it would have reached is unknown.
	Unexamined bool `json:"unexamined,omitempty"`
}

// Decide applies the plan's network grants to one socket request.
func (n Network) Decide(r SocketRequest) Decision {
	switch {
	case r.Op == OpListen:
		return n.decideListen(r)
	case r.Unix != "" || r.Abstract:
		return n.decideUnix(r)
	case !r.IP.IsValid():
		// An unspecified address dissolves an association; it reaches nothing.
		return Decision{Action: Perform}
	case r.Op == OpBind:
		return n.decideBind(r)
	default:
		return n.decideOutbound(r)
	}
}

func (n Network) decideUnix(r SocketRequest) Decision {
	switch {
	case r.Abstract:
		// Abstract names belong to the sandbox's own network namespace.
		return Decision{Action: Perform}
	case r.Op == OpBind:
		if n.sessionSocketRoot(r) != "" {
			return Decision{Action: SessionSocket}
		}
		return refuse("network-bind", r.Unix)
	case !r.Stream && !r.Seqpacket:
		return refuse("network-outbound", r.Unix)
	}
	path := filepath.Clean(r.Unix)
	// A delegated service acts with its own authority, so no socket grant can
	// stand in for host execution, whatever name reached its retained object.
	for _, endpoint := range KnownDelegatedEndpoints() {
		if endpoint.Path == path {
			return refuse(OperationHostServiceDelegation, path)
		}
	}
	for _, grant := range n.SocketGrants {
		if grant.Path == path && grant.Delegated != "" {
			return refuse(OperationHostServiceDelegation, path)
		}
	}
	for _, grant := range n.SocketGrants {
		if grant.Path == path {
			if grant.CredentialRead && (!r.Stream || r.Seqpacket) {
				return refuse("network-outbound", path)
			}
			return Decision{Action: Perform, SocketFD: grant.FD}
		}
	}
	if n.sessionSocketRoot(r) != "" {
		return Decision{Action: SessionSocket}
	}
	return refuse("network-outbound", r.Unix)
}

func (n Network) sessionSocketRoot(r SocketRequest) string {
	if n.SessionSocketRoot == "" || r.HostSocket || (!r.Stream && !r.Seqpacket) {
		return ""
	}
	path := filepath.Clean(r.Unix)
	if strings.HasPrefix(path, n.SessionSocketRoot+"/") {
		return n.SessionSocketRoot
	}
	for _, endpoint := range KnownDelegatedEndpoints() {
		if endpoint.Path == path {
			return ""
		}
	}
	for _, root := range n.ReviewedSocketRoots {
		if strings.HasPrefix(path, root+"/") {
			return root
		}
	}
	return ""
}

func (n Network) decideOutbound(r SocketRequest) Decision {
	ip := r.IP.Addr().Unmap()
	target := "remote:" + netip.AddrPortFrom(ip, r.IP.Port()).String()
	var admitted bool
	if ip.IsLoopback() {
		if r.SandboxListener && !r.HostSocket {
			return Decision{Action: Perform}
		}
		admitted = n.loopbackAllowed(r.IP.Port())
	} else {
		admitted = n.directAllowed(r.Stream, r.IP.Port())
	}
	switch {
	case admitted && r.Stream:
		return Decision{Action: HostSocket}
	case r.HostSocket:
		return refuse("network-outbound", target)
	case admitted && ip.IsLoopback():
		return Decision{Action: Perform, Relay: true}
	case admitted:
		// The gateway carries the socket's datagrams and decides each one.
		return Decision{Action: Perform}
	case !ip.IsLoopback() && n.DatagramGateway():
		// The gateway's route would take the call; refuse it here instead.
		return refuse("network-outbound", target)
	default:
		// The namespace has no route or listener for it and answers itself.
		return Decision{Action: Perform, Refusal: &Refusal{Operation: "network-outbound", Target: target}}
	}
}

func (n Network) decideBind(r SocketRequest) Decision {
	ip := r.IP.Addr().Unmap()
	local := "local:" + netip.AddrPortFrom(ip, r.IP.Port()).String()
	if r.HostSocket {
		return refuse("network-bind", local)
	}
	if !ip.IsLoopback() && !ip.IsUnspecified() {
		return Decision{Action: Perform}
	}
	if !n.listenAllowed(r.IP.Port()) {
		// The listener stays inside the sandbox, where only the command's own
		// processes reach it. A fixed port is one local_listen could open.
		d := Decision{Action: Perform}
		if r.IP.Port() != 0 {
			d.Refusal = &Refusal{Operation: "network-bind", Target: local}
		}
		return d
	}
	// A granted listener is reachable from this machine only.
	bind := netip.AddrPortFrom(ip, r.IP.Port())
	if ip.IsUnspecified() {
		bind = netip.AddrPortFrom(loopbackOf(r.IP.Addr()), r.IP.Port())
	}
	if !r.Stream {
		if r.IP.Port() == 0 {
			// An ephemeral datagram bind is how a client picks its source port.
			return Decision{Action: Perform}
		}
		return Decision{Action: Perform, Expose: bind}
	}
	return Decision{Action: HostSocket, Bind: bind}
}

func (n Network) decideListen(r SocketRequest) Decision {
	if r.HostSocket && !r.HostListener {
		return refuse("network-bind", "")
	}
	return Decision{Action: Perform}
}

func loopbackOf(a netip.Addr) netip.Addr {
	if a.Is4() || a.Is4In6() {
		return netip.AddrFrom4([4]byte{127, 0, 0, 1})
	}
	return netip.IPv6Loopback()
}

func (n Network) loopbackAllowed(port uint16) bool {
	if n.Mode == NetworkDirectIP {
		return true
	}
	return n.LoopbackConnect && (len(n.LoopbackConnectPorts) == 0 || slices.Contains(n.LoopbackConnectPorts, port))
}

func (n Network) listenAllowed(port uint16) bool {
	if n.Mode == NetworkDirectIP || n.Browser {
		return true
	}
	if !n.Listen {
		return false
	}
	if len(n.ListenPorts) == 0 {
		return true
	}
	return port != 0 && slices.Contains(n.ListenPorts, port)
}

func (n Network) directAllowed(stream bool, port uint16) bool {
	if n.Mode != NetworkDirectIP {
		return false
	}
	if len(n.DirectIPPermits) == 0 {
		return true
	}
	protocol := "udp"
	if stream {
		protocol = "tcp"
	}
	for _, p := range n.DirectIPPermits {
		if p.Protocol == protocol && p.Port == port {
			return true
		}
	}
	return false
}

// DelegatedService is a host service that performs work with its own authority
// outside any confined client.
type DelegatedService string

// DelegatedNixDaemon is the Nix daemon: builds, substitutions and remote
// builders it runs belong to the daemon, not to the client that asked.
const DelegatedNixDaemon DelegatedService = "nix_daemon"

// OperationHostServiceDelegation reports a connect refused because its
// destination is a delegated service; only explicit host execution reaches it.
const OperationHostServiceDelegation = "host-service-delegation"

// DelegatedEndpoint is a delegated service's standard operating-system endpoint.
type DelegatedEndpoint struct {
	Service DelegatedService `json:"service"`
	Path    string           `json:"path"`
}

// KnownDelegatedEndpoints lists the endpoints the boundary refuses by name.
// A grant whose retained object is one of these sockets arrives marked
// Delegated, whatever name it was approved under.
func KnownDelegatedEndpoints() []DelegatedEndpoint {
	return []DelegatedEndpoint{{Service: DelegatedNixDaemon, Path: "/nix/var/nix/daemon-socket/socket"}}
}

func refuse(operation, target string) Decision {
	return Decision{Action: Refuse, Refusal: &Refusal{Operation: operation, Target: target}}
}
