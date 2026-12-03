package confine

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/socketref"
)

func writeNetworkRules(b *strings.Builder, c Confinement) error {
	if c.Workspaces.SessionScratch != "" {
		root := fspath.CanonicalPath(c.Workspaces.SessionScratch)
		if root == "" || !filepath.IsAbs(root) || filepath.Dir(root) == root {
			return fmt.Errorf("invalid session scratch directory %q", c.Workspaces.SessionScratch)
		}
		b.WriteString("(allow network-bind network-inbound (subpath " + sbplString(root) + "))\n")
	}
	for _, root := range reviewedSocketDirectories(c) {
		b.WriteString("(allow network-bind network-inbound (subpath " + sbplString(root) + "))\n")
	}
	if c.Network == NetworkDirectIP || c.Browser {
		writeLocalListenRules(b)
	} else if c.LocalListen {
		writeListenGrantRules(b, c.LocalListenPorts)
	}
	// One fact carries local outbound authority and its port limits.
	if c.Network != NetworkDirectIP && c.LoopbackConnect {
		if ports := withoutViewListeners(c.LoopbackConnectPorts, c.View); len(c.LoopbackConnectPorts) == 0 || len(ports) > 0 {
			writeLoopbackConnectRules(b, ports)
		}
	}
	switch c.Network {
	case NetworkDirectIP:
		// Exact local sockets remain a separate capability.
		b.WriteString("(allow network-outbound (remote ip \"localhost:*\"))\n")
		writeDirectIPRules(b, c.DirectIPPermits)
		writeSystemResolverRule(b)
	case NetworkProxyOnly:
		if err := writeMediatedProxyRules(b, c); err != nil {
			return err
		}
	case NetworkDeny:
		// Exact local socket grants are rendered below.
	}
	writeSocketGrantRules(b, c)
	for _, path := range c.HostServicePaths {
		b.WriteString("(allow network-outbound (literal " + sbplString(path) + "))\n")
	}
	return nil
}

// writeLoopbackConnectRules grants outbound TCP/UDP to the specified local ports.
func writeLoopbackConnectRules(b *strings.Builder, ports []uint16) {
	if len(ports) == 0 {
		b.WriteString("(allow network-outbound (remote ip \"localhost:*\"))\n")
		return
	}
	for _, p := range ports {
		b.WriteString("(allow network-outbound (remote ip " + sbplString("localhost:"+strconv.Itoa(int(p))) + "))\n")
	}
}

// writeMediatedProxyRules grants only the action lease endpoints.
func writeMediatedProxyRules(b *strings.Builder, c Confinement) error {
	seen := map[string]struct{}{}
	for _, addr := range []string{c.ProxyAddr, c.SocksProxyAddr} {
		addr = strings.TrimSpace(addr)
		if addr == "" {
			continue
		}
		host, portText, err := net.SplitHostPort(addr)
		if err != nil {
			return fmt.Errorf("invalid mediated proxy address %q: %w", addr, err)
		}
		ip := net.ParseIP(strings.Trim(host, "[]"))
		port, err := strconv.Atoi(portText)
		if ip == nil || !ip.IsLoopback() || err != nil || port < 1 || port > 65535 {
			return fmt.Errorf("invalid mediated proxy endpoint %q", addr)
		}
		endpoint := "localhost:" + strconv.Itoa(port)
		if _, duplicate := seen[endpoint]; duplicate {
			continue
		}
		seen[endpoint] = struct{}{}
		b.WriteString("(allow network-outbound (remote tcp " + sbplString(endpoint) + "))\n")
	}
	if len(seen) == 0 {
		return fmt.Errorf("proxy-only confinement has no bound action endpoint")
	}
	return nil
}

// writeLocalListenRules grants the backend's host-local bind scope.
func writeLocalListenRules(b *strings.Builder) {
	b.WriteString("(allow network-bind (local ip \"localhost:*\"))\n")
	b.WriteString("(allow network-inbound (local ip \"localhost:*\"))\n")
}

// writeListenGrantRules narrows an approved listener by port.
func writeListenGrantRules(b *strings.Builder, ports []uint16) {
	if len(ports) == 0 {
		writeLocalListenRules(b)
		return
	}
	for _, p := range ports {
		endpoint := sbplString("localhost:" + strconv.Itoa(int(p)))
		b.WriteString("(allow network-bind (local ip " + endpoint + "))\n")
		b.WriteString("(allow network-inbound (local ip " + endpoint + "))\n")
	}
}

// writeDirectIPRules narrows direct IP by transport and port, not peer.
func writeDirectIPRules(b *strings.Builder, permits []DirectIPPermit) {
	if len(permits) == 0 {
		b.WriteString("(allow network-outbound (remote ip \"*:*\"))\n")
		return
	}
	b.WriteString("; direct IP narrowed to declared transports (host is not expressible in SBPL)\n")
	for _, p := range permits {
		port := strconv.Itoa(int(p.Port))
		b.WriteString("(allow network-outbound (remote " + p.Protocol + " " + sbplString("*:"+port) + "))\n")
	}
}

// systemResolverSocketPaths includes both canonical resolver aliases.
var systemResolverSocketPaths = []string{
	"/var/run/mDNSResponder",
	"/private/var/run/mDNSResponder",
}

// writeSystemResolverRule enables names only for direct-IP egress.
func writeSystemResolverRule(b *strings.Builder) {
	b.WriteString("; system resolver: names for direct IP, which already reaches any resolver\n")
	for _, path := range systemResolverSocketPaths {
		b.WriteString("(allow network-outbound (literal " + sbplString(path) + "))\n")
	}
}

func writeSocketGrantRules(b *strings.Builder, c Confinement) {
	if len(c.SocketGrants) > 0 {
		b.WriteString("; exact AF_UNIX socket grants\n")
		for _, g := range c.SocketGrants {
			if len(c.socketEndpoints) == 0 {
				b.WriteString("(allow network-outbound (literal " + sbplString(g.ResolvedPath) + "))\n")
				continue
			}
			for _, network := range []string{"unix", "unixgram"} {
				path := fspath.CanonicalPath(c.socketEndpoints[socketEndpointKey(g.Binding, network)])
				b.WriteString("(allow network-outbound (literal " + sbplString(path) + "))\n")
			}
		}
	}
	if len(c.OwnSockets) > 0 {
		b.WriteString("; chat own AF_UNIX socket relays\n")
		for _, own := range c.OwnSockets {
			for _, network := range []string{"unix", "unixgram"} {
				path := fspath.CanonicalPath(c.socketEndpoints[socketEndpointKey(own.Binding, network)])
				if path != "" {
					b.WriteString("(allow network-outbound (literal " + sbplString(path) + "))\n")
				}
			}
		}
	}
}

// ListenPortsLabel renders a port set for logs and grant cards.
func ListenPortsLabel(ports []uint16) string {
	if len(ports) == 0 {
		return "any local port"
	}
	parts := make([]string, 0, len(ports))
	for _, p := range ports {
		parts = append(parts, strconv.Itoa(int(p)))
	}
	return "local port " + strings.Join(parts, ", ")
}

// reviewedSocketDirectories selects directory grants that can carry named
// listeners without including a protected area.
func reviewedSocketDirectories(c Confinement) []string {
	if len(c.GrantedWriteRoots) == 0 {
		return nil
	}
	protected := resolveEach(slices.Concat(
		SecretReadDenyRoots(), keyMaterialTreeRoots(), CredentialStorePaths(),
		c.ReadRoots, c.ReadDenyPaths, c.View.DeniedPaths, c.HostServicePaths, []string{"/dev"},
	))
	plane := CurrentControlPlane()
	scratch := fspath.CanonicalPath(c.Workspaces.SessionScratch)
	sharedTemp := HostTemporaryLocations()
	var reserved *regexp.Regexp
	if pattern := socketref.ControlPlanePathPattern(); pattern != "" {
		reserved = regexp.MustCompile(pattern)
	}
	var out []string
	for _, root := range resolveEach(c.GrantedWriteRoots) {
		if root == scratch || !filepath.IsAbs(root) || filepath.Dir(root) == root || plane.Meets(root) || slices.Contains(out, root) {
			continue
		}
		if reserved != nil && reserved.MatchString(root) {
			continue
		}
		if containsSharedTempRoot(root, sharedTemp) || slices.ContainsFunc(protected, func(path string) bool {
			return PathAtOrUnder(path, root) || PathAtOrUnder(root, path)
		}) {
			continue
		}
		if info, err := os.Stat(root); err == nil && info.IsDir() {
			out = append(out, root)
		}
	}
	return out
}

func containsSharedTempRoot(root string, locations []string) bool {
	return slices.ContainsFunc(locations, func(location string) bool { return PathAtOrUnder(location, root) })
}
